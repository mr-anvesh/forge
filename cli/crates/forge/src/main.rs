use forge_agent::{Arch, Body, Frame, MAX_BYTES};
use std::{
    env,
    error::Error,
    net::{IpAddr, TcpStream, ToSocketAddrs},
    process::ExitCode,
    time::Duration,
};
use tungstenite::{Message, client::IntoClientRequest, protocol::WebSocketConfig};

type Result<T> = std::result::Result<T, Box<dyn Error>>;

fn simulate(endpoint: &str, device: String, token: &str) -> Result<()> {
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
    stream.set_read_timeout(Some(timeout))?;
    stream.set_write_timeout(Some(timeout))?;
    request
        .headers_mut()
        .insert("Authorization", format!("Bearer {token}").parse()?);
    let config = WebSocketConfig::default()
        .max_message_size(Some(MAX_BYTES))
        .max_frame_size(Some(MAX_BYTES));
    let (mut socket, _) = tungstenite::client_tls_with_config(request, stream, Some(config), None)
        .map_err(|_| "WebSocket handshake failed; check endpoint, TLS and agent token")?;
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

fn run() -> Result<()> {
    let args: Vec<_> = env::args().skip(1).collect();
    match args.as_slice() {
        [cmd] if cmd == "simulate-heartbeat" => {
            let endpoint = env::var("FORGE_AGENT_URL")
                .unwrap_or_else(|_| "ws://127.0.0.1:8080/v1/agent".into());
            let device = env::var("FORGE_DEVICE_ID").unwrap_or_else(|_| "simulator".into());
            let token = env::var("FORGE_AGENT_TOKEN").map_err(|_| "set FORGE_AGENT_TOKEN")?;
            simulate(&endpoint, device, &token)
        }
        [cmd] if cmd == "--help" || cmd == "-h" => {
            println!(
                "forge simulate-heartbeat\nSend one synthetic heartbeat to FORGE_AGENT_URL using FORGE_AGENT_TOKEN."
            );
            Ok(())
        }
        _ => Err("usage: forge simulate-heartbeat".into()),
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
