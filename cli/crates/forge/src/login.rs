use super::{Result, state_dir};
use serde::{Deserialize, Serialize};
use std::{
    env, fs,
    io::Write,
    path::Path,
    process::{Command, Stdio},
    time::Duration,
};

#[derive(Serialize, Deserialize, Clone)]
pub(crate) struct Credentials {
    pub server: String,
    pub device_id: String,
    pub token: String,
}

pub(crate) fn secret<const N: usize>() -> String {
    let mut buf = [0u8; N];
    getrandom::fill(&mut buf).expect("system random source unavailable");
    buf.iter().map(|n| format!("{n:02x}")).collect()
}

pub(crate) fn private_dir(dir: &Path) -> Result<()> {
    let mut builder = fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        builder.mode(0o700);
    }
    builder.create(dir)?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        let stat = fs::symlink_metadata(dir)?;
        if !stat.is_dir() || stat.uid() != unsafe { libc::geteuid() } {
            return Err("expected a private state directory owned by this user".into());
        }
        if stat.mode() & 0o077 != 0 {
            return Err("state directory must be user-only (chmod 700)".into());
        }
    }
    Ok(())
}

fn origin() -> Result<String> {
    let base = env::var("FORGE_SERVER_URL").unwrap_or_else(|_| "http://127.0.0.1:8080".into());
    let base = base.trim_end_matches('/');
    let url = base.parse::<tungstenite::http::Uri>()?;
    let host = url
        .host()
        .ok_or("expected a server host")?
        .trim_matches(['[', ']']);
    if url.path() != "/"
        || url.query().is_some()
        || base.contains(['@', '#'])
        || !(url.scheme_str() == Some("https")
            || (url.scheme_str() == Some("http")
                && host
                    .parse::<std::net::IpAddr>()
                    .is_ok_and(|ip| ip.is_loopback())))
    {
        return Err("FORGE_SERVER_URL must be an HTTPS origin or numeric HTTP loopback".into());
    }
    Ok(base.to_owned())
}

impl Credentials {
    pub fn revoked(&self) -> bool {
        matches!(self.api("/v1/devices/me", None), Ok((401, _)))
    }
    pub fn read(dir: &Path) -> Result<Self> {
        let bytes = fs::read(dir.join("device.json")).map_err(|_| "run forge login first")?;
        Ok(serde_json::from_slice(&bytes)?)
    }
    // curl is available on the target hosts. Keep bearer tokens off argv
    // and don't follow redirects, use .curlrc or forward to another origin.
    fn api(&self, path: &str, data: Option<String>) -> Result<(u16, Vec<u8>)> {
        let mut cmd = Command::new("curl");
        cmd.args([
            "--disable",
            "--silent",
            "--show-error",
            "--max-time",
            "10",
            "--max-filesize",
            "16384",
            "--header",
            "@-",
            "--write-out",
            "%{http_code}",
        ]);
        if let Some(body) = data {
            cmd.args([
                "--header",
                "Content-Type: application/json",
                "--data",
                &body,
            ]);
        }
        let mut child = cmd
            .arg(format!("{}{path}", self.server))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()?;
        writeln!(
            child.stdin.take().unwrap(),
            "Authorization: Bearer {}",
            self.token
        )?;
        let mut out = child.wait_with_output()?;
        if !out.status.success() || out.stdout.len() < 3 {
            return Err("device API unavailable".into());
        }
        let code = out.stdout.split_off(out.stdout.len() - 3);
        Ok((std::str::from_utf8(&code)?.parse()?, out.stdout))
    }
    pub fn credits(&self) -> Result<()> {
        let (code, data) = self.api("/v1/devices/me", None)?;
        if code != 200 {
            return Err("device not authorized".into());
        }
        println!("{}", String::from_utf8(data)?.trim());
        Ok(())
    }
}

pub(crate) fn login() -> Result<()> {
    let dir = state_dir()?;
    private_dir(&dir)?;
    let file = dir.join("device.json");
    if file.exists() {
        return Err("already paired; use a separate state directory for another identity".into());
    }
    let mut c = Credentials {
        server: origin()?,
        token: secret::<32>(),
        device_id: String::new(),
    };
    let name = env::var("FORGE_DEVICE_NAME")
        .unwrap_or_else(|_| format!("{}-{}", env::consts::OS, env::consts::ARCH));
    let (status, raw) = c.api(
        "/v1/devices/enroll",
        Some(serde_json::json!({"name":name}).to_string()),
    )?;
    if status != 200 {
        return Err(format!("enrollment returned HTTP {status}").into());
    }
    #[derive(Deserialize)]
    struct Pair {
        device_id: String,
        user_code: String,
    }
    let pair: Pair = serde_json::from_slice(&raw)?;
    c.device_id = pair.device_id;
    println!(
        "Open {}/devices and approve code {} for {} within five minutes.",
        c.server, pair.user_code, c.device_id
    );
    std::io::stdout().flush()?;
    let start = std::time::Instant::now();
    while start.elapsed() < Duration::from_secs(300) {
        std::thread::sleep(Duration::from_secs(2));
        let (status, data) = c.api("/v1/devices/me", None)?;
        if status == 202 {
            continue;
        }
        if status != 200
            || serde_json::from_slice::<serde_json::Value>(&data)?["device_id"] != c.device_id
        {
            return Err("approval expired or rejected".into());
        }
        let mut tmp = tempfile::NamedTempFile::new_in(&dir)?;
        serde_json::to_writer(&mut tmp, &c)?;
        tmp.as_file().sync_all()?;
        tmp.persist_noclobber(file)?;
        println!("Paired {}", c.device_id);
        return Ok(());
    }
    Err("approval expired".into())
}
