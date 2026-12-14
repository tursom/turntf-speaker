use std::{collections::VecDeque, time::Duration};

use anyhow::{bail, ensure, Context, Result};
use serde_json::{json, Value};
use tokio::time::{timeout, Instant};
use turntf::realtime::{Bus, DeliveryMode, Receipt, SessionRef, UserRef};

use crate::proto::{
    self, tunnel_envelope::Body, Close, Data, Network, OpenRequest, TunnelEnvelope,
};
use crate::{decode_packet_frame, encode_packet_frame, PROTOCOL_VERSION};

const PENDING_LIMIT: usize = 64;
const RETRY: Duration = Duration::from_millis(300);
const COOLDOWN: Duration = Duration::from_millis(500);

struct Opening {
    started: Instant,
    last_attempt: Instant,
    pending: VecDeque<Vec<u8>>,
}

struct Association {
    id: [u8; 16],
    last_activity: Instant,
    opening: Option<Opening>,
}

/// One lazily opened UDP association. Feed it SDK login/disconnect events via
/// `login`, incoming packets via `receive`, and call `tick` every 100 ms.
pub struct UdpRelay {
    bus: Bus,
    peer: UserRef,
    rule: String,
    handshake: Duration,
    idle: Duration,
    session: Option<SessionRef>,
    active: Option<Association>,
    cooldown_until: Option<Instant>,
    in_flight: Vec<Receipt>,
    packets: u64,
    bytes: u64,
    dropped: u64,
    opens: u64,
}

impl UdpRelay {
    pub fn new(bus: Bus, peer: UserRef, rule: String, handshake: Duration, idle: Duration) -> Self {
        Self {
            bus,
            peer,
            rule,
            handshake: if handshake.is_zero() {
                Duration::from_secs(10)
            } else {
                handshake
            },
            idle: if idle.is_zero() {
                Duration::from_secs(120)
            } else {
                idle
            },
            session: None,
            active: None,
            cooldown_until: None,
            in_flight: Vec::new(),
            packets: 0,
            bytes: 0,
            dropped: 0,
            opens: 0,
        }
    }

    /// Never replay queued audio or an old association ID across login boundaries.
    pub fn login(&mut self, session: Option<SessionRef>) {
        self.reset(false);
        self.session = session.filter(|s| s.serving_node_id > 0 && !s.session_id.is_empty());
    }

    fn source_session(&self) -> Option<proto::SessionRef> {
        self.session.as_ref().map(|s| proto::SessionRef {
            serving_node_id: s.serving_node_id,
            session_id: s.session_id.clone(),
        })
    }

    fn reset(&mut self, cooldown: bool) {
        self.in_flight.clear();
        if let Some(opening) = self.active.take().and_then(|a| a.opening) {
            self.dropped += opening.pending.len() as u64;
        }
        self.cooldown_until = cooldown.then(|| Instant::now() + COOLDOWN);
    }

    fn begin(&mut self) -> Result<()> {
        ensure!(self.session.is_some(), "turntf session is not logged in");
        let now = Instant::now();
        ensure!(
            !self.cooldown_until.is_some_and(|until| now < until),
            "relay open cooling down after failure"
        );
        let mut id = [0; 16];
        getrandom::fill(&mut id).context("generate association ID")?;
        self.active = Some(Association {
            id,
            last_activity: now,
            opening: Some(Opening {
                started: now,
                last_attempt: now,
                pending: VecDeque::new(),
            }),
        });
        self.opens += 1;
        Ok(())
    }

    fn frame(&self, body: Body) -> Result<Vec<u8>> {
        encode_packet_frame(TunnelEnvelope {
            protocol_version: PROTOCOL_VERSION.into(),
            association_id: self
                .active
                .as_ref()
                .context("no relay association")?
                .id
                .to_vec(),
            source_session: self.source_session(),
            body: Some(body),
        })
    }

    async fn transmit(&self, body: Body) -> Result<()> {
        let session = self.session.as_ref().context("not logged in")?;
        self.bus
            .send_on(
                session,
                self.peer,
                self.frame(body)?,
                DeliveryMode::RouteRetry,
            )
            .await
    }

    async fn request_open(&self) -> Result<()> {
        self.transmit(Body::OpenRequest(OpenRequest {
            rule: self.rule.clone(),
            network: Network::Udp.into(),
            source_session: self.source_session(),
        }))
        .await
    }

    // The SDK waits for a routing acknowledgement. Bound that wait by the
    // original handshake deadline, even when this is the last retry.
    async fn attempt_open(&mut self, started: Instant) -> Result<()> {
        let remaining = self.handshake.saturating_sub(started.elapsed());
        let result = timeout(remaining, self.request_open())
            .await
            .context("relay open timeout")
            .and_then(|r| r);
        if result.is_err() {
            self.reset(true);
        }
        result
    }

    fn check_handshake(&mut self) -> Result<()> {
        if self
            .active
            .as_ref()
            .and_then(|a| a.opening.as_ref())
            .is_some_and(|o| o.started.elapsed() >= self.handshake)
        {
            self.reset(true);
            bail!("relay rule {:?} open timeout", self.rule);
        }
        Ok(())
    }

    pub async fn send(&mut self, payload: Vec<u8>) -> Result<()> {
        let first = self.active.is_none();
        if first {
            if let Err(err) = self.begin() {
                self.dropped += 1;
                return Err(err);
            }
        }
        let active = self.active.as_mut().expect("association started");
        active.last_activity = Instant::now();
        if let Some(opening) = &mut active.opening {
            if opening.pending.len() == PENDING_LIMIT {
                opening.pending.pop_front();
                self.dropped += 1;
            }
            opening.pending.push_back(payload);
            if first {
                let started = opening.started;
                self.attempt_open(started).await?;
            }
            return Ok(());
        }
        self.send_data(payload)
    }

    fn check_receipts(&mut self) -> Result<()> {
        let mut error = None;
        self.in_flight
            .retain_mut(|receipt| match receipt.try_result() {
                None => true,
                Some(Ok(())) => false,
                Some(Err(e)) => {
                    error = Some(e);
                    self.dropped += 1;
                    false
                }
            });
        if let Some(error) = error {
            self.reset(true);
            return Err(error);
        }
        Ok(())
    }

    fn send_data(&mut self, payload: Vec<u8>) -> Result<()> {
        self.check_receipts()?;
        if self.in_flight.len() >= PENDING_LIMIT {
            self.dropped += 1;
            bail!("relay in-flight limit reached");
        }
        let len = payload.len();
        let frame = self.frame(Body::Data(Data { payload }))?;
        let session = self.session.as_ref().context("not logged in")?;
        match self.bus.try_best_effort(session, self.peer, frame) {
            Ok(receipt) => self.in_flight.push(receipt),
            Err(e) => {
                self.dropped += 1;
                return Err(e);
            }
        }
        self.packets += 1;
        self.bytes += len as u64;
        Ok(())
    }

    /// Returns a single reverse-path UDP datagram. Unrelated packets, including
    /// stale frames from a previous session, are ignored on the shared bus.
    pub async fn receive(&mut self, sender: UserRef, body: &[u8]) -> Result<Option<Vec<u8>>> {
        if sender != self.peer {
            return Ok(None);
        }
        self.check_handshake()?;
        let Some(active) = self.active.as_mut() else {
            return Ok(None);
        };
        let Ok(env) = decode_packet_frame(body) else {
            return Ok(None);
        };
        if env.association_id != active.id {
            return Ok(None);
        }
        match env.body {
            Some(Body::OpenResponse(resp)) => {
                if !resp.accepted {
                    let initial = active.opening.is_some();
                    self.reset(initial);
                    bail!(
                        "relay rule {:?} rejected ({}: {})",
                        self.rule,
                        resp.code,
                        resp.message
                    );
                }
                if let Some(mut opening) = active.opening.take() {
                    while let Some(payload) = opening.pending.pop_front() {
                        if let Err(err) = self.send_data(payload) {
                            self.dropped += opening.pending.len() as u64;
                            return Err(err);
                        }
                    }
                }
            }
            Some(Body::Data(data)) => {
                active.last_activity = Instant::now();
                return Ok(Some(data.payload));
            }
            Some(Body::Close(_)) => self.reset(false),
            _ => {}
        }
        Ok(None)
    }

    pub async fn tick(&mut self) -> Result<()> {
        self.check_receipts()?;
        self.check_handshake()?;
        let Some(active) = self.active.as_mut() else {
            return Ok(());
        };
        let now = Instant::now();
        if let Some(opening) = &mut active.opening {
            if now.duration_since(opening.last_attempt) >= RETRY {
                opening.last_attempt = now;
                let started = opening.started;
                self.attempt_open(started).await?;
            }
        } else if now.duration_since(active.last_activity) >= self.idle {
            self.close_active("idle_timeout").await?;
        }
        Ok(())
    }

    /// Reissue the same open after a peer network change without pausing data.
    pub async fn refresh(&mut self) -> Result<()> {
        if self.active.as_ref().is_some_and(|a| a.opening.is_none()) {
            self.request_open().await?;
        }
        Ok(())
    }

    async fn close_active(&mut self, code: &str) -> Result<()> {
        let result = self
            .transmit(Body::Close(Close { code: code.into() }))
            .await;
        self.reset(false);
        result
    }

    pub async fn close(&mut self) {
        if self.active.is_some() {
            let _ = self.close_active("shutdown").await;
        }
        self.session = None;
    }

    pub fn stats(&self) -> Value {
        let state = match &self.active {
            None => "idle",
            Some(a) if a.opening.is_some() => "opening",
            Some(_) => "open",
        };
        json!({
            "relay_state": state,
            "relay_packets_sent": self.packets,
            "relay_bytes_sent": self.bytes,
            "relay_packets_dropped": self.dropped,
            "relay_opens": self.opens,
        })
    }
}
