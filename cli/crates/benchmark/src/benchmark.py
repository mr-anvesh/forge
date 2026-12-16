"""Fixed synthetic tasks for the disposable Ubuntu probe only."""
import gzip
import hashlib
import json
import os
from pathlib import Path
import statistics
import subprocess
import tempfile
import time

data = bytes(range(256)) * 32768
buffer = bytearray(len(data))


def measure(task):
    samples = []
    for _ in range(3):
        start = time.perf_counter_ns()
        task()
        samples.append(time.perf_counter_ns() - start)
    return statistics.median(samples)


def command(*argv):
    subprocess.run(argv, check=True, stdout=subprocess.DEVNULL, timeout=12)


def compile_sources():
    command("rustc", "test.rs", "-O", "-o", "rust-test")
    command("c++", "-O2", "test.cpp", "-o", "cpp-test")


def disk():
    with open("scratch", "wb") as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())


def memory():
    for _ in range(64):
        buffer[:] = data


with tempfile.TemporaryDirectory() as directory:
    os.chdir(directory)
    Path("test.rs").write_text('fn main(){println!("{}", (1..100000i64).sum::<i64>());}')
    Path("test.cpp").write_text('#include <vector>\nint main(){std::vector<int> v(999);return v[0];}')
    # Bundle a fixed dependency graph without fetching npm packages.
    for i in range(128):
        Path(f"mod{i}.js").write_text(f"export function f{i}(x) {{" + "x+=1;" * 160 + "return x;}")
    Path("entry.js").write_text("".join(f'import {{f{i}}} from "./mod{i}.js";\n' for i in range(128)))
    Path("test.js").write_text(r"""
const fs = require("fs");
const entry = fs.readFileSync("entry.js", "utf8");
const bundle = entry.replace(/import \{(f\d+)\} from "(.+?)";/g, (_, name, file) => {
    const source = fs.readFileSync(file, "utf8");
    if (!source.startsWith("export function " + name + "(")) throw Error("unresolved import");
    return source.slice(7);
});
new (require("vm").Script)(bundle);
fs.writeFileSync("bundle.js", bundle);
""")
    measurements = {
        "compile": measure(compile_sources),
        "javascript": measure(lambda: command("node", "test.js")),
        "compression": measure(lambda: gzip.decompress(gzip.compress(data))),
        "memory": measure(memory),
        "disk": measure(disk),
        "crypto": measure(lambda: hashlib.sha256(data).digest()),
    }
    print(json.dumps({"suite": "forge-linux-r2", "median_ns": measurements, "unix_time": int(time.time())}))
