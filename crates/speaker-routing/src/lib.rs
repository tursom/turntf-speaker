//! LAN probe, hysteresis and lock-free RTP forwarding.

use anyhow::{bail, Context, Result};
use arc_swap::ArcSwapOption;
use chrono::Utc;
use serde::Serialize;
use serde_json::{json, Value};
use speaker_config::ProbeConfig;
use speaker_protocol::{now_ms, ping, valid_pong};
use std::{
    collections::BTreeMap,
    io::ErrorKind,
    net::{IpAddr, SocketAddr, UdpSocket},
    sync::{
        atomic::{AtomicBool, AtomicU64, AtomicU8, Ordering::Relaxed},
        Arc,
    },
    time::{Duration, Instant},
};
use tokio::{sync::mpsc, task::JoinSet};
use turntf_p2p::{Session, MAX_DATAGRAM};

fn wildcard(ip: IpAddr) -> &'static str {
    if ip.is_ipv4() {
        "0.0.0.0:0"
    } else {
        "[::]:0"
    }
}

pub async fn probe(addr: SocketAddr, seq: u64, timeout: Duration) -> Result<Duration> {
    let sock = tokio::net::UdpSocket::bind(wildcard(addr.ip())).await?;
    sock.connect(addr).await?;
    let start = Instant::now();
    let ms = now_ms();
    tokio::time::timeout(timeout, async {
        sock.send(&ping(seq, ms)).await?;
        let mut buf = [0; 256];
        loop {
            let n = sock.recv(&mut buf).await?;
            if valid_pong(&buf[..n], seq, ms) {
                return Ok(start.elapsed());
            }
        }
    })
    .await
    .context("probe timeout")?
}

pub fn network_fingerprint() -> std::io::Result<Vec<(String, IpAddr)>> {
    let mut entries: Vec<_> = if_addrs::get_if_addrs()?
        .into_iter()
        .filter(|iface| !iface.is_loopback())
        .map(|iface| (iface.name.clone(), iface.ip()))
        .collect();
    entries.sort_unstable();
    Ok(entries)
}

#[derive(Default, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum OverrideMode {
    #[default]
    Auto,
    ForceRelay,
    ForceDirect,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
#[serde(rename_all = "UPPERCASE")]
pub enum RouteMode {
    Relay,
    P2p,
    Direct,
}

#[derive(Default)]
struct Candidate {
    dynamic: bool,
    fallback: bool,
    up: u32,
    down: u32,
    rtt: Option<Duration>,
    error: String,
    probed: Option<chrono::DateTime<Utc>>,
}

struct Direct {
    socket: UdpSocket,
    addr: SocketAddr,
    forced: bool,
    errors: AtomicU8,
    failed: AtomicBool,
}

impl Direct {
    fn write(&self, payload: &[u8]) -> std::io::Result<usize> {
        let result = self.socket.send(payload);
        if let Err(e) = &result {
            if !self.forced
                && (matches!(
                    e.kind(),
                    ErrorKind::NetworkUnreachable
                        | ErrorKind::HostUnreachable
                        | ErrorKind::NetworkDown
                        | ErrorKind::AddrNotAvailable
                        | ErrorKind::ConnectionRefused
                ) || self.errors.fetch_add(1, Relaxed) >= 1)
            {
                self.failed.store(true, Relaxed);
            }
        } else {
            self.errors.store(0, Relaxed);
        }
        result
    }
}

struct P2p {
    session: Arc<Session>,
    failed: AtomicBool,
    oversized: AtomicU8,
}

const OVERSIZE_LIMIT: u8 = 3;

impl P2p {
    fn send(&self, data: &[u8]) -> bool {
        if self.failed.load(Relaxed) {
            return false;
        }
        if data.len() > MAX_DATAGRAM {
            if self.oversized.fetch_add(1, Relaxed) >= OVERSIZE_LIMIT - 1 {
                self.failed.store(true, Relaxed);
            }
            return false;
        }
        self.oversized.store(0, Relaxed);
        if self.session.send(data).is_err() {
            self.failed.store(true, Relaxed);
            return false;
        }
        true
    }
}

/// Owned independently of the controller so the encoder never waits for a probe or reconnect.
pub struct Forwarder {
    direct: ArcSwapOption<Direct>,
    p2p: ArcSwapOption<P2p>,
    relay: mpsc::Sender<Vec<u8>>,
    direct_packets: AtomicU64,
    p2p_packets: AtomicU64,
    relay_packets: AtomicU64,
    dropped: AtomicU64,
}

impl Forwarder {
    pub fn forward(&self, data: &[u8]) {
        if data.is_empty() {
            return;
        }
        if let Some(d) = self
            .direct
            .load()
            .as_ref()
            .filter(|d| !d.failed.load(Relaxed))
        {
            if d.write(data).is_ok() {
                self.direct_packets.fetch_add(1, Relaxed);
                return;
            }
            if !d.failed.load(Relaxed) {
                self.dropped.fetch_add(1, Relaxed);
                return;
            }
        }
        if self.p2p.load().as_ref().is_some_and(|path| path.send(data)) {
            self.p2p_packets.fetch_add(1, Relaxed);
            return;
        }
        if self.relay.try_send(data.to_vec()).is_ok() {
            self.relay_packets.fetch_add(1, Relaxed);
        } else {
            self.dropped.fetch_add(1, Relaxed);
        }
    }
}

pub struct Router {
    cfg: ProbeConfig,
    candidates: BTreeMap<IpAddr, Candidate>,
    target: String,
    policy: OverrideMode,
    p2p_too_large: bool,
    forwarder: Arc<Forwarder>,
    transitions: u64,
    last_transition: Option<Value>,
    seq: u64,
}

type Outcome = (IpAddr, Result<Duration>);

impl Router {
    pub fn new(cfg: ProbeConfig, target: String, relay: mpsc::Sender<Vec<u8>>) -> Self {
        let candidates = cfg
            .fallback_lan_ips
            .iter()
            .filter_map(|ip| ip.trim().parse().ok())
            .map(|ip| {
                (
                    ip,
                    Candidate {
                        fallback: true,
                        ..Default::default()
                    },
                )
            })
            .collect();
        Self {
            cfg,
            candidates,
            target,
            policy: OverrideMode::Auto,
            p2p_too_large: false,
            transitions: 0,
            last_transition: None,
            seq: 0,
            forwarder: Arc::new(Forwarder {
                direct: ArcSwapOption::empty(),
                p2p: ArcSwapOption::empty(),
                relay,
                direct_packets: 0.into(),
                p2p_packets: 0.into(),
                relay_packets: 0.into(),
                dropped: 0.into(),
            }),
        }
    }

    pub fn forwarder(&self) -> Arc<Forwarder> {
        self.forwarder.clone()
    }

    fn addr(&self) -> Option<SocketAddr> {
        self.forwarder.direct.load().as_ref().map(|d| d.addr)
    }

    pub fn mode(&self) -> RouteMode {
        if self
            .forwarder
            .direct
            .load()
            .as_ref()
            .is_some_and(|d| !d.failed.load(Relaxed))
        {
            RouteMode::Direct
        } else if self
            .forwarder
            .p2p
            .load()
            .as_ref()
            .is_some_and(|p| !p.failed.load(Relaxed))
        {
            RouteMode::P2p
        } else {
            RouteMode::Relay
        }
    }

    pub fn allows_p2p(&self) -> bool {
        self.policy == OverrideMode::Auto && self.addr().is_none() && !self.p2p_too_large
    }

    pub fn p2p_too_large(&self) -> bool {
        self.p2p_too_large
    }

    pub fn activate_p2p(&mut self, session: Arc<Session>) -> bool {
        if !self.allows_p2p() || self.forwarder.p2p.load().is_some() {
            return false;
        }
        self.forwarder.p2p.store(Some(Arc::new(P2p {
            session,
            failed: false.into(),
            oversized: 0.into(),
        })));
        self.transition(RouteMode::Relay, "ICE/QUIC authenticated");
        true
    }

    pub fn clear_p2p(&mut self, reason: &str) {
        if self.forwarder.p2p.swap(None).is_some() {
            self.transition(RouteMode::P2p, reason);
        }
    }

    fn endpoint(&self) -> (String, Option<Duration>) {
        if let Some(addr) = self.addr().filter(|_| self.mode() == RouteMode::Direct) {
            return (
                addr.to_string(),
                self.candidates.get(&addr.ip()).and_then(|c| c.rtt),
            );
        }
        if let Some(path) = self
            .forwarder
            .p2p
            .load()
            .as_ref()
            .filter(|p| !p.failed.load(Relaxed))
        {
            return (
                path.session.remote_addr().to_string(),
                Some(path.session.rtt()),
            );
        }
        (self.target.clone(), None)
    }

    fn transition(&mut self, from: RouteMode, reason: &str) {
        let (target, rtt) = self.endpoint();
        self.transitions += 1;
        self.last_transition = Some(json!({"timestamp":Utc::now(),"reason":reason,
            "from":from, "to": self.mode(), "target":target, "rtt_ms":rtt.map(|r|r.as_millis())}));
    }

    pub fn source_ip(&self) -> String {
        self.forwarder
            .direct
            .load()
            .as_ref()
            .filter(|d| !d.failed.load(Relaxed))
            .and_then(|d| d.socket.local_addr().ok())
            .and_then(|addr| private_ipv4(addr.ip()))
            .unwrap_or_default()
    }

    fn switch(&mut self, ip: Option<IpAddr>, policy: OverrideMode, reason: &str) -> Result<()> {
        let prev = self.addr();
        let next = ip.map(|ip| SocketAddr::new(ip, self.cfg.default_audio_port));
        let direct = if let Some(addr) = next {
            let socket = UdpSocket::bind(wildcard(addr.ip()))?;
            socket.connect(addr)?;
            socket.set_nonblocking(true)?;
            Some(Arc::new(Direct {
                socket,
                addr,
                forced: policy == OverrideMode::ForceDirect,
                errors: 0.into(),
                failed: false.into(),
            }))
        } else {
            None
        };
        self.policy = policy;
        self.forwarder.direct.store(direct);
        let was_p2p = (next.is_some() || policy != OverrideMode::Auto)
            && self.forwarder.p2p.swap(None).is_some();
        if prev != next || was_p2p {
            if let Some(c) = prev.and_then(|addr| self.candidates.get_mut(&addr.ip())) {
                c.up = 0;
            }
            let from = if was_p2p {
                RouteMode::P2p
            } else if prev.is_some() {
                RouteMode::Direct
            } else {
                RouteMode::Relay
            };
            self.transition(from, reason);
        }
        Ok(())
    }

    fn relay(&mut self, reason: &str) {
        self.switch(None, self.policy, reason)
            .expect("switch to relay requires no socket");
    }

    pub fn check_writes(&mut self) {
        let failure = self
            .forwarder
            .p2p
            .load()
            .as_ref()
            .filter(|p| p.failed.load(Relaxed))
            .map(|p| p.oversized.load(Relaxed) >= OVERSIZE_LIMIT);
        if let Some(too_large) = failure {
            self.p2p_too_large = too_large;
            self.clear_p2p(if too_large {
                "RTP exceeds QUIC datagram limit"
            } else {
                "QUIC send failed"
            });
        }
        if self.addr().is_some() && self.mode() == RouteMode::Relay {
            self.relay("UDP write error");
        }
    }

    pub fn refresh(&mut self) {
        if let Some(addr) = self.addr() {
            if self
                .switch(Some(addr.ip()), self.policy, "refresh direct")
                .is_err()
                && self.policy == OverrideMode::Auto
            {
                self.relay("redial failed");
            }
        }
    }

    pub fn update(&mut self, ips: &[IpAddr], audio: u16, probe: u16) {
        let active = self.addr();
        let mut lost = false;
        self.candidates.retain(|ip, c| {
            if c.dynamic && !ips.contains(ip) {
                lost |= active.is_some_and(|a| a.ip() == *ip);
                *c = Candidate {
                    fallback: c.fallback,
                    ..Default::default()
                };
            }
            c.dynamic || c.fallback
        });
        for ip in ips {
            self.candidates.entry(*ip).or_default().dynamic = true;
        }
        self.cfg.default_audio_port = audio;
        self.cfg.default_probe_port = probe;
        if lost && self.policy == OverrideMode::Auto {
            self.relay("advertised address removed");
        } else if active.is_some_and(|addr| addr.port() != audio) {
            self.refresh();
        }
    }

    pub fn set_override(&mut self, mode: &str) -> Result<()> {
        let (ip, policy) = match mode {
            "force_relay" => (None, OverrideMode::ForceRelay),
            "auto" => (self.addr().map(|a| a.ip()), OverrideMode::Auto),
            "force_direct" => {
                let ip = self
                    .candidates
                    .iter()
                    .min_by_key(|(_, c)| (c.down > 0, c.rtt.unwrap_or(Duration::MAX)))
                    .context("no LAN candidates")?
                    .0;
                (Some(*ip), OverrideMode::ForceDirect)
            }
            _ => bail!("unknown route override: {mode}"),
        };
        self.switch(ip, policy, "manual override")
    }

    fn targets(&self, active_only: bool) -> Vec<IpAddr> {
        if active_only {
            self.addr().map(|a| vec![a.ip()]).unwrap_or_default()
        } else {
            self.candidates.keys().copied().collect()
        }
    }

    pub fn round(
        &mut self,
        active_only: bool,
    ) -> impl std::future::Future<Output = Vec<Outcome>> + Send + 'static {
        self.seq = self.seq.wrapping_add(1);
        let (seq, port, timeout) = (self.seq, self.cfg.default_probe_port, self.cfg.timeout);
        let ips = self.targets(active_only);
        async move {
            let mut jobs = JoinSet::new();
            for ip in ips {
                jobs.spawn(
                    async move { (ip, probe(SocketAddr::new(ip, port), seq, timeout).await) },
                );
            }
            jobs.join_all().await
        }
    }

    pub fn evaluate(&mut self, outcomes: Vec<Outcome>) {
        self.check_writes();
        let mut best = None;
        for (ip, res) in outcomes {
            let Some(c) = self.candidates.get_mut(&ip) else {
                continue;
            };
            c.probed = Some(Utc::now());
            match res {
                Ok(rtt) => {
                    c.down = 0;
                    c.rtt = Some(rtt);
                    c.error.clear();
                    c.up = if rtt < self.cfg.direct_threshold_rtt {
                        c.up.saturating_add(1)
                    } else {
                        0
                    };
                    if c.up >= self.cfg.up_success_count && best.is_none_or(|prev| (rtt, ip) < prev)
                    {
                        best = Some((rtt, ip));
                    }
                }
                Err(e) => {
                    c.up = 0;
                    c.down = c.down.saturating_add(1);
                    c.error = e.to_string();
                }
            }
        }
        if self.policy != OverrideMode::Auto {
            return;
        }
        if self
            .addr()
            .and_then(|a| self.candidates.get(&a.ip()))
            .is_some_and(|c| c.down < self.cfg.down_fail_count)
        {
            return;
        }
        if let Some((_, ip)) = best {
            if self
                .switch(Some(ip), self.policy, "qualified LAN probe")
                .is_ok()
            {
                return;
            }
        }
        if self.addr().is_some() {
            self.relay("direct probe failed");
        }
    }

    pub fn next_delay(&self) -> Duration {
        let unstable = match self.addr() {
            Some(a) => self.candidates.get(&a.ip()).is_some_and(|c| c.down > 0),
            None => self
                .candidates
                .values()
                .any(|c| c.up > 0 && c.up < self.cfg.up_success_count),
        };
        if unstable {
            self.cfg.interval.min(Duration::from_millis(300))
        } else {
            self.cfg.interval
        }
    }

    pub fn snapshot(&self) -> Value {
        let (target, rtt) = self.endpoint();
        let addr = self.addr().filter(|_| self.mode() == RouteMode::Direct);
        let ip = addr.map(|a| a.ip());
        let f = &self.forwarder;
        let candidates: Vec<_> = self.candidates.iter().map(|(ip,c)|json!({
            "ip":ip,"source":match(c.dynamic,c.fallback){(true,true)=>"dynamic+fallback",(true,false)=>"dynamic",_=>"fallback"},
            "last_rtt_ms":c.rtt.map(|d|d.as_millis()),"consecutive_success":c.up,"consecutive_fail":c.down,
            "last_error":c.error,"last_probed_at":c.probed
        })).collect();
        json!({"mode":self.mode(),"override":self.policy,"active_ip":ip.map(|ip|ip.to_string()).unwrap_or_default(),
            "target":target,
            "audio_udp_port":self.cfg.default_audio_port,"probe_udp_port":self.cfg.default_probe_port,
            "last_rtt_ms":rtt.map(|d|d.as_millis()),"p2p_packets":f.p2p_packets.load(Relaxed),
            "direct_packets":f.direct_packets.load(Relaxed),"relay_packets":f.relay_packets.load(Relaxed),"dropped_packets":f.dropped.load(Relaxed),
            "transitions":self.transitions,"last_transition":self.last_transition,"candidates":candidates,
            "fallback_lan_ips":self.cfg.fallback_lan_ips,"dynamic_lan_ip_count":self.candidates.values().filter(|c|c.dynamic).count()})
    }
}

fn private_ipv4(ip: IpAddr) -> Option<String> {
    match ip.to_canonical() {
        IpAddr::V4(ip) if ip.is_private() => Some(ip.to_string()),
        _ => None,
    }
}

#[cfg(test)]
mod tests;
