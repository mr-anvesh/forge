use super::journal::Journal;
use super::qualification::qualify_with;
use super::*;
use serde_json::{Value, json};
use std::{
    path::Path,
    time::{SystemTime, UNIX_EPOCH},
};

const FOREIGN: &str = "forge-probe-do-not-touch";
struct Fake {
    vms: BTreeMap<String, String>,
    calls: Vec<Vec<String>>,
    manifest: Value,
    identity: usize,
    fault: &'static str,
    state: std::path::PathBuf,
}

impl Fake {
    fn new(dir: &Path) -> Self {
        let versions = json!({"runner":RUNNER_VERSION,"docker":"28","buildx":"1","compose":"2",
            "git":"2","node":"18","npm":"9","python":"3","rust":"1","cargo":"1","go":"1","cc":"13"});
        Self {
            vms: BTreeMap::from([(FOREIGN.into(), "Running".into())]),
            calls: vec![],
            identity: 0,
            fault: "",
            state: dir.to_owned(),
            manifest: json!({"revision":REVISION,"arch":std::env::consts::ARCH,
             "cpu":2,"memory_kib":4000000,"disk_bytes":40*GIB,"free_bytes":30*GIB,
             "packages":"f".repeat(64),"versions":versions,
             "unix_time":SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs()}),
        }
    }

    fn create(&mut self, name: &str, state: &str) {
        let handle = rusqlite::Connection::open(self.state.join("qualification.sqlite3")).unwrap();
        let journal_state: String = handle
            .query_row("SELECT state FROM instances WHERE name=?1", [name], |r| {
                r.get(0)
            })
            .unwrap();
        assert_eq!(journal_state, "pending", "missing pre-create intent");
        assert!(self.vms.insert(name.into(), state.into()).is_none());
    }

    fn count(&self, verb: &str) -> usize {
        self.calls.iter().filter(|a| a[0] == verb).count()
    }

    fn run(&mut self, mode: Mode) -> Result<Report> {
        let path = self.state.clone();
        let mut sizes = [150, 124, 142].into_iter();
        qualify_with(self, &path, mode, || Ok(sizes.next().unwrap() * GIB))
    }
}

impl Executable for Fake {
    fn invoke(&mut self, args: &[&str], timeout: Duration) -> Result<Vec<u8>> {
        assert!(timeout > Duration::ZERO && timeout <= Duration::from_secs(930));
        assert!(!args.contains(&"--all"));
        assert!(!args.contains(&FOREIGN));
        self.calls
            .push(args.iter().map(|s| s.to_string()).collect());
        let value = match args {
            ["wait-ready", "--timeout", "30"] => return Ok(vec![]),
            ["version", "--format", "json"] => {
                json!({"multipass":"1.17.2","multipassd":if self.fault=="wrong-version" {"1.16.0"} else {"1.17.2"}})
            }
            ["get", "local.driver"] => {
                return Ok(if cfg!(windows) {
                    b"hcs\n".to_vec()
                } else {
                    b"qemu\n".to_vec()
                });
            }
            ["help", "delete"] => {
                return Ok(if self.fault == "no-purge" {
                    b"--force".to_vec()
                } else {
                    b"-p, --purge   Permanently delete".to_vec()
                });
            }
            ["list", "--format", "json"] => {
                if self.fault == "bad-list" {
                    return Ok(b"{}".to_vec());
                }
                json!({"list":self.vms.iter().map(|(k,v)|json!({"name":k,"state":v,"ipv4":[]})).collect::<Vec<_>>()})
            }
            ["info", name, "--format", "json"] => {
                let mounts = if self.fault == "mounted" {
                    json!({"/home/ubuntu/Home": {"source_path":"/users/example"}})
                } else {
                    json!({})
                };
                json!({"errors":[],"info":{(*name): {"state": self.vms[*name], "mounts":mounts}}})
            }
            [
                "launch",
                "24.04",
                "--name",
                name,
                "--cpus",
                "2",
                "--memory",
                "4G",
                "--disk",
                "40G",
                "--cloud-init",
                path,
                "--timeout",
                "900",
            ] => {
                assert_eq!(std::fs::read_to_string(path).unwrap(), RECIPE);
                self.create(name, "Running");
                return Ok(vec![]);
            }
            ["stop", name] => {
                if self.fault != "stop-failed" {
                    *self.vms.get_mut(*name).unwrap() = "Stopped".into()
                }
                return Ok(vec![]);
            }
            ["clone", base, "--name", name] => {
                assert_eq!(self.vms[*base], "Stopped");
                self.create(name, "Stopped");
                if self.fault == "timeout" {
                    return Err(Error::Timeout("clone".into()));
                }
                return Ok(vec![]);
            }
            ["start", name, "--timeout", "90"] => {
                *self.vms.get_mut(*name).unwrap() = "Running".into();
                return Ok(vec![]);
            }
            ["exec", "--no-map-working-directory", name, "--", rest @ ..] => {
                assert_eq!(self.vms[*name], "Running");
                match rest {
                    ["cloud-init", "status", "--wait"]
                    | ["sudo", "cloud-init", "clean", "--logs", "--machine-id"] => {
                        return Ok(vec![]);
                    }
                    ["sudo", "-Hu", "runner", "/usr/local/bin/forge-check"] => {
                        self.identity += 1;
                        let i = self.identity;
                        let mut data = self.manifest.clone();
                        data["machine"] = json!(format!(
                            "{:032x}",
                            if self.fault == "same-machine" { 1 } else { i }
                        ));
                        data["ssh"] = json!(format!(
                            "SHA256:{:043}",
                            if self.fault == "same-ssh" { 1 } else { i }
                        ));
                        if i == 3 && self.fault == "drift" {
                            data["versions"]["git"] = json!("3")
                        }
                        data
                    }
                    [
                        "sudo",
                        "-Hu",
                        "runner",
                        "/usr/local/bin/forge-isolation-test",
                    ] => {
                        if self.fault == "fixture" {
                            return Err(Error::Check("marker".into()));
                        }
                        if self.fault == "lost-peer" && self.identity == 3 {
                            let first = self
                                .vms
                                .iter_mut()
                                .find(|(n, _)| {
                                    n.starts_with("forge-probe-") && *n != name && *n != FOREIGN
                                })
                                .unwrap();
                            *first.1 = "Stopped".into();
                        }
                        return Ok(b"passed\n".to_vec());
                    }
                    _ => panic!("unexpected guest command {args:?}"),
                }
            }
            ["delete", "--purge", name] => {
                assert_eq!(self.vms[*name], "Stopped");
                if self.fault != "not-deleted" {
                    self.vms.remove(*name);
                }
                return Ok(vec![]);
            }
            _ => panic!("unexpected command {args:?}"),
        };
        Ok(serde_json::to_vec(&value).unwrap())
    }
}

#[test]
fn two_clones_one_retained_template_and_no_foreign_deletes() {
    let dir = tempfile::tempdir().unwrap();
    let mut fake = Fake::new(dir.path());
    let first = fake.run(Mode::Clone).unwrap();
    assert_eq!(first.guests.len(), 2);
    assert_eq!(first.observed_disk_growth_bytes, 26 * i128::from(GIB));
    assert_eq!(fake.count("launch"), 1);
    assert_eq!(fake.count("clone"), 2);
    assert_eq!(fake.count("delete"), 2);
    assert_eq!(fake.vms.len(), 2);
    let base = first.template.unwrap();
    assert_eq!(fake.vms[&base], "Stopped");
    let old = fake.vms.clone();
    assert!(fake.run(Mode::Clone).is_ok_and(|r| r.template.is_some()));
    assert_eq!(fake.vms[&base], "Stopped");
    fake.fault = "fixture";
    let qualified = fake.vms.clone();
    assert!(fake.run(Mode::Clone).is_err());
    assert_eq!(fake.vms, qualified);
    recover(&mut fake, dir.path(), None).unwrap();
    assert!(old.keys().all(|k| fake.vms.contains_key(k)));
}

#[test]
fn fresh_does_not_clone_or_retain_any_guest() {
    let dir = tempfile::tempdir().unwrap();
    let mut fake = Fake::new(dir.path());
    let report = fake.run(Mode::Fresh).unwrap();
    assert_eq!(report.guests.len(), 2);
    assert!(report.template.is_none());
    assert_eq!(fake.count("launch"), 2);
    assert_eq!(fake.count("clone"), 0);
    assert_eq!(fake.vms.len(), 1);
}

#[test]
fn preflight_fails_closed() {
    for fault in ["wrong-version", "no-purge", "bad-list"] {
        let dir = tempfile::tempdir().unwrap();
        let mut fake = Fake::new(dir.path());
        fake.fault = fault;
        assert!(fake.run(Mode::Clone).is_err());
        assert_eq!(fake.count("launch"), 0);
    }
    let dir = tempfile::tempdir().unwrap();
    let mut fake = Fake::new(dir.path());
    assert!(qualify_with(&mut fake, dir.path(), Mode::Clone, || Ok(127 * GIB)).is_err());
    assert_eq!(fake.count("launch"), 0);
}

#[test]
fn mismatched_identities_or_failed_checks_retire_candidates() {
    for fault in [
        "same-machine",
        "same-ssh",
        "drift",
        "fixture",
        "mounted",
        "lost-peer",
    ] {
        let dir = tempfile::tempdir().unwrap();
        let mut fake = Fake::new(dir.path());
        fake.fault = fault;
        assert!(
            matches!(fake.run(Mode::Clone), Err(Error::Check(_))),
            "{fault}"
        );
        assert_eq!(fake.vms.len(), 1);
        if fault == "mounted" {
            assert_eq!(fake.count("exec"), 0);
        }
    }
}

#[test]
fn rejects_bad_guest_resources_arch_clock_and_tools() {
    for (key, val) in [
        ("arch", json!("other")),
        ("cpu", json!(1)),
        ("free_bytes", json!(19 * GIB)),
        ("memory_kib", json!(1024)),
        ("disk_bytes", json!(30 * GIB)),
        ("unix_time", json!(10)),
        ("versions", json!({"runner":RUNNER_VERSION})),
        ("revision", json!("old")),
    ] {
        let dir = tempfile::tempdir().unwrap();
        let mut fake = Fake::new(dir.path());
        fake.manifest[key] = val;
        assert!(
            matches!(fake.run(Mode::Clone), Err(Error::Check(_))),
            "{key}"
        );
        assert_eq!(fake.count("clone"), 0);
        assert_eq!(fake.vms.len(), 1);
    }
}

#[test]
fn timeout_keeps_unconfirmed_intent_across_restart() {
    let dir = tempfile::tempdir().unwrap();
    let mut fake = Fake::new(dir.path());
    fake.fault = "timeout";
    assert!(matches!(fake.run(Mode::Clone), Err(Error::Uncertain(_))));
    let name = fake
        .vms
        .keys()
        .find(|n| n.as_str() != FOREIGN)
        .unwrap()
        .clone();
    assert!(fake.run(Mode::Clone).is_err());
    assert_eq!(fake.count("clone"), 1);
    assert!(recover(&mut fake, dir.path(), None).is_err());
    assert!(recover(&mut fake, dir.path(), Some(&name)).is_err());
    assert!(fake.vms.contains_key(&name));
    fake.vms.remove(&name);
    recover(&mut fake, dir.path(), Some(&name)).unwrap();
    recover(&mut fake, dir.path(), None).unwrap();
}

#[test]
fn incomplete_teardown_is_reconciled_before_retry() {
    for fault in ["stop-failed", "not-deleted"] {
        let dir = tempfile::tempdir().unwrap();
        let mut fake = Fake::new(dir.path());
        fake.fault = fault;
        assert!(fake.run(Mode::Clone).is_err());
        if fault == "stop-failed" {
            assert_eq!(fake.count("clone"), 0)
        }
        assert!(fake.run(Mode::Clone).is_err());
        fake.fault = "";
        recover(&mut fake, dir.path(), None).unwrap();
        assert_eq!(fake.vms.len(), 1);
    }
}

#[test]
fn journal_has_one_owner() {
    let dir = tempfile::tempdir().unwrap();
    let mut fake = Fake::new(dir.path());
    let host = doctor(&mut fake).unwrap();
    let _locked = Journal::open(dir.path(), &host).unwrap();
    assert!(matches!(fake.run(Mode::Clone), Err(Error::Uncertain(_))));
    assert_eq!(fake.count("launch"), 0);
}

#[test]
fn initial_driver_matrix() {
    assert!(check_driver("windows", "x86_64", "hcs"));
    assert!(check_driver("macos", "aarch64", "qemu"));
    assert!(check_driver("linux", "x86_64", "qemu"));
    assert!(!check_driver("windows", "x86_64", "hyperv"));
    assert!(!check_driver("macos", "aarch64", "applevz"));
}

#[test]
fn guest_usage_is_scoped_and_optional() {
    let data =
        br#"{"info":{"mine":{"memory":{"used":300},"disks":{"a":{"used":"123"},"b":{"used":5}}}}}"#;
    assert_eq!(super::usage_bytes(data, "mine"), Some((300, 128)));
    assert_eq!(super::usage_bytes(data, "other"), None);
    assert_eq!(super::usage_bytes(b"{}", "mine"), None);
}
