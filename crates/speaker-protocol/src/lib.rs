//! Wire formats shared by the speaker's audio, media and routing modules.
use anyhow::{ensure, Context, Result};
use serde::{Deserialize, Serialize};
use std::collections::HashSet;
use std::net::IpAddr;
use std::time::{SystemTime, UNIX_EPOCH};

pub fn now_ms() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_millis() as i64
}

pub fn discover(source_ip: &str) -> Vec<u8> {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    serde_json::to_vec(&serde_json::json!({
        "type": "audio_lan_discover",
        "request_id": format!("req-{}", now.as_nanos()),
        "source_ip": source_ip,
        "timestamp_ms": now.as_millis() as i64,
    }))
    .expect("LAN discovery fields are JSON scalars")
}

#[derive(Clone, Debug, Serialize)]
pub struct LanInfo {
    #[serde(rename = "type")]
    pub kind: String,
    pub request_id: String,
    pub lan_ips: Vec<IpAddr>,
    pub audio_udp_port: u16,
    pub probe_udp_port: u16,
    pub timestamp_ms: i64,
}

impl LanInfo {
    pub fn parse(bytes: &[u8]) -> Result<Self> {
        Self::parse_with_ports(bytes, 5000, 5002)
    }

    pub fn parse_with_ports(bytes: &[u8], audio: u16, probe: u16) -> Result<Self> {
        #[derive(Deserialize)]
        struct Wire {
            #[serde(rename = "type")]
            kind: String,
            request_id: Option<String>,
            lan_ips: Option<Vec<String>>,
            audio_udp_port: Option<u16>,
            probe_udp_port: Option<u16>,
            timestamp_ms: Option<i64>,
        }
        let info: Wire = serde_json::from_slice(bytes).context("decode audio_lan_info")?;
        ensure!(
            info.kind == "audio_lan_info",
            "unexpected message type {:?}",
            info.kind
        );
        let audio_udp_port = info.audio_udp_port.filter(|&p| p != 0).unwrap_or(audio);
        let probe_udp_port = info.probe_udp_port.filter(|&p| p != 0).unwrap_or(probe);
        ensure!(
            audio_udp_port != 0 && probe_udp_port != 0,
            "invalid LAN port"
        );
        let mut seen = HashSet::new();
        let lan_ips = info
            .lan_ips
            .unwrap_or_default()
            .into_iter()
            .filter_map(|s| s.trim().parse::<IpAddr>().ok())
            .map(|ip| ip.to_canonical())
            .filter(|ip| !ip.is_unspecified() && !ip.is_multicast() && seen.insert(*ip))
            .collect();
        Ok(Self {
            kind: info.kind,
            request_id: info.request_id.unwrap_or_default(),
            lan_ips,
            audio_udp_port,
            probe_udp_port,
            timestamp_ms: info.timestamp_ms.unwrap_or_default(),
        })
    }
}

pub fn ping(seq: u64, ms: i64) -> Vec<u8> {
    format!("TA-PING {seq} {ms}").into_bytes()
}

pub fn valid_pong(data: &[u8], seq: u64, ms: i64) -> bool {
    let Ok(text) = std::str::from_utf8(data) else {
        return false;
    };
    let mut fields = text.split_whitespace();
    fields.next() == Some("TA-PONG")
        && fields
            .next()
            .is_some_and(|s| !s.starts_with('+') && s.parse::<u64>() == Ok(seq))
        && fields.next().is_some_and(|s| s.parse::<i64>() == Ok(ms))
        && fields.next().is_none()
}

#[derive(Default, Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default)]
pub struct MediaState {
    #[serde(rename = "type")]
    pub kind: String,
    pub active: bool,
    pub playback_state: String,
    pub title: String,
    pub artist: String,
    pub album: String,
    pub app: String,
    pub duration_ms: i64,
    pub position_ms: i64,
    pub playback_rate: f64,
    pub timestamp_ms: i64,
    pub artwork_hash: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub artwork_mime_type: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub artwork_data: String,
}

impl MediaState {
    pub fn stopped() -> Self {
        Self {
            kind: "audio_media_state".into(),
            playback_state: "stopped".into(),
            timestamp_ms: now_ms(),
            ..Self::default()
        }
    }

    fn projected_position(&self, now: i64) -> i64 {
        if self.playback_state != "playing" || self.timestamp_ms <= 0 || now <= self.timestamp_ms {
            return self.position_ms;
        }
        let rate = if self.playback_rate > 0.0 {
            self.playback_rate
        } else {
            1.0
        };
        self.position_ms
            .saturating_add(((now - self.timestamp_ms) as f64 * rate).round() as i64)
    }

    pub fn should_publish(&self, prev: Option<&Self>) -> bool {
        let Some(prev) = prev else { return true };
        if self.active != prev.active
            || self.playback_state != prev.playback_state
            || self.title != prev.title
            || self.artist != prev.artist
            || self.album != prev.album
            || self.app != prev.app
            || self.duration_ms != prev.duration_ms
            || self.artwork_hash != prev.artwork_hash
            || (self.playback_rate - prev.playback_rate).abs() > 1e-6
        {
            return true;
        }
        if !self.active || self.playback_state == "stopped" {
            return false;
        }
        let expected = prev.projected_position(self.timestamp_ms);
        self.position_ms.saturating_add(500) < prev.position_ms
            || (self.position_ms == 0 && expected >= 800)
            || self.position_ms.abs_diff(expected) > 2000
    }

    pub fn extrapolate(&mut self, now_ms: i64) {
        self.position_ms = self.position_ms.max(0);
        if self.active
            && self.playback_state == "playing"
            && self.timestamp_ms > 0
            && now_ms > self.timestamp_ms
        {
            self.position_ms = self.projected_position(now_ms);
            self.timestamp_ms = now_ms;
        }
        if self.duration_ms > 0 {
            self.position_ms = self.position_ms.min(self.duration_ms);
        }
    }
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct MediaCommand {
    pub command: String,
    pub position_ms: i64,
}

impl MediaCommand {
    /// The caller must check the sender against peer.server_user before dispatch.
    pub fn parse(bytes: &[u8]) -> Result<Self> {
        #[derive(Deserialize)]
        struct Wire {
            #[serde(rename = "type")]
            kind: String,
            #[serde(rename = "request_id")]
            _request_id: Option<String>,
            command: String,
            position_ms: Option<i64>,
            #[serde(rename = "timestamp_ms")]
            _timestamp_ms: Option<i64>,
        }
        let wire: Wire = serde_json::from_slice(bytes).context("decode audio_media_command")?;
        ensure!(
            wire.kind == "audio_media_command",
            "unexpected message type {:?}",
            wire.kind
        );
        let command = wire.command.trim().to_ascii_lowercase();
        let position_ms = wire.position_ms.unwrap_or_default();
        match command.as_str() {
            "play" | "pause" | "play_pause" | "next" | "previous" | "stop" | "sync" => (),
            "seek" => ensure!(position_ms >= 0, "invalid seek position_ms {position_ms}"),
            "" => anyhow::bail!("missing command"),
            _ => anyhow::bail!("unsupported media command {command:?}"),
        }
        Ok(Self {
            command,
            position_ms,
        })
    }
}

#[derive(Debug)]
pub struct RtpPacketizer {
    sequence: u16,
    timestamp: u32,
    ssrc: u32,
}

impl Default for RtpPacketizer {
    fn default() -> Self {
        Self {
            sequence: rand::random(),
            timestamp: rand::random(),
            ssrc: rand::random(),
        }
    }
}

impl RtpPacketizer {
    pub fn packet(&mut self, opus: &[u8], samples_per_channel: usize) -> Vec<u8> {
        let mut packet = Vec::with_capacity(12 + opus.len());
        packet.extend_from_slice(&[0x80, 96]);
        packet.extend_from_slice(&self.sequence.to_be_bytes());
        packet.extend_from_slice(&self.timestamp.to_be_bytes());
        packet.extend_from_slice(&self.ssrc.to_be_bytes());
        packet.extend_from_slice(opus);
        self.sequence = self.sequence.wrapping_add(1);
        self.timestamp = self.timestamp.wrapping_add(samples_per_channel as u32);
        packet
    }
}

#[cfg(test)]
mod tests;
