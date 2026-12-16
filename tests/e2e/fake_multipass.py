"""Included in supervisor.py's temporary PATH. Simulates one qualified template."""
import json
import os
from pathlib import Path
import platform
import sys
import time

state = Path(os.environ["FORGE_STATE_DIR"]) / "fake.json"
vms = json.loads(state.read_text())
args = sys.argv[1:]
op = args[0]
if op == "wait-ready":
    pass
elif op == "version":
    print('{"multipass":"1.17.2","multipassd":"1.17.2"}')
elif op == "get":
    print("qemu")
elif op == "help":
    print("--purge")
elif op == "list":
    print(json.dumps({"list": [dict(name=k, state=v) for k, v in vms.items()]}))
elif op == "info":
    print(json.dumps({"errors": [], "info": {args[1]: {"state": vms[args[1]], "mounts": {}}}}))
elif op == "exec" and args[-2] == "forge-launch":
    assert args[4:8] == ["sudo", "-n", "/bin/bash", "-c"]
    assert vms[args[2]] == "Running" and 0 < int(args[-1]) <= 1080
    assert sys.stdin.read() == "cHJpdmF0ZQ==" and "cHJpdmF0ZQ==" not in str(args)
    with state.with_name("launched").open("x") as f:
        f.write(args[2])
elif op == "exec" and args[-1] == "forge-runner.service":
    assert state.with_name("launched").read_text() == args[2]
    print("inactive" if state.with_name("exited").exists() else "active")
elif op == "exec" and args[-1] == "--wait":
    pass
elif op == "transfer":
    assert args[2].endswith(":/tmp/forge-benchmark.py")
    script = Path(args[1]).read_text()
    compile(script, "benchmark.py", "exec")
elif op == "exec" and args[-1] == "/tmp/forge-benchmark.py":
    if "python3" in args:
        components = "compile javascript compression memory disk crypto".split()
        print(json.dumps(dict(suite="forge-linux-r2", unix_time=int(time.time()),
                              median_ns={key: 100 for key in components})))
    else:
        assert "chmod" in args
elif op == "exec" and args[-1] == "/usr/local/bin/forge-check":
    versions = {key: "1" for key in "docker buildx compose git node npm python rust cargo go cc".split()}
    versions["runner"] = "2.339.0"
    arch = "aarch64" if platform.machine() in ("aarch64", "arm64") else "x86_64"
    print(json.dumps(dict(arch=arch, cpu=2, memory_kib=4000000, disk_bytes=40 << 30,
                          free_bytes=25 << 30, unix_time=int(time.time()), revision="ubuntu-24.04-r1",
                          machine="a"*32, ssh="SHA256:"+"a"*43, packages="f"*64, versions=versions)))
elif op in ("clone", "start", "stop", "delete"):
    name = args[3] if op == "clone" else args[2] if op == "delete" else args[1]
    assert name.startswith(("forge-pool-", "forge-probe-"))
    if op == "clone":
        assert name not in vms and vms[args[1]] == "Stopped"
    else:
        assert name in vms
    if op == "delete":
        assert args[1] == "--purge" and vms.pop(name) == "Stopped"
    else:
        vms[name] = "Running" if op == "start" else "Stopped"
    state.write_text(json.dumps(vms))
else:
    raise RuntimeError(args)
