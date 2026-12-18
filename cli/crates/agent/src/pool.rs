//! The supervisor is the single writer. Persist an action before invoking
//! Multipass and persist its result before reporting a state transition.
use crate::{Arch, Body, Frame, timestamp};
use rusqlite::Connection;
use serde::{Deserialize, Serialize};
use std::{
    collections::{BTreeMap, BTreeSet},
    path::Path,
};

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq)]
pub struct Limits {
    pub cpu: u32,
    pub memory_mib: u32,
    pub disk_gib: u32,
    pub max_jobs: u32,
    pub warm: u32,
    pub ac_only: bool,
}

impl Limits {
    // Charge for retained templates, worst-case disk growth and 512 MiB
    // of host overhead per VM. A ready guest is an occupied physical slot.
    pub fn capacity(self, bases: u32) -> (u32, &'static str) {
        [
            (self.max_jobs, "max_jobs"),
            (self.cpu / 2, "cpu"),
            (self.memory_mib / 4608, "memory"),
            ((self.disk_gib / 40).saturating_sub(bases), "disk"),
            (32, "protocol_limit"),
        ]
        .into_iter()
        .min_by_key(|c| c.0)
        .unwrap()
    }
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Power {
    Ac,
    Battery,
    Unknown,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Stage {
    // Pending means a create has been journaled but ownership isn't confirmed.
    Pending,
    Starting,
    Checking,
    Ready,
    Launching,
    Running,
    Retiring,
    Quarantined,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct Claim {
    pub lease_id: String,
    pub command_id: String,
    pub generation: i32,
    pub deadline: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Vm {
    pub name: String,
    pub template: String,
    pub stage: Stage,
    pub claim: Option<Claim>,
    pub owned: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Action {
    Clone(String, String),
    Start(String),
    Check(String),
    Remove(String),
}
impl Action {
    pub fn name(&self) -> &str {
        match self {
            Self::Clone(_, n) | Self::Start(n) | Self::Check(n) | Self::Remove(n) => n,
        }
    }
}

#[derive(Debug, Serialize, Deserialize, Default)]
pub struct Pool {
    pub slots: BTreeMap<i32, Vm>,
    generations: BTreeMap<i32, i32>,
    leader: i32,
    pub paused: bool,
    #[serde(default)]
    pub draining: bool,
}

#[derive(Debug, Serialize, Default)]
pub struct Counts {
    pub preparing: u32,
    pub ready: u32,
    pub claimed: u32,
    pub retiring: u32,
    pub quarantined: u32,
    pub vacant: u32,
}

pub struct Policy<'a> {
    pub capacity: u32,
    pub warm: u32,
    // Keep the local clone source separate from the shared recipe revision.
    pub template: &'a str,
    pub revision: &'a str,
    pub arch: Arch,
    pub online: bool,
    pub power: Power,
    pub ac_only: bool,
    pub stop: bool,
}

impl Policy<'_> {
    pub fn power_ok(&self) -> bool {
        !self.ac_only || self.power == Power::Ac
    }
    pub fn enabled(&self, pool: &Pool) -> bool {
        self.online
            && self.capacity > 0
            && self.power_ok()
            && !pool.paused
            && !pool.draining
            && !self.stop
            && pool.slots.len() <= self.capacity as usize
            && !pool.slots.values().any(|vm| vm.stage == Stage::Quarantined)
    }
}

fn unused(name: String, template: &str) -> Vm {
    Vm {
        name,
        template: template.into(),
        stage: Stage::Pending,
        owned: false,
        claim: None,
    }
}

impl Pool {
    // Only an explicit operator acknowledgement can clear an ambiguous
    // create. Absence alone could mean the daemon is still cloning.
    pub fn clear_missing(
        &mut self,
        name: &str,
        inventory: &BTreeMap<String, String>,
    ) -> Result<(), &'static str> {
        let slot = self
            .slots
            .iter()
            .find_map(|(n, v)| {
                (v.name == name
                    && !v.owned
                    && matches!(v.stage, Stage::Quarantined | Stage::Pending))
                .then_some(*n)
            })
            .ok_or("no unconfirmed pool instance with that name")?;
        if inventory.contains_key(name) {
            return Err("instance still exists, refusing to forget it");
        }
        self.slots.remove(&slot);
        Ok(())
    }

    pub fn counts(&self, capacity: u32) -> Counts {
        let mut c = Counts::default();
        for vm in self.slots.values() {
            match vm.stage {
                Stage::Quarantined => c.quarantined += 1,
                Stage::Retiring => c.retiring += 1,
                _ if vm.claim.is_some() => c.claimed += 1,
                Stage::Ready => c.ready += 1,
                _ => c.preparing += 1,
            }
        }
        c.vacant = capacity.saturating_sub(self.slots.len() as u32);
        c
    }

    // Reconcile only journaled names. No inventory entry can grant ownership.
    pub fn recover(&mut self, inventory: &BTreeMap<String, String>) {
        self.slots.retain(|_, vm| {
            if !vm.owned {
                vm.stage = Stage::Quarantined;
                return true;
            }
            match inventory.get(&vm.name).map(String::as_str) {
                None => return false,
                _ if vm.stage == Stage::Retiring => {}
                Some("Running") if matches!(vm.stage, Stage::Quarantined | Stage::Launching) => {
                    vm.stage = Stage::Retiring
                }
                Some("Running") if vm.stage == Stage::Running => (),
                Some("Running") => vm.stage = Stage::Checking,
                Some("Stopped") => vm.stage = Stage::Retiring,
                _ => vm.stage = Stage::Quarantined,
            }
            true
        })
    }

    // A complete server snapshot is authoritative for cancellation. Never treat
    // a missing connection or failed inventory exchange as an empty snapshot.
    pub fn reconcile(&mut self, active: &[Frame]) -> bool {
        // An old leader or obsolete slot occupant cannot cancel a newer claim.
        if active.iter().any(|f| match &f.body {
            Body::Offer {
                leader_epoch,
                generation,
                slot,
                lease_id,
                command_id,
                ..
            } => {
                *leader_epoch < self.leader
                    || *generation < *self.generations.get(slot).unwrap_or(&0)
                    || self
                        .slots
                        .get(slot)
                        .and_then(|v| v.claim.as_ref())
                        .is_some_and(|old| {
                            *generation == old.generation
                                && (*lease_id != old.lease_id || *command_id != old.command_id)
                        })
            }
            _ => true,
        }) {
            return false;
        }
        for (slot, vm) in &mut self.slots {
            if vm.stage != Stage::Quarantined
                && let Some(c) = &vm.claim
                && !active.iter().any(|f| {
                    matches!(&f.body, Body::Offer { lease_id, generation, slot: s, .. }
                        if lease_id == &c.lease_id && *generation == c.generation && s == slot)
                })
            {
                vm.stage = Stage::Retiring
            }
        }
        true
    }

    // The server targets a numbered slot. When it is vacant, prefer moving
    // a local standby into it over booting another guest.
    pub fn claim(
        &mut self,
        p: &Policy<'_>,
        frame: &Frame,
        session: i32,
        now: i64,
        new_name: impl FnOnce() -> String,
    ) -> Result<String, &'static str> {
        let Body::Offer {
            session_epoch,
            leader_epoch,
            generation,
            slot,
            lease_id,
            command_id,
            offer_expires_at,
            hard_deadline,
            arch,
            template,
            vcpu,
            memory_mib,
            disk_gib,
            ..
        } = &frame.body
        else {
            return Err("invalid");
        };
        if frame.v != 1 || !frame.body.valid() {
            return Err("invalid");
        }
        if *session_epoch != session || *leader_epoch < self.leader {
            return Err("stale_epoch");
        }
        self.leader = *leader_epoch;
        for (n, vm) in &self.slots {
            if let Some(old) = &vm.claim
                && (old.lease_id == *lease_id || old.command_id == *command_id)
            {
                if n == slot
                    && old.generation == *generation
                    && old.lease_id == *lease_id
                    && old.command_id == *command_id
                    && old.deadline > now
                    && !matches!(vm.stage, Stage::Retiring | Stage::Quarantined)
                {
                    return Ok(vm.name.clone());
                }
                return Err("conflicting_offer");
            }
        }
        if *generation <= *self.generations.get(slot).unwrap_or(&0) {
            return Err("stale_generation");
        }
        if timestamp(offer_expires_at)
            .ok_or("invalid expiry")?
            .unix_timestamp()
            <= now
        {
            return Err("expired");
        }
        let deadline = timestamp(hard_deadline)
            .ok_or("invalid deadline")?
            .unix_timestamp();
        if !p.enabled(self) || *slot < 0 || *slot as u32 >= p.capacity {
            return Err("unavailable");
        }
        if *arch != p.arch
            || template != p.revision
            || (*vcpu, *memory_mib, *disk_gib) != (2, 4096, 40)
        {
            return Err("incompatible");
        }
        if self.slots.get(slot).is_some_and(|v| {
            v.claim.is_some() || v.stage == Stage::Retiring || v.template != p.template
        }) {
            return Err("busy");
        }
        let best = self
            .slots
            .iter()
            .filter(|(_, v)| {
                v.template == p.template
                    && v.claim.is_none()
                    && !matches!(v.stage, Stage::Quarantined | Stage::Retiring)
            })
            .min_by_key(|(n, v)| (v.stage != Stage::Ready, **n != *slot))
            .map(|(n, _)| *n);
        if let Some(n) = best {
            if n != *slot {
                let best = self.slots.remove(&n).unwrap();
                if let Some(old) = self.slots.insert(*slot, best) {
                    self.slots.insert(n, old);
                }
            }
        } else if self.slots.len() < p.capacity as usize {
            self.slots.insert(*slot, unused(new_name(), p.template));
        } else {
            return Err("full");
        }
        let vm = self.slots.get_mut(slot).unwrap();
        vm.claim = Some(Claim {
            lease_id: lease_id.clone(),
            command_id: command_id.clone(),
            generation: *generation,
            deadline,
        });
        if vm.stage == Stage::Ready {
            vm.stage = Stage::Checking
        }
        self.generations.insert(*slot, *generation);
        Ok(vm.name.clone())
    }

    // The secret never enters Pool or Journal. Save Launching before any
    // guest I/O. An interrupted launch can only be retired, never repeated.
    pub fn begin_launch(
        &mut self,
        policy: &Policy<'_>,
        offer: &Frame,
        command: &str,
        name: &str,
        now: i64,
    ) -> Option<u64> {
        if !policy.enabled(self) {
            return None;
        }
        let Body::Offer {
            slot,
            command_id,
            leader_epoch,
            generation,
            lease_id,
            arch,
            template,
            ..
        } = &offer.body
        else {
            return None;
        };
        let vm = self.slots.get_mut(slot)?;
        let claim = vm.claim.as_ref()?;
        if vm.stage != Stage::Ready
            || !vm.owned
            || vm.name != name
            || vm.template != policy.template
            || command != command_id
            || command != claim.command_id
            || *leader_epoch != self.leader
            || *generation != claim.generation
            || *lease_id != claim.lease_id
            || *arch != policy.arch
            || template != policy.revision
            || claim.deadline <= now
        {
            return None;
        }
        vm.stage = Stage::Launching;
        Some(claim.deadline.abs_diff(now))
    }

    pub fn runner_status(&mut self, name: &str, active: bool) {
        if let Some(vm) = self
            .slots
            .values_mut()
            .find(|v| v.name == name && matches!(v.stage, Stage::Launching | Stage::Running))
        {
            vm.stage = if active {
                Stage::Running
            } else {
                Stage::Retiring
            };
        }
    }

    // Always evaluate deadlines and drain policy, even during a slow boot.
    pub fn maintain(&mut self, p: &Policy<'_>, now: i64) {
        let drain = self.paused || self.draining || !p.power_ok() || p.stop;
        let mut remaining = p.capacity.saturating_sub(self.counts(p.capacity).claimed);
        remaining = remaining.min(p.warm);
        for vm in self.slots.values_mut() {
            if vm.stage == Stage::Quarantined {
                continue;
            }
            if let Some(c) = &vm.claim {
                if p.stop || c.deadline <= now {
                    vm.stage = Stage::Retiring
                }
            } else if drain || vm.template != p.template || remaining == 0 {
                vm.stage = Stage::Retiring
            } else if vm.stage != Stage::Retiring {
                remaining -= 1
            }
        }
    }

    // Only call while the VM worker is idle. All transitions are keyed by VM
    // identity, even if a lease rebinds a preparing VM to another slot.
    pub fn next(&mut self, p: &Policy<'_>, new_name: impl FnOnce() -> String) -> Option<Action> {
        // Pending claims may have been canceled before the worker was started.
        // Ambiguous create results use Quarantined and must stay in the journal.
        self.slots
            .retain(|_, v| v.owned || v.stage != Stage::Retiring);
        if let Some(v) = self
            .slots
            .values()
            .find(|v| v.stage == Stage::Retiring && v.owned)
        {
            return Some(Action::Remove(v.name.clone()));
        }
        if !p.online || p.stop {
            return None;
        }
        for claimed in [true, false] {
            for v in self.slots.values().filter(|v| v.claim.is_some() == claimed) {
                match v.stage {
                    Stage::Pending => {
                        return Some(Action::Clone(v.template.clone(), v.name.clone()));
                    }
                    Stage::Starting => return Some(Action::Start(v.name.clone())),
                    Stage::Checking => return Some(Action::Check(v.name.clone())),
                    _ => (),
                }
            }
        }
        let counts = self.counts(p.capacity);
        if p.enabled(self) && counts.vacant > 0 && counts.ready + counts.preparing < p.warm {
            let n = (0..p.capacity as i32).find(|n| !self.slots.contains_key(n))?;
            let v = unused(new_name(), p.template);
            let act = Action::Clone(v.template.clone(), v.name.clone());
            self.slots.insert(n, v);
            return Some(act);
        }
        None
    }

    pub fn complete(&mut self, action: &Action, success: bool) {
        let Some((&n, vm)) = self.slots.iter_mut().find(|(_, v)| v.name == action.name()) else {
            return;
        };
        match action {
            Action::Remove(_) if success => {
                self.slots.remove(&n);
            }
            Action::Remove(_) => vm.stage = Stage::Quarantined,
            Action::Clone(_, _) if !success => vm.stage = Stage::Quarantined,
            _ if !success => vm.stage = Stage::Retiring,
            _ => {
                vm.owned = true;
                if vm.stage != Stage::Retiring {
                    vm.stage = match action {
                        Action::Clone(_, _) => Stage::Starting,
                        Action::Start(_) => Stage::Checking,
                        Action::Check(_) => Stage::Ready,
                        _ => unreachable!(),
                    }
                }
            }
        }
    }

    pub fn validate_snapshot(active: &[Frame], device: &str, session: i32) -> bool {
        let mut seen = BTreeSet::new();
        let mut leases = BTreeSet::new();
        let mut commands = BTreeSet::new();
        let mut leader = None;
        active.iter().all(|f| {
            let Body::Offer {
                slot,
                session_epoch,
                leader_epoch,
                lease_id,
                command_id,
                ..
            } = &f.body
            else {
                return false;
            };
            f.device_id == device
                && f.v == 1
                && f.body.valid()
                && *session_epoch == session
                && (0..32).contains(slot)
                && *leader.get_or_insert(*leader_epoch) == *leader_epoch
                && seen.insert(slot)
                && leases.insert(lease_id)
                && commands.insert(command_id)
        })
    }
}

pub struct Journal(Connection);
impl Journal {
    pub fn open(dir: &Path, device: &str) -> rusqlite::Result<Self> {
        let db = Connection::open(dir.join("pool.sqlite3"))?;
        db.execute_batch("PRAGMA synchronous=FULL;
       CREATE TABLE IF NOT EXISTS pool(id INTEGER PRIMARY KEY CHECK(id=1),device TEXT NOT NULL,snapshot TEXT NOT NULL);")?;
        db.execute(
            "INSERT OR IGNORE INTO pool VALUES(1,?1,?2)",
            (device, serde_json::to_string(&Pool::default()).unwrap()),
        )?;
        Ok(Self(db))
    }
    pub fn load(&self, device: &str) -> rusqlite::Result<Pool> {
        let json: String = self.0.query_row(
            "SELECT snapshot FROM pool WHERE id=1 AND device=?1",
            [device],
            |r| r.get(0),
        )?;
        serde_json::from_str(&json).map_err(|e| {
            rusqlite::Error::FromSqlConversionFailure(0, rusqlite::types::Type::Text, Box::new(e))
        })
    }
    pub fn save(&self, pool: &Pool) -> rusqlite::Result<()> {
        let json = serde_json::to_string(pool)
            .map_err(|e| rusqlite::Error::ToSqlConversionFailure(Box::new(e)))?;
        self.0
            .execute("UPDATE pool SET snapshot=?1 WHERE id=1", [json])?;
        Ok(())
    }
}

#[cfg(test)]
mod tests;
