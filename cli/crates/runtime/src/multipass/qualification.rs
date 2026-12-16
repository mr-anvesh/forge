use std::collections::BTreeMap;
use std::io::Write;
use std::path::Path;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use super::journal::Journal;
use super::{
    BOOT, Error, Executable, GIB, Host, NORMAL, RECIPE, REVISION, RUNNER_VERSION, Result, doctor,
    exec, inventory, stopped,
};
use serde::{Deserialize, Serialize};

#[derive(Clone, Copy, Debug, Serialize, PartialEq)]
#[serde(rename_all = "snake_case")]
pub enum Mode {
    Clone,
    Fresh,
}

#[derive(Debug, Serialize)]
pub struct Report {
    pub host: Host,
    pub mode: Mode,
    pub template: Option<String>,
    pub preparation_ms: u128,
    pub guests: Vec<Probe>,
    pub cleanup_ms: u128,
    pub host_free_before_bytes: u64,
    pub host_free_loaded_bytes: u64,
    pub host_free_after_bytes: u64,
    pub observed_disk_growth_bytes: i128,
}

#[derive(Debug, Serialize)]
pub struct Probe {
    pub name: String,
    pub creation_ms: u128,
    pub boot_ms: u128,
    pub checks_ms: u128,
    pub guest: Guest,
}

#[derive(Debug, Serialize, Deserialize)]
pub struct Guest {
    pub revision: String,
    pub arch: String,
    pub machine: String,
    pub ssh: String,
    pub packages: String,
    pub cpu: u32,
    pub memory_kib: u64,
    pub disk_bytes: u64,
    pub free_bytes: u64,
    pub unix_time: u64,
    pub versions: BTreeMap<String, String>,
}

impl Guest {
    fn validate(&self, host: &Host, now: u64) -> Result<()> {
        if self.arch != host.arch || self.revision != REVISION {
            return Err(Error::Check(format!(
                "unexpected guest {} / {}",
                self.arch, self.revision
            )));
        }
        // MemTotal excludes memory reserved by the Linux kernel.
        if self.cpu != 2
            || !(3584 * 1024..=4096 * 1024).contains(&self.memory_kib)
            || self.disk_bytes != 40 * GIB
            || self.free_bytes < 20 * GIB
            || self.free_bytes > self.disk_bytes
        {
            return Err(Error::Check(format!(
                "guest resources: {} CPUs, {} KiB RAM, {} bytes disk, {} bytes free",
                self.cpu, self.memory_kib, self.disk_bytes, self.free_bytes
            )));
        }
        if self.unix_time.abs_diff(now) > 60 {
            return Err(Error::Check("guest clock skew exceeds 60s".into()));
        }
        let hex = |v: &str, n| v.len() == n && v.bytes().all(|c| c.is_ascii_hexdigit());
        let fingerprint = self.ssh.strip_prefix("SHA256:").unwrap_or_default();
        if !hex(&self.machine, 32)
            || self.machine.bytes().all(|c| c == b'0')
            || fingerprint.len() != 43
            || !fingerprint
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || c == b'+' || c == b'/')
            || !hex(&self.packages, 64)
        {
            return Err(Error::Check(
                "missing guest identity or package manifest".into(),
            ));
        }
        if self.versions.get("runner").map(String::as_str) != Some(RUNNER_VERSION) {
            return Err(Error::Check("incorrect Actions runner version".into()));
        }
        for key in [
            "docker", "buildx", "compose", "git", "node", "npm", "python", "rust", "cargo", "go",
            "cc",
        ] {
            if self.versions.get(key).is_none_or(|s| s.trim().is_empty()) {
                return Err(Error::Check(format!("missing tool: {key}")));
            }
        }
        Ok(())
    }

    fn compare(&self, other: &Self) -> Result<()> {
        if self.machine == other.machine || self.ssh == other.ssh {
            return Err(Error::Check("machine ID or SSH host key reused".into()));
        }
        if self.versions != other.versions || self.packages != other.packages {
            return Err(Error::Check(
                "tool or package versions differ between instances".into(),
            ));
        }
        Ok(())
    }
}

pub(super) fn check(cmd: &mut impl Executable, name: &str, host: &Host) -> Result<Guest> {
    #[derive(Deserialize)]
    struct Details {
        state: String,
        mounts: BTreeMap<String, serde::de::IgnoredAny>,
    }
    #[derive(Deserialize)]
    struct Info {
        info: BTreeMap<String, Details>,
        errors: Vec<serde::de::IgnoredAny>,
    }
    let details: Info =
        serde_json::from_slice(&cmd.invoke(&["info", name, "--format", "json"], NORMAL)?)?;
    if !details.errors.is_empty()
        || !details
            .info
            .get(name)
            .is_some_and(|vm| vm.state == "Running" && vm.mounts.is_empty())
    {
        return Err(Error::Check(format!(
            "expected a running instance without host mounts: {name}"
        )));
    }
    exec(cmd, name, &["cloud-init", "status", "--wait"])?;
    let out = exec(
        cmd,
        name,
        &["sudo", "-Hu", "runner", "/usr/local/bin/forge-check"],
    )?;
    let guest: Guest = serde_json::from_slice(&out)?;
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_err(|_| Error::Check("invalid host clock".into()))?
        .as_secs();
    guest.validate(host, now)?;
    Ok(guest)
}

// The creation intent survives a client timeout or process crash. Only a
// confirmed successful invocation gives Forge permission to remove a VM.
fn create(
    cmd: &mut impl Executable,
    db: &Journal,
    host: &Host,
    source: Option<&str>,
    candidate: bool,
) -> Result<String> {
    let name = db.new_name(candidate)?;
    if inventory(cmd)?.contains_key(&name) {
        return Err(Error::Uncertain(format!("name already in use: {name}")));
    }
    let result = if let Some(base) = source {
        stopped(cmd, base)?;
        db.intent(&name, candidate, &host.driver)?;
        cmd.invoke(&["clone", base, "--name", &name], Duration::from_secs(300))
    } else {
        let mut recipe = tempfile::Builder::new().suffix(".yaml").tempfile()?;
        recipe.write_all(RECIPE.as_bytes())?;
        let recipe = recipe.into_temp_path();
        let file = recipe
            .to_str()
            .ok_or_else(|| Error::Check("invalid temporary path".into()))?;
        db.intent(&name, candidate, &host.driver)?;
        cmd.invoke(
            &[
                "launch",
                "24.04",
                "--name",
                &name,
                "--cpus",
                "2",
                "--memory",
                "4G",
                "--disk",
                "40G",
                "--cloud-init",
                file,
                "--timeout",
                "900",
            ],
            Duration::from_secs(930),
        )
    };
    if let Err(err) = result {
        let state = inventory(cmd).map(|m| m.get(&name).cloned());
        return Err(Error::Uncertain(format!(
            "{name}: {err}; inventory: {state:?}. Creation not confirmed, inspect before clearing the intent"
        )));
    }
    db.created(&name)?;
    Ok(name)
}

pub(super) fn remove(cmd: &mut impl Executable, name: &str) -> Result<()> {
    match inventory(cmd)?.get(name).map(String::as_str) {
        None => return Ok(()),
        Some("Running") => {
            cmd.invoke(&["stop", name], BOOT)?;
            stopped(cmd, name)?;
        }
        Some("Stopped") => (),
        other => return Err(Error::Uncertain(format!("{name}: state {other:?}"))),
    }
    cmd.invoke(&["delete", "--purge", name], BOOT)?;
    if inventory(cmd)?.contains_key(name) {
        return Err(Error::Uncertain(format!(
            "{name} still present after deletion"
        )));
    }
    Ok(())
}

fn cleanup(cmd: &mut impl Executable, db: &Journal, keep: Option<&str>) -> Result<()> {
    let mut failures = Vec::new();
    for entry in db.unfinished()? {
        if Some(entry.name.as_str()) == keep {
            continue;
        }
        if !entry.confirmed {
            let observed = inventory(cmd).map(|m| m.get(&entry.name).cloned());
            failures.push(format!(
                "{}: unconfirmed, inventory: {observed:?}",
                entry.name
            ));
            continue;
        }
        match remove(cmd, &entry.name) {
            Ok(()) => db.forget(&entry.name)?,
            Err(e) => failures.push(format!("{}: {e}", entry.name)),
        }
    }
    if failures.is_empty() {
        Ok(())
    } else {
        Err(Error::Uncertain(failures.join("; ")))
    }
}

/// Explicit opt-in only. Unconfirmed creation attempts must be resolved by
/// an operator. Clearing one requires an exact absent name, never a prefix.
pub fn recover(cmd: &mut impl Executable, state: &Path, clear_missing: Option<&str>) -> Result<()> {
    let host = doctor(cmd)?;
    let db = Journal::open(state, &host)?;
    if let Some(name) = clear_missing {
        if !db
            .unfinished()?
            .iter()
            .any(|e| e.name == name && !e.confirmed)
            || inventory(cmd)?.contains_key(name)
        {
            return Err(Error::Uncertain(
                "only an absent pending intent can be cleared".into(),
            ));
        }
        db.forget(name)?;
        return Ok(());
    }
    cleanup(cmd, &db, None)
}

/// Benchmark work uses a disposable, journaled probe. No runner registration.
pub fn benchmark(cmd: &mut impl Executable, state: &Path, script: &str) -> Result<(Host, Vec<u8>)> {
    let host = doctor(cmd)?;
    let db = Journal::open(state, &host)?;
    if !db.unfinished()?.is_empty() {
        return Err(Error::Uncertain(
            "recover unfinished qualification first".into(),
        ));
    }
    let base = super::select_template(cmd, &db, &host)?;
    let name = create(cmd, &db, &host, Some(&base), false)?;
    let result = (|| {
        cmd.invoke(&["start", &name, "--timeout", "90"], BOOT)?;
        check(cmd, &name, &host)?;
        let mut file = tempfile::NamedTempFile::new()?;
        file.write_all(script.as_bytes())?;
        let path = file.into_temp_path();
        let src = path
            .to_str()
            .ok_or_else(|| Error::Check("invalid benchmark path".into()))?;
        cmd.invoke(
            &["transfer", src, &format!("{name}:/tmp/forge-benchmark.py")],
            NORMAL,
        )?;
        exec(cmd, &name, &["chmod", "0644", "/tmp/forge-benchmark.py"])?;
        exec(
            cmd,
            &name,
            &[
                "sudo",
                "-Hu",
                "runner",
                "python3",
                "/tmp/forge-benchmark.py",
            ],
        )
    })();
    cleanup(cmd, &db, None)?;
    result.map(|data| (host, data))
}

fn exercise(cmd: &mut impl Executable, db: &Journal, report: &mut Report) -> Result<()> {
    let start = Instant::now();
    let mut reference = None;
    if report.mode == Mode::Clone {
        let base = create(cmd, db, &report.host, None, true)?;
        reference = Some(check(cmd, &base, &report.host)?);
        exec(
            cmd,
            &base,
            &["sudo", "cloud-init", "clean", "--logs", "--machine-id"],
        )?;
        cmd.invoke(&["stop", &base], BOOT)?;
        stopped(cmd, &base)?;
        report.template = Some(base);
    }
    report.preparation_ms = start.elapsed().as_millis();

    // Keep the first VM and its markers alive until the second passes.
    for _ in 0..2 {
        let start = Instant::now();
        let name = create(cmd, db, &report.host, report.template.as_deref(), false)?;
        let creation_ms = start.elapsed().as_millis();
        let boot = Instant::now();
        if report.mode == Mode::Clone {
            cmd.invoke(&["start", &name, "--timeout", "90"], BOOT)?;
        }
        let boot_ms = boot.elapsed().as_millis();
        let checks = Instant::now();
        let guest = check(cmd, &name, &report.host)?;
        if let Some(base) = &reference {
            guest.compare(base)?
        }
        for prior in &report.guests {
            guest.compare(&prior.guest)?
        }
        let fixture = exec(
            cmd,
            &name,
            &[
                "sudo",
                "-Hu",
                "runner",
                "/usr/local/bin/forge-isolation-test",
            ],
        )?;
        if fixture.trim_ascii() != b"passed" {
            return Err(Error::Check(format!(
                "unexpected fixture result for {name}"
            )));
        }
        report.guests.push(Probe {
            name,
            creation_ms,
            boot_ms,
            checks_ms: checks.elapsed().as_millis(),
            guest,
        });
    }
    let running = inventory(cmd)?;
    for probe in &report.guests {
        if running.get(&probe.name).map(String::as_str) != Some("Running") {
            return Err(Error::Check(format!(
                "{} did not remain running during the two-VM check",
                probe.name
            )));
        }
    }
    Ok(())
}

pub fn qualify(
    cmd: &mut impl Executable,
    state: &Path,
    storage: &Path,
    mode: Mode,
) -> Result<Report> {
    qualify_with(cmd, state, mode, || {
        fs2::available_space(storage).map_err(Error::Io)
    })
}

pub(super) fn qualify_with(
    cmd: &mut impl Executable,
    state: &Path,
    mode: Mode,
    mut free: impl FnMut() -> Result<u64>,
) -> Result<Report> {
    let host = doctor(cmd)?;
    let db = Journal::open(state, &host)?;
    if !db.unfinished()?.is_empty() {
        return Err(Error::Uncertain(
            "unfinished qualification; run forge vm recover --live first".into(),
        ));
    }
    let before = free()?;
    let required = if mode == Mode::Clone { 128 } else { 88 };
    if before < required * GIB {
        return Err(Error::Check(format!(
            "need {required} GiB free on the Multipass storage volume"
        )));
    }
    let mut report = Report {
        host,
        mode,
        template: None,
        preparation_ms: 0,
        guests: Vec::new(),
        cleanup_ms: 0,
        host_free_before_bytes: before,
        host_free_loaded_bytes: 0,
        host_free_after_bytes: 0,
        observed_disk_growth_bytes: 0,
    };
    let result = exercise(cmd, &db, &mut report).and_then(|()| {
        report.host_free_loaded_bytes = free()?;
        report.observed_disk_growth_bytes =
            i128::from(before) - i128::from(report.host_free_loaded_bytes);
        Ok(())
    });
    let keep = if result.is_ok() {
        report.template.as_deref()
    } else {
        None
    };
    let timer = Instant::now();
    let removed = cleanup(cmd, &db, keep);
    if let Err(err) = result {
        return match removed {
            Ok(()) => Err(err),
            Err(clean) => Err(Error::Uncertain(format!("{err}; cleanup: {clean}"))),
        };
    }
    removed?;
    report.cleanup_ms = timer.elapsed().as_millis();
    report.host_free_after_bytes = free()?;
    if let Some(base) = keep {
        stopped(cmd, base)?;
        db.promote(base, &serde_json::to_string(&report)?)?;
    }
    Ok(report)
}
