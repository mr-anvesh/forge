//! Multipass 1.17.2 adapter. The host invokes a fixed command vocabulary.
mod journal;
mod process;
mod qualification;

pub use process::{Executable, Local};
pub use qualification::{Mode, Report, benchmark, qualify, recover};

use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::time::Duration;

pub const REVISION: &str = "ubuntu-24.04-r1";
pub const RUNNER_VERSION: &str = "2.339.0";
const RECIPE: &str = include_str!("../../../../../images/ubuntu/runner.yaml");
const NORMAL: Duration = Duration::from_secs(30);
const BOOT: Duration = Duration::from_secs(100);
const GIB: u64 = 1024 * 1024 * 1024;

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("cannot start {program}: {source}")]
    Spawn {
        program: String,
        source: std::io::Error,
    },
    #[error("multipass {op} failed (exit {status:?}): {detail}")]
    Command {
        op: String,
        status: Option<i32>,
        detail: String,
    },
    #[error("multipass {0} timed out; inspect the VM journal before retrying")]
    Timeout(String),
    #[error("invalid Multipass or guest JSON: {0}")]
    Json(#[from] serde_json::Error),
    #[error("VM journal: {0}")]
    Journal(#[from] rusqlite::Error),
    #[error("I/O: {0}")]
    Io(#[from] std::io::Error),
    #[error("unsupported host: {0}")]
    Unsupported(String),
    #[error("VM check failed: {0}")]
    Check(String),
    #[error("unresolved VM state: {0}")]
    Uncertain(String),
}

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Deserialize, Serialize, Debug)]
pub struct Host {
    pub multipass: String,
    pub multipassd: String,
    #[serde(skip_deserializing)]
    pub driver: String,
    #[serde(skip_deserializing)]
    pub os: String,
    #[serde(skip_deserializing)]
    pub arch: String,
    #[serde(skip_deserializing)]
    pub inventory_access: bool,
}

#[derive(Deserialize)]
struct Inventory {
    list: Vec<Instance>,
}
#[derive(Deserialize)]
struct Instance {
    name: String,
    state: String,
}

fn inventory(cmd: &mut impl Executable) -> Result<BTreeMap<String, String>> {
    let result = cmd.invoke(&["list", "--format", "json"], NORMAL)?;
    let list: Inventory = serde_json::from_slice(&result)?;
    let mut instances = BTreeMap::new();
    for entry in list.list {
        if instances.insert(entry.name, entry.state).is_some() {
            return Err(Error::Uncertain("duplicate inventory name".into()));
        }
    }
    Ok(instances)
}

fn check_driver(os: &str, arch: &str, driver: &str) -> bool {
    matches!(
        (os, arch, driver),
        ("macos" | "linux", "aarch64" | "x86_64", "qemu") | ("windows", "x86_64", "hcs")
    )
}

pub fn doctor(cmd: &mut impl Executable) -> Result<Host> {
    cmd.invoke(&["wait-ready", "--timeout", "30"], Duration::from_secs(35))?;
    let mut host: Host =
        serde_json::from_slice(&cmd.invoke(&["version", "--format", "json"], NORMAL)?)?;
    host.os = std::env::consts::OS.into();
    host.arch = std::env::consts::ARCH.into();
    host.driver = String::from_utf8_lossy(&cmd.invoke(&["get", "local.driver"], NORMAL)?)
        .trim()
        .into();
    if !check_driver(&host.os, &host.arch, &host.driver) {
        return Err(Error::Unsupported(format!(
            "{} {} driver {} (driver unchanged)",
            host.os, host.arch, host.driver
        )));
    }
    for version in [&host.multipass, &host.multipassd] {
        if version.split('+').next() != Some("1.17.2") {
            return Err(Error::Unsupported(format!(
                "expected client and daemon 1.17.2, found {} / {}",
                host.multipass, host.multipassd
            )));
        }
    }
    let help = cmd.invoke(&["help", "delete"], NORMAL)?;
    if !String::from_utf8_lossy(&help)
        .split_whitespace()
        .any(|token| token == "--purge")
    {
        return Err(Error::Unsupported(
            "per-instance delete --purge unavailable".into(),
        ));
    }
    inventory(cmd)?;
    host.inventory_access = true;
    Ok(host)
}

fn exec(cmd: &mut impl Executable, name: &str, argv: &[&str]) -> Result<Vec<u8>> {
    let mut args = vec!["exec", "--no-map-working-directory", name, "--"];
    args.extend_from_slice(argv);
    cmd.invoke(&args, BOOT)
}

fn stopped(cmd: &mut impl Executable, name: &str) -> Result<()> {
    if inventory(cmd)?.get(name).map(String::as_str) != Some("Stopped") {
        return Err(Error::Check(format!("{name} is not stopped")));
    }
    Ok(())
}

#[cfg(test)]
mod tests;

fn select_template(
    cmd: &mut impl Executable,
    db: &journal::Journal,
    host: &Host,
) -> Result<String> {
    let names = inventory(cmd)?;
    db.qualified(&host.driver)?
        .into_iter()
        .find(|n| names.get(n).is_some_and(|s| s == "Stopped"))
        .ok_or_else(|| {
            Error::Check("no stopped qualified template for this driver and revision".into())
        })
}

/// Methods for the supervisor's serialized VM worker. Only pass names from
/// its durable ownership journal. Qualification uses a separate journal.
pub struct Runtime<C> {
    cmd: C,
    host: Host,
    pub template: String,
    pub retained: u32,
}

impl<C: Executable> Runtime<C> {
    pub fn open(mut cmd: C, dir: &std::path::Path) -> Result<Self> {
        let host = doctor(&mut cmd)?;
        let db = journal::Journal::open(dir, &host)?;
        if !db.unfinished()?.is_empty() {
            return Err(Error::Uncertain("unfinished qualification".into()));
        }
        let template = select_template(&mut cmd, &db, &host)?;
        let retained = db.retained(&host.driver, &inventory(&mut cmd)?)?;
        Ok(Self {
            cmd,
            host,
            template,
            retained,
        })
    }
    pub fn driver(&self) -> &str {
        &self.host.driver
    }
    pub fn inventory(&mut self) -> Result<BTreeMap<String, String>> {
        inventory(&mut self.cmd)
    }
    // Only sample a journal-owned instance. No raw daemon output leaves
    // this worker and an unavailable sample must never fail a job.
    pub fn usage(&mut self, name: &str) -> Option<(u64, u64)> {
        let bytes = self
            .cmd
            .invoke(&["info", name, "--format", "json"], Duration::from_secs(3))
            .ok()?;
        usage_bytes(&bytes, name)
    }
    pub fn clone_guest(&mut self, name: &str) -> Result<()> {
        stopped(&mut self.cmd, &self.template)?;
        if self.inventory()?.contains_key(name) {
            return Err(Error::Uncertain("name collision".into()));
        }
        self.cmd.invoke(
            &["clone", &self.template, "--name", name],
            Duration::from_secs(300),
        )?;
        Ok(())
    }
    pub fn boot(&mut self, name: &str) -> Result<()> {
        self.cmd.invoke(&["start", name, "--timeout", "90"], BOOT)?;
        Ok(())
    }
    pub fn check(&mut self, name: &str) -> Result<()> {
        qualification::check(&mut self.cmd, name, &self.host).map(|_| ())
    }
    pub fn destroy(&mut self, name: &str) -> Result<()> {
        let suffix = name.strip_prefix("forge-pool-").unwrap_or_default();
        if suffix.len() != 24 || !suffix.bytes().all(|b| b.is_ascii_hexdigit()) {
            return Err(Error::Uncertain("invalid pool instance name".into()));
        }
        qualification::remove(&mut self.cmd, name)
    }
}

fn usage_bytes(bytes: &[u8], name: &str) -> Option<(u64, u64)> {
    let info: serde_json::Value = serde_json::from_slice(bytes).ok()?;
    let vm = info.get("info")?.get(name)?;
    let value = |v: &serde_json::Value| v.as_u64().or_else(|| v.as_str()?.parse::<u64>().ok());
    let memory = value(&vm["memory"]["used"])?;
    let disks = vm["disks"].as_object()?;
    if disks.is_empty() {
        return None;
    }
    let disk = disks
        .values()
        .try_fold(0u64, |sum, item| sum.checked_add(value(&item["used"])?))?;
    Some((memory, disk))
}
