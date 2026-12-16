//! Forge wire contract and local inventory state machine.
pub mod pool;
use serde::{Deserialize, Serialize};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub const MAX_BYTES: usize = 16 * 1024;

#[derive(Clone, Debug, Deserialize, PartialEq, Serialize)]
pub struct Frame {
    pub v: u8,
    pub device_id: String,
    #[serde(flatten)]
    pub body: Body,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Serialize)]
#[serde(tag = "type", rename_all = "snake_case", deny_unknown_fields)]
pub enum Body {
    Hello {},
    Welcome {
        session_epoch: i32,
    },
    Ack {
        session_epoch: i32,
        seq: i32,
    },
    Heartbeat {
        session_epoch: i32,
        seq: i32,
        arch: Arch,
        template: String,
        driver: String,
        capacity: i32,
        preparing: i32,
        ready: i32,
        claimed: i32,
        retiring: i32,
    },
    Offer {
        session_epoch: i32,
        leader_epoch: i32,
        generation: i32,
        command_id: String,
        slot: i32,
        lease_id: String,
        arch: Arch,
        template: String,
        vcpu: i32,
        memory_mib: i32,
        disk_gib: i32,
        offer_expires_at: String,
        hard_deadline: String,
        quote_id: String,
        max_microcredits: i64,
    },
}

#[derive(Clone, Debug, Deserialize, PartialEq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Arch {
    X64,
    Arm64,
}

fn valid_id(id: &str) -> bool {
    (1..=96).contains(&id.len())
        && id.as_bytes()[0].is_ascii_alphanumeric()
        && id
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(&c))
}

fn timestamp(s: &str) -> Option<OffsetDateTime> {
    if s.len() != 20 || !s.ends_with('Z') || s.as_bytes()[10] != b'T' || s.as_bytes()[17] == b'6' {
        return None;
    }
    OffsetDateTime::parse(s, &Rfc3339).ok()
}

impl Frame {
    pub fn decode(data: &[u8]) -> Result<Self, &'static str> {
        if data.len() > MAX_BYTES {
            return Err("oversize message");
        }
        let frame: Self = serde_json::from_slice(data).map_err(|_| "invalid message")?;
        if frame.v != 1 || !valid_id(&frame.device_id) || !frame.body.valid() {
            return Err("invalid fields");
        }
        Ok(frame)
    }
}

impl Body {
    fn valid(&self) -> bool {
        match self {
            Self::Hello {} => true,
            Self::Welcome { session_epoch } => *session_epoch > 0,
            Self::Ack { session_epoch, seq } => *session_epoch > 0 && *seq > 0,
            Self::Heartbeat {
                session_epoch,
                seq,
                template,
                driver,
                capacity,
                preparing,
                ready,
                claimed,
                retiring,
                ..
            } => {
                let counts = [*preparing, *ready, *claimed, *retiring];
                *session_epoch > 0
                    && *seq > 0
                    && valid_id(template)
                    && valid_id(driver)
                    && counts.iter().all(|n| *n >= 0)
                    && counts.into_iter().map(i64::from).sum::<i64>() <= i64::from(*capacity)
            }
            Self::Offer {
                session_epoch,
                leader_epoch,
                generation,
                command_id,
                slot,
                lease_id,
                template,
                vcpu,
                memory_mib,
                disk_gib,
                offer_expires_at,
                hard_deadline,
                quote_id,
                max_microcredits,
                ..
            } => {
                [
                    session_epoch,
                    leader_epoch,
                    generation,
                    vcpu,
                    memory_mib,
                    disk_gib,
                ]
                .into_iter()
                .all(|&n| n > 0)
                    && *slot >= 0
                    && (1..=9007199254740991).contains(max_microcredits)
                    && [command_id, lease_id, template, quote_id]
                        .into_iter()
                        .all(|s| valid_id(s))
                    && matches!((timestamp(offer_expires_at),timestamp(hard_deadline)),(Some(exp),Some(end)) if exp<end)
            }
        }
    }
    pub fn check_epoch(
        &self,
        session: i32,
        leader: i32,
        generation: i32,
        now: OffsetDateTime,
    ) -> Result<(), &'static str> {
        match self {
            Self::Heartbeat { session_epoch, .. } if *session_epoch != session => Err("stale"),
            Self::Offer {
                session_epoch,
                leader_epoch,
                generation: g,
                offer_expires_at,
                ..
            } => {
                if (*session_epoch, *leader_epoch, *g) != (session, leader, generation) {
                    return Err("stale");
                }
                if !timestamp(offer_expires_at).is_some_and(|t| now < t) {
                    return Err("expired");
                }
                Ok(())
            }
            _ => Ok(()),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashSet;
    #[test]
    fn shared_contract() {
        let corpus: serde_json::Value =
            serde_json::from_str(include_str!("../../../../protocol/v1/fixtures/cases.json"))
                .unwrap();
        let now = timestamp(corpus["now"].as_str().unwrap()).unwrap();
        let epoch = |k: &str| corpus[k].as_i64().unwrap() as i32;
        let mut seen = HashSet::new();
        for case in corpus["cases"].as_array().unwrap() {
            let msg = &case["message"];
            let result = match Frame::decode(&serde_json::to_vec(msg).unwrap()) {
                Err(_) => "invalid",
                Ok(frame) => {
                    assert_eq!(&serde_json::to_value(&frame).unwrap(), msg);
                    match frame.body.check_epoch(
                        epoch("session_epoch"),
                        epoch("leader_epoch"),
                        epoch("generation"),
                        now,
                    ) {
                        Err(reason) => reason,
                        Ok(()) => {
                            let key = match frame.body {
                                Body::Heartbeat { seq, .. } => format!("heartbeat/{seq}"),
                                Body::Offer { command_id, .. } => format!("offer/{command_id}"),
                                _ => case["name"].to_string(),
                            };
                            if seen.insert(key) {
                                "accept"
                            } else {
                                "duplicate"
                            }
                        }
                    }
                }
            };
            assert_eq!(result, case["result"], "{}", case["name"]);
        }
    }

    #[test]
    fn rejects_oversize_frames() {
        assert_eq!(
            Frame::decode(&vec![b' '; MAX_BYTES + 1]),
            Err("oversize message")
        );
    }
}
