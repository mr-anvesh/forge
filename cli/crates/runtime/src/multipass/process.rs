//! The CLI boundary. A timeout only terminates the client. The Multipass
//! daemon may still be completing the operation, so callers must reconcile.
use std::io::{self, Read, Write};
use std::process::{Command, Stdio};
use std::sync::mpsc;
use std::thread;
use std::time::{Duration, Instant};

use super::{Error, Result};

const LIMIT: u64 = 1024 * 1024;

pub trait Executable {
    fn invoke(&mut self, args: &[&str], timeout: Duration) -> Result<Vec<u8>>;
}

pub struct Local;

impl Executable for Local {
    fn invoke(&mut self, args: &[&str], timeout: Duration) -> Result<Vec<u8>> {
        run("multipass", args, timeout)
    }
}

fn capture(pipe: impl Read) -> io::Result<Vec<u8>> {
    let mut bytes = Vec::new();
    pipe.take(LIMIT + 1).read_to_end(&mut bytes)?;
    if bytes.len() > LIMIT as usize {
        return Err(io::Error::new(
            io::ErrorKind::FileTooLarge,
            "Multipass exceeded the output limit",
        ));
    }
    Ok(bytes)
}

fn run(program: &str, args: &[&str], timeout: Duration) -> Result<Vec<u8>> {
    run_with_input(program, args, timeout, None)
}

fn run_with_input(
    program: &str,
    args: &[&str],
    timeout: Duration,
    input: Option<String>,
) -> Result<Vec<u8>> {
    let private = input.is_some();
    let op = args.first().copied().unwrap_or(program).to_owned();
    let mut child = Command::new(program)
        .args(args)
        .env_remove("FORGE_AGENT_TOKEN")
        .env_remove("FORGE_DATABASE_URL")
        .stdin(if private {
            Stdio::piped()
        } else {
            Stdio::null()
        })
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|source| Error::Spawn {
            program: program.into(),
            source,
        })?;
    let deadline = Instant::now() + timeout;
    let writer = input.map(|secret| {
        let mut pipe = child.stdin.take().unwrap();
        thread::spawn(move || pipe.write_all(secret.as_bytes()))
    });
    let (tx, rx) = mpsc::channel();
    let stdout = child.stdout.take().unwrap();
    let stderr = child.stderr.take().unwrap();
    let out = tx.clone();
    thread::spawn(move || {
        let _ = out.send((true, capture(stdout)));
    });
    thread::spawn(move || {
        let _ = tx.send((false, capture(stderr)));
    });
    let mut streams = [Vec::new(), Vec::new()];
    let result = (|| {
        for _ in 0..2 {
            let (is_out, data) = rx
                .recv_timeout(deadline.saturating_duration_since(Instant::now()))
                .map_err(|_| Error::Timeout(op.clone()))?;
            streams[is_out as usize] = data?;
        }
        let status = loop {
            if let Some(s) = child.try_wait()? {
                break s;
            }
            if Instant::now() >= deadline {
                return Err(Error::Timeout(op.clone()));
            }
            thread::sleep(Duration::from_millis(10));
        };
        if let Some(writer) = writer {
            writer
                .join()
                .map_err(|_| Error::Check("guest input failed".into()))??;
        }
        let [stderr, stdout] = streams;
        if private && !status.success() {
            return Err(Error::Check("runner bootstrap failed".into()));
        }
        if !status.success() {
            return Err(Error::Command {
                op,
                status: status.code(),
                detail: String::from_utf8_lossy(&stderr)
                    .trim()
                    .chars()
                    .take(1024)
                    .collect(),
            });
        }
        Ok(stdout)
    })();
    if result.is_err() {
        let _ = child.kill();
        let _ = child.wait();
    }
    result
}

impl super::Runtime<Local> {
    pub fn launch(&mut self, name: &str, config: String, remaining: u64) -> Result<()> {
        if remaining == 0
            || config.is_empty()
            || !config
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || b"+/=".contains(&c))
        {
            return Err(Error::Check("invalid runner input".into()));
        }
        run_with_input(
            "multipass",
            &[
                "exec",
                "--no-map-working-directory",
                name,
                "--",
                "sudo",
                "-n",
                "/bin/bash",
                "-c",
                include_str!("launch.sh"),
                "forge-launch",
                &remaining.to_string(),
            ],
            super::NORMAL,
            Some(config),
        )?;
        Ok(())
    }
    pub fn runner_active(&mut self, name: &str) -> Result<bool> {
        let status = self.cmd.invoke(
            &[
                "exec",
                "--no-map-working-directory",
                name,
                "--",
                "systemctl",
                "show",
                "-p",
                "ActiveState",
                "--value",
                "forge-runner.service",
            ],
            super::NORMAL,
        )?;
        match status.trim_ascii() {
            b"active" | b"activating" => Ok(true),
            b"inactive" | b"failed" | b"deactivating" => Ok(false),
            _ => Err(Error::Check("unknown runner state".into())),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[cfg(unix)]
    #[test]
    fn bootstrap_input_is_private() {
        let secret = "synthetic-private-data";
        let err = run_with_input(
            "/bin/sh",
            &["-c", "cat >&2; exit 9"],
            Duration::from_secs(2),
            Some(secret.into()),
        )
        .unwrap_err();
        assert!(!format!("{err:?}").contains(secret));
        assert_eq!(
            run_with_input("/bin/cat", &[], Duration::from_secs(2), Some(secret.into())).unwrap(),
            secret.as_bytes()
        );
        assert!(
            Command::new("/bin/bash")
                .args(["-n", "-c", include_str!("launch.sh")])
                .status()
                .unwrap()
                .success()
        );
    }
    #[test]
    fn bounded_capture() {
        assert_eq!(
            capture(io::repeat(0)).unwrap_err().kind(),
            io::ErrorKind::FileTooLarge
        );
    }

    #[cfg(unix)]
    #[test]
    fn real_process_handles_deadline_and_arguments() {
        assert!(matches!(
            run("/bin/sleep", &["4"], Duration::from_millis(25)),
            Err(Error::Timeout(_))
        ));
        assert_eq!(
            run("/bin/echo", &["a b", "$HOME"], Duration::from_secs(2)).unwrap(),
            b"a b $HOME\n"
        );
        assert!(matches!(
            run("/usr/bin/false", &[], Duration::from_secs(2)),
            Err(Error::Command { .. })
        ));
    }
}
