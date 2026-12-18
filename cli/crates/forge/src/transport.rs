//! Keep all network waits off the local inventory loop.
use super::{Result, Socket, connect, login::Credentials};
use forge_agent::{Body, Frame, MAX_BYTES, pool::Pool};
use serde::Deserialize;
use serde_json::Value;
use std::{sync::mpsc, thread, time::Duration};
use tungstenite::Message;

pub enum Event {
    Connected,
    Inventory(i32, mpsc::Sender<(Value, Frame)>),
    Sync(i32, Vec<Frame>, Option<Launch>, bool),
    Offline,
    Revoked,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Assignments {
    v: u8,
    #[serde(rename = "type")]
    kind: String,
    device_id: String,
    session_epoch: i32,
    #[serde(default)]
    drain: bool,
    offers: Vec<Frame>,
    launch: Option<Launch>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Launch {
    pub command_id: String,
    pub vm: String,
    pub jit_config: String,
}

fn exchange(socket: &mut Socket, request: impl serde::Serialize) -> Result<String> {
    let data = serde_json::to_string(&request)?;
    if data.len() > MAX_BYTES {
        return Err("inventory exceeds protocol limit".into());
    }
    socket.send(Message::text(data))?;
    loop {
        match socket.read()? {
            Message::Text(text) => return Ok(text.to_string()),
            Message::Ping(_) | Message::Pong(_) => continue,
            _ => return Err("session closed".into()),
        }
    }
}

fn session(c: &Credentials, tx: &mpsc::Sender<Event>) -> Result<()> {
    let endpoint = format!("{}/v1/agent", c.server.replacen("http", "ws", 1));
    let mut socket = connect(&endpoint, &c.token)?;
    let id = &c.device_id;
    let hello = Frame {
        v: 1,
        device_id: id.clone(),
        body: Body::Hello {},
    };
    let welcome = Frame::decode(exchange(&mut socket, hello)?.as_bytes())?;
    let Body::Welcome { session_epoch } = welcome.body else {
        return Err("welcome expected".into());
    };
    if welcome.device_id != *id {
        return Err("device mismatch".into());
    }
    tx.send(Event::Connected)?;
    for seq in 1..i32::MAX {
        let (reply, rx) = mpsc::channel();
        tx.send(Event::Inventory(session_epoch, reply))?;
        let (inventory, mut heartbeat) = rx.recv_timeout(Duration::from_secs(5))?;
        let execution = inventory["runner"] == true;
        let snapshot: Assignments = serde_json::from_str(&exchange(&mut socket, inventory)?)
            .map_err(|_| "invalid assignment snapshot")?;
        if snapshot.kind != "assignments"
            || snapshot.v != 1
            || snapshot.session_epoch != session_epoch
            || snapshot.device_id != *id
        {
            return Err("invalid assignment snapshot".into());
        }
        let offers = snapshot.offers;
        if !Pool::validate_snapshot(&offers, id, session_epoch)
            || snapshot.launch.as_ref().is_some_and(|launch| {
                !execution || !offers.iter().any(|f| matches!(&f.body,Body::Offer{command_id,..} if *command_id == launch.command_id))
            })
        {
            return Err("invalid offer".into());
        }
        if let Body::Heartbeat { seq: s, .. } = &mut heartbeat.body {
            *s = seq;
        }
        let ack = Frame::decode(exchange(&mut socket, heartbeat)?.as_bytes())?;
        if ack.device_id != *id || ack.body != (Body::Ack { session_epoch, seq }) {
            return Err("ack mismatch".into());
        }
        tx.send(Event::Sync(
            session_epoch,
            offers,
            snapshot.launch,
            snapshot.drain,
        ))?;
        // Report short-lived startup and teardown transitions promptly.
        thread::sleep(Duration::from_secs(if execution { 3 } else { 15 }));
    }
    Ok(())
}

pub fn start(c: Credentials) -> mpsc::Receiver<Event> {
    let (tx, rx) = mpsc::channel();
    thread::spawn(move || {
        loop {
            if let Err(e) = session(&c, &tx) {
                eprintln!("agent disconnected: {e}");
            }
            if tx.send(Event::Offline).is_err() {
                break;
            }
            if c.revoked() {
                let _ = tx.send(Event::Revoked);
                break;
            }
            thread::sleep(Duration::from_secs(5));
        }
    });
    rx
}
