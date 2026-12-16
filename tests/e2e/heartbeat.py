"""Run the built Go server and Rust simulator twice against the same test DB."""

import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import tempfile
import time
import urllib.request


ROOT = Path(__file__).resolve().parents[2]
EXE = ".exe" if os.name == "nt" else ""
SERVER = ROOT / "server" / ("forge-server" + EXE)
AGENT = Path(os.environ.get("CARGO_TARGET_DIR", ROOT / "cli/target")) / "debug" / ("forge" + EXE)


def wait_for_listener(process, log):
    deadline = time.monotonic() + 35
    with log.open(encoding="utf-8") as stream:
        while time.monotonic() < deadline:
            line = stream.readline()
            if not line:
                if process.poll() is not None:
                    raise RuntimeError("server exited during startup")
                time.sleep(0.05)
                continue
            event = json.loads(line)
            if event.get("msg") == "listening":
                return event["address"]
    raise TimeoutError("server did not start")


def exercise(env, expected_epoch):
    with tempfile.TemporaryDirectory() as tmp:
        log = Path(tmp) / "server.log"
        with log.open("w", encoding="utf-8") as stderr:
            process = subprocess.Popen(
                [SERVER, "start"], stderr=stderr, env=env,
                creationflags=getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0),
            )
            try:
                address = wait_for_listener(process, log)
                http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
                for path in ("/livez", "/readyz"):
                    with http.open(f"http://{address}{path}", timeout=4) as response:
                        if response.status != 200:
                            raise RuntimeError(f"unexpected {path} result: {response.status}")

                client = dict(env, FORGE_AGENT_URL=f"ws://{address}/v1/agent")
                client.pop("FORGE_DATABASE_URL")
                client.pop("FORGE_TEST_DATABASE_URL")
                args = [AGENT, "simulate-heartbeat"]
                rejected = subprocess.run(
                    args, env=dict(client, FORGE_AGENT_TOKEN=secrets.token_hex(32)),
                    capture_output=True, timeout=15,
                )
                if rejected.returncode == 0:
                    raise RuntimeError("server accepted an incorrect token")
                reply = json.loads(subprocess.check_output(args, env=client, timeout=15))
                expected = {
                    "v": 1, "type": "ack", "device_id": env["FORGE_DEVICE_ID"],
                    "session_epoch": expected_epoch, "seq": 1,
                }
                if reply != expected:
                    raise RuntimeError(f"unexpected reply: {reply}")
            except Exception:
                print(log.read_text(encoding="utf-8"))
                raise
            finally:
                if process.poll() is None:
                    if os.name == "nt":
                        process.send_signal(signal.CTRL_BREAK_EVENT)
                    else:
                        process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
                    raise
            if process.returncode != 0:
                raise RuntimeError(f"shutdown failed: {log.read_text(encoding='utf-8')}")
            if env["FORGE_AGENT_TOKEN"] in log.read_text(encoding="utf-8"):
                raise RuntimeError("token appeared in logs")
        print(f"epoch {expected_epoch}: health, auth, heartbeat and shutdown passed")


def main():
    database = os.environ.get("FORGE_TEST_DATABASE_URL")
    if not database:
        raise SystemExit("set FORGE_TEST_DATABASE_URL to a disposable PostgreSQL database")
    env = dict(
        {key: value for key, value in os.environ.items()
         if not key.startswith("FORGE_GITHUB_") and key not in ("FORGE_BASE_URL", "FORGE_OPERATOR_TOKEN")},
        FORGE_DATABASE_URL=database,
        FORGE_ADDR="127.0.0.1:0",
        FORGE_DEVICE_ID="smoke-" + secrets.token_hex(8),
        FORGE_AGENT_TOKEN=secrets.token_hex(32),
        FORGE_TLS_CERT="", FORGE_TLS_KEY="",
    )
    subprocess.run([SERVER, "migrate"], env=env, check=True, timeout=35)
    exercise(env, 1)
    exercise(env, 2)


if __name__ == "__main__":
    main()
