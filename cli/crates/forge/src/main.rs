mod control;
mod login;
mod supervisor;
mod transport;
use forge_agent::{Arch, Body, Frame, MAX_BYTES};
use forge_runtime::multipass::{self, Local, Mode};
use std::{
    env,
    error::Error,
    net::{IpAddr, TcpStream, ToSocketAddrs},
    path::{Path, PathBuf},
    process::ExitCode,
    time::Duration,
};
use tungstenite::{Message, client::IntoClientRequest, protocol::WebSocketConfig};

type Result<T> = std::result::Result<T, Box<dyn Error>>;

type Socket = tungstenite::WebSocket<tungstenite::stream::MaybeTlsStream<TcpStream>>;
fn connect(endpoint: &str, token: &str) -> Result<Socket> {
    let mut request = endpoint.into_client_request()?;
    let uri = request.uri();
    let host = uri.host().ok_or("missing host")?.trim_matches(['[', ']']);
    let secure = uri.scheme_str() == Some("wss");
    if !secure
        && (uri.scheme_str() != Some("ws")
            || !host.parse::<IpAddr>().is_ok_and(|ip| ip.is_loopback()))
    {
        return Err("use wss:// or a numeric loopback ws:// address".into());
    }
    let port = uri.port_u16().unwrap_or(if secure { 443 } else { 80 });
    let timeout = Duration::from_secs(10);
    let stream = (host, port)
        .to_socket_addrs()?
        .find_map(|addr| TcpStream::connect_timeout(&addr, timeout).ok())
        .ok_or("could not reach Forge")?;
    // A ready inventory can wait up to 25s for the server to verify
    // GitHub ownership and issue a one-use configuration.
    stream.set_read_timeout(Some(Duration::from_secs(30)))?;
    stream.set_write_timeout(Some(timeout))?;
    request
        .headers_mut()
        .insert("Authorization", format!("Bearer {token}").parse()?);
    let config = WebSocketConfig::default()
        .max_message_size(Some(MAX_BYTES))
        .max_frame_size(Some(MAX_BYTES));
    let (socket, _) = tungstenite::client_tls_with_config(request, stream, Some(config), None)
        .map_err(|_| "WebSocket handshake failed; check endpoint, TLS and agent token")?;
    Ok(socket)
}

fn simulate(endpoint: &str, device: String, token: &str) -> Result<()> {
    let mut socket = connect(endpoint, token)?;
    let mut exchange = |body| -> Result<Body> {
        let frame = Frame {
            v: 1,
            device_id: device.clone(),
            body,
        };
        let payload = serde_json::to_string(&frame)?;
        Frame::decode(payload.as_bytes())?;
        socket.send(Message::text(payload))?;
        loop {
            match socket.read()? {
                Message::Text(text) => {
                    let reply = Frame::decode(text.as_bytes())?;
                    if reply.device_id != device {
                        return Err("unexpected reply device".into());
                    }
                    return Ok(reply.body);
                }
                Message::Ping(_) | Message::Pong(_) => continue,
                _ => return Err("expected a text reply".into()),
            }
        }
    };
    let Body::Welcome { session_epoch } = exchange(Body::Hello {})? else {
        return Err("expected welcome".into());
    };
    let ack = exchange(Body::Heartbeat {
        session_epoch,
        seq: 1,
        arch: if cfg!(target_arch = "aarch64") {
            Arch::Arm64
        } else {
            Arch::X64
        },
        template: "simulated".into(),
        driver: "fake".into(),
        capacity: 0,
        preparing: 0,
        ready: 0,
        claimed: 0,
        retiring: 0,
    })?;
    if ack
        != (Body::Ack {
            session_epoch,
            seq: 1,
        })
    {
        return Err("mismatched heartbeat acknowledgement".into());
    }
    println!(
        "{}",
        serde_json::to_string(&Frame {
            v: 1,
            device_id: device,
            body: ack
        })?
    );
    socket.close(None)?;
    Ok(())
}

fn state_dir() -> Result<PathBuf> {
    if let Some(path) = env::var_os("FORGE_STATE_DIR").filter(|p| !p.is_empty()) {
        return Ok(path.into());
    }
    let home = if cfg!(windows) { "USERPROFILE" } else { "HOME" };
    Ok(PathBuf::from(env::var_os(home).ok_or("set FORGE_STATE_DIR")?).join(".forge"))
}

const HELP: &str = "forge simulate-heartbeat
forge login
forge benchmark --live
forge contribute --live --cpu N --memory NGiB --disk NGiB --max-jobs N [--warm-vms N] [--ac-only] [--allow-jobs]
forge status | pause | resume | stop | credits
forge pool clear-missing --live <exact-name>
forge doctor
forge vm qualify --live <storage-volume-path> [--fresh]
forge vm recover --live [--clear-missing <exact-name>]

doctor checks local Multipass access without creating VMs.
qualify creates two disposable Ubuntu guests. The default also creates
and retains a stopped template. --fresh tests two independent launches.
recover removes unfinished, confirmed qualification VMs only.
--clear-missing acknowledges an absent, unconfirmed creation attempt.";

fn run() -> Result<()> {
    let args: Vec<_> = env::args().skip(1).collect();
    match args.as_slice() {
        [cmd] if cmd == "login" => login::login(),
        [pool, action, live, name]
            if pool == "pool" && action == "clear-missing" && live == "--live" =>
        {
            let dir = state_dir()?;
            let _lock = supervisor::lock(&dir)?;
            let auth = login::Credentials::read(&dir)?;
            let journal = forge_agent::pool::Journal::open(&dir, &auth.device_id)?;
            let mut state = journal.load(&auth.device_id)?;
            let mut runtime = multipass::Runtime::open(Local, &dir)?;
            state.clear_missing(name, &runtime.inventory()?)?;
            journal.save(&state)?;
            Ok(())
        }
        [cmd] if cmd == "credits" => login::Credentials::read(&state_dir()?)?.credits(),
        [cmd] if matches!(cmd.as_str(), "status" | "pause" | "resume" | "stop") => {
            control::send(&state_dir()?, cmd)
        }
        [cmd, live] if cmd == "benchmark" && live == "--live" => {
            let dir = state_dir()?;
            let _lock = supervisor::lock(&dir)?;
            let (host, data) = multipass::benchmark(&mut Local, &dir, forge_benchmark::SCRIPT)?;
            let mut metrics = forge_benchmark::validate(&data)?;
            // The probe uses one qualified clone. Never claim calibration
            // for a larger pool based on an isolated run.
            metrics["configuration"] = serde_json::json!({
                "arch": if host.arch == "aarch64" { "arm64" } else { "x64" },
                "driver":host.driver,"template":multipass::REVISION,
                "vcpu":2,"memory_mib":4096,"disk_gib":40,"concurrency":1
            });
            println!("{}", serde_json::to_string_pretty(&metrics)?);
            Ok(())
        }
        [cmd, live, flags @ ..] if cmd == "contribute" && live == "--live" => {
            let allow_jobs = flags.iter().any(|s| s == "--allow-jobs");
            let limits = supervisor::limits(flags)?;
            if allow_jobs && (limits.max_jobs != 1 || limits.warm > 1) {
                return Err(
                    "the runner pilot requires --max-jobs 1 and at most one standby".into(),
                );
            }
            supervisor::run(&state_dir()?, limits, allow_jobs)
        }
        [cmd] if cmd == "simulate-heartbeat" => {
            let endpoint = env::var("FORGE_AGENT_URL")
                .unwrap_or_else(|_| "ws://127.0.0.1:8080/v1/agent".into());
            let device = env::var("FORGE_DEVICE_ID").unwrap_or_else(|_| "simulator".into());
            let token = env::var("FORGE_AGENT_TOKEN").map_err(|_| "set FORGE_AGENT_TOKEN")?;
            simulate(&endpoint, device, &token)
        }
        [cmd] if cmd == "doctor" => {
            println!(
                "{}",
                serde_json::to_string_pretty(&multipass::doctor(&mut Local)?)?
            );
            Ok(())
        }
        [vm, cmd, live, volume, rest @ ..]
            if vm == "vm" && cmd == "qualify" && live == "--live" && !volume.starts_with('-') =>
        {
            let mode = match rest {
                [] => Mode::Clone,
                [flag] if flag == "--fresh" => Mode::Fresh,
                _ => return Err(HELP.into()),
            };
            let dir = state_dir()?;
            let _lock = supervisor::lock(&dir)?;
            let report = multipass::qualify(&mut Local, &dir, Path::new(volume), mode)?;
            println!("{}", serde_json::to_string_pretty(&report)?);
            Ok(())
        }
        [vm, cmd, live, rest @ ..] if vm == "vm" && cmd == "recover" && live == "--live" => {
            let clear = match rest {
                [] => None,
                [flag, name] if flag == "--clear-missing" => Some(name.as_str()),
                _ => return Err(HELP.into()),
            };
            let dir = state_dir()?;
            let _lock = supervisor::lock(&dir)?;
            multipass::recover(&mut Local, &dir, clear)?;
            Ok(())
        }
        [cmd] if cmd == "--help" || cmd == "-h" => {
            println!("{HELP}");
            Ok(())
        }
        _ => Err(HELP.into()),
    }
}
fn main() -> ExitCode {
    match run() {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("forge: {e}");
            ExitCode::FAILURE
        }
    }
}
