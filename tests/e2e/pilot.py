"""Start a real supervisor with a synthetic qualified guest and no daemon access."""
import json
import os
from pathlib import Path
import sqlite3
import sys

cli, origin, work = sys.argv[1:]
state = Path(work)
fake = state / "multipass"
fake.write_text(f"#!{sys.executable}\n" + Path(__file__).with_name("fake_multipass.py").read_text())
fake.chmod(0o700)
(state / "device.json").write_text(json.dumps(dict(server=origin, device_id="node", token="z" * 64)))
base = "forge-base-test"
vm = "forge-pool-" + "a" * 24
with sqlite3.connect(state / "qualification.sqlite3") as db:
    db.execute("CREATE TABLE instances(name TEXT PRIMARY KEY,revision TEXT,driver TEXT,role TEXT,state TEXT,report TEXT)")
    db.execute("INSERT INTO instances VALUES(?,'ubuntu-24.04-r1','qemu','candidate','qualified',NULL)", (base,))
with sqlite3.connect(state / "pool.sqlite3") as db:
    db.execute("CREATE TABLE pool(id INTEGER PRIMARY KEY, device TEXT, snapshot TEXT)")
    guest = dict(name=vm, template=base, stage="ready", claim=None, owned=True)
    snapshot = dict(slots={"0": guest}, generations={}, leader=0, paused=False)
    db.execute("INSERT INTO pool VALUES(1,'node',?)", (json.dumps(snapshot),))
(state / "fake.json").write_text(json.dumps({base: "Stopped", vm: "Running", "other": "Running"}))
args = [cli, "contribute", "--live", "--allow-jobs", "--cpu", "2", "--memory", "5GiB",
        "--disk", "80GiB", "--max-jobs", "1", "--warm-vms", "1"]
os.execve(cli, args, dict(PATH=work, HOME=work, FORGE_STATE_DIR=work, TMPDIR=work))
