"""Local device approval and offline control test. No real Multipass or GitHub."""
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

from heartbeat import AGENT as CLI, SERVER, wait_for_listener

HTTP = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def approve(origin, key, action, device, expected):
    form = urllib.parse.urlencode(dict(operator=key, action=action, id=device)).encode()
    try:
        with HTTP.open(origin + "/devices", data=form, timeout=5) as response:
            status = response.status
    except urllib.error.HTTPError as error:
        status = error.code
    if status != expected:
        raise RuntimeError(f"{action}: expected {expected}, got {status}")


def wait_for(test):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        if test():
            return
        time.sleep(0.2)
    raise RuntimeError("timed out waiting for supervisor")


def stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=7)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def exercise(tmp, server, operator, origin):
    # Do not inherit any executable lookup paths. Only the fake and curl
    # are available to CLI subprocesses. No live daemon is ever needed.
    state = tmp / "state"
    (tmp / "curl").symlink_to(shutil.which("curl"))
    fake = tmp / "multipass"
    fake.write_text(f"#!{sys.executable}\n" + Path(__file__).with_name("fake_multipass.py").read_text())
    fake.chmod(0o700)
    env = dict(PATH=str(tmp), FORGE_STATE_DIR=str(state), FORGE_SERVER_URL=origin,
               NO_PROXY="*", HOME=str(tmp), TMPDIR=str(tmp))
    if "--missing-volume" in sys.argv:
        # Exercise the zero-free-space path without filling the host disk.
        env["FORGE_STORAGE_PATH"] = str(tmp / "absent-volume")

    def cli(*args):
        return json.loads(subprocess.check_output([CLI, *args], env=env, timeout=10))

    login = subprocess.Popen([CLI, "login"], env=env, text=True, stdout=subprocess.PIPE)
    try:
        line = login.stdout.readline()
        code, device = re.search(r"approve code (\S+) for (node-\S+) ", line).groups()
        approve(origin, "wrong", "approve", code, 403)
        approve(origin, operator, "approve", code, 200)
        approve(origin, operator, "approve", code, 404)
        assert login.wait(timeout=10) == 0
    finally:
        stop(login)
    assert (state / "device.json").stat().st_mode & 0o077 == 0
    assert cli("credits") == {"device_id": device, "credits": None}

    # A Phase B fixture acquired independently of any local VM installation.
    with sqlite3.connect(state / "qualification.sqlite3") as db:
        db.execute("CREATE TABLE instances(name TEXT PRIMARY KEY,revision TEXT,driver TEXT,role TEXT,state TEXT,report TEXT)")
        db.execute("INSERT INTO instances VALUES('forge-base-test','ubuntu-24.04-r1','qemu','candidate','qualified',NULL)")
    (state / "fake.json").write_text(json.dumps({"forge-base-test": "Stopped", "other": "Running"}))
    report = cli("benchmark", "--live")
    assert report["median_ns"]["compile"] == 100 and report["suite"] == "forge-linux-r2"
    assert report["configuration"]["concurrency"] == 1 and report["configuration"]["driver"] == "qemu"
    assert json.loads((state / "fake.json").read_text()) == {"forge-base-test": "Stopped", "other": "Running"}
    args = [CLI, "contribute", "--live", "--cpu", "4", "--memory", "10GiB",
            "--disk", "140GiB", "--max-jobs", "2", "--warm-vms", "1"]
    supervisor = subprocess.Popen(args, env=env)
    try:
        wait_for(lambda: (state / "control.sock").exists())
        wait_for(lambda: cli("status")["online"])
        status = cli("status")
        assert status["template"] == "ubuntu-24.04-r1" and status["source"] == "forge-base-test"
        if "--missing-volume" in sys.argv:
            assert status["capacity"] == 0
        if not status["capacity"]:
            # Small CI hosts can lack room for a new guest. Simulate a guest
            # created before free space fell, keeping production limits intact.
            assert cli("stop")["stopping"]
            assert supervisor.wait(timeout=10) == 0
            name = "forge-pool-" + "a" * 24
            machines = json.loads((state / "fake.json").read_text())
            machines[name] = "Running"
            (state / "fake.json").write_text(json.dumps(machines))
            with sqlite3.connect(state / "pool.sqlite3") as db:
                snapshot = json.loads(db.execute("SELECT snapshot FROM pool WHERE id=1").fetchone()[0])
                assert not snapshot["slots"]
                snapshot["slots"]["0"] = dict(name=name, template="forge-base-test",
                                              stage="ready", claim=None, owned=True)
                db.execute("UPDATE pool SET snapshot=? WHERE id=1", (json.dumps(snapshot),))
            supervisor = subprocess.Popen(args, env=env)
            wait_for(lambda: (state / "control.sock").exists())
            print("Using a pre-existing simulated VM on a low-capacity host")
        wait_for(lambda: cli("status")["slots"]["ready"] == 1)
        previous = cli("status")["instances"]["0"]["name"]
        supervisor.kill()
        supervisor.wait(timeout=5)
        # Leave the stale socket and SQLite snapshot for the next process.
        stale_socket = (state / "control.sock").stat()
        supervisor = subprocess.Popen(args, env=env)

        def rebound():
            try:
                return (state / "control.sock").stat().st_ctime_ns != stale_socket.st_ctime_ns
            except FileNotFoundError:
                return False

        wait_for(rebound)
        wait_for(lambda: cli("status")["slots"]["ready"] == 1)
        assert cli("status")["instances"]["0"]["name"] == previous
        print("Warm VM resumed after supervisor restart")
        assert cli("pause")["paused"]
        wait_for(lambda: cli("status")["slots"]["retiring"] == 0)
        assert not cli("resume")["paused"]
        approve(origin, operator, "revoke", device, 200)
        assert subprocess.run([CLI, "credits"], env=env, capture_output=True, timeout=10).returncode != 0
        stop(server)
        # Local commands still work with no server.
        assert cli("pause")["paused"]
        assert cli("stop")["stopping"]
        assert supervisor.wait(timeout=10) == 0
    finally:
        stop(supervisor)
    assert json.loads((state / "fake.json").read_text()) == {"forge-base-test": "Stopped", "other": "Running"}
    print("Pairing, single-use approval, inventory sync, revocation and offline controls passed")


def main():
    operator = secrets.token_hex(32)
    env = dict(FORGE_ADDR="127.0.0.1:0", FORGE_DATABASE_URL=os.environ["FORGE_TEST_DATABASE_URL"],
               FORGE_AGENT_TOKEN=secrets.token_hex(32), FORGE_OPERATOR_TOKEN=operator)
    with tempfile.TemporaryDirectory(dir="/tmp") as work:
        tmp = Path(work)
        with (tmp / "server.log").open("w") as log:
            server = subprocess.Popen([SERVER, "start"], env=env, stderr=log)
            try:
                address = wait_for_listener(server, tmp / "server.log")
                exercise(tmp, server, operator, "http://" + address)
            finally:
                stop(server)


if __name__ == "__main__":
    main()
