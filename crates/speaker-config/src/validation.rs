use super::Config;
use anyhow::{ensure, Context, Result};
use std::collections::HashSet;
use std::net::IpAddr;

fn default_if_zero<T: Default + PartialEq>(field: &mut T, default: T) {
    if *field == T::default() {
        *field = default;
    }
}

impl Config {
    pub fn apply_defaults(&mut self) {
        let defaults = Self::default();
        for backend in [&mut self.audio.backend, &mut self.media.backend] {
            *backend = backend.trim().to_ascii_lowercase();
            if backend.is_empty() {
                *backend = "auto".into();
            }
        }
        let a = &mut self.audio;
        let da = defaults.audio;
        if a.device.trim().is_empty() {
            a.device = da.device;
        }
        if a.bitrate.trim().is_empty() {
            a.bitrate = da.bitrate;
        }
        default_if_zero(&mut a.frame_duration_ms, da.frame_duration_ms);
        default_if_zero(&mut a.buffer_frames, da.buffer_frames);
        default_if_zero(&mut a.local_rtp_port, da.local_rtp_port);
        default_if_zero(&mut a.local_rtcp_port, da.local_rtcp_port);
        default_if_zero(&mut a.relay_udp_port, da.relay_udp_port);
        default_if_zero(&mut self.media.poll_interval, defaults.media.poll_interval);

        let p = &mut self.probe;
        let dp = defaults.probe;
        default_if_zero(&mut p.interval, dp.interval);
        default_if_zero(&mut p.timeout, dp.timeout);
        default_if_zero(&mut p.direct_threshold_rtt, dp.direct_threshold_rtt);
        default_if_zero(&mut p.up_success_count, dp.up_success_count);
        default_if_zero(&mut p.down_fail_count, dp.down_fail_count);
        default_if_zero(&mut p.default_audio_port, dp.default_audio_port);
        default_if_zero(&mut p.default_probe_port, dp.default_probe_port);

        for address in &mut self.p2p.stun {
            *address = address.trim().to_owned();
        }
        let t = &mut self.turntf;
        let mut seen = HashSet::new();
        t.base_url.retain_mut(|url| {
            *url = url.trim().trim_end_matches('/').to_owned();
            url.is_empty() || seen.insert(url.clone())
        });
        default_if_zero(&mut t.request_timeout, defaults.turntf.request_timeout);
        default_if_zero(&mut t.ping_interval, defaults.turntf.ping_interval);
        if self.peer.remote_rule.trim().is_empty() {
            self.peer.remote_rule = defaults.peer.remote_rule;
        }
        default_if_zero(
            &mut self.peer.handshake_timeout,
            defaults.peer.handshake_timeout,
        );
        default_if_zero(
            &mut self.peer.udp_idle_timeout,
            defaults.peer.udp_idle_timeout,
        );
        self.daemon.resolve();
    }

    pub fn validate(&self) -> Result<()> {
        ensure!(
            !self.turntf.base_url.is_empty(),
            "turntf.base_url is required"
        );
        for (index, raw) in self.turntf.base_url.iter().enumerate() {
            ensure!(
                !raw.trim().is_empty(),
                "turntf.base_url[{index}] must be non-empty"
            );
            let url = url::Url::parse(raw)
                .with_context(|| format!("invalid turntf.base_url[{index}]"))?;
            ensure!(
                matches!(url.scheme(), "http" | "https" | "ws" | "wss"),
                "invalid turntf.base_url[{index}]: unsupported scheme"
            );
            // URL's browser parser also accepts `https:host` and `https:///path`.
            ensure!(
                url.has_host()
                    && raw
                        .split_once("://")
                        .is_some_and(|(_, s)| !s.starts_with('/')),
                "invalid turntf.base_url[{index}]: host is required"
            );
        }
        ensure!(
            self.p2p.stun.len() <= 4,
            "p2p.stun supports up to four UDP STUN servers"
        );
        for (index, address) in self.p2p.stun.iter().enumerate() {
            let valid = address.strip_prefix("stun:").is_some_and(|host| {
                !host.contains(['/', '?', '#', '@', '\\'])
                    && !host.chars().any(char::is_whitespace)
                    && url::Url::parse(&format!("stun://{host}"))
                        .is_ok_and(|url| url.has_host() && url.port().is_some_and(|p| p > 0))
            });
            ensure!(valid, "p2p.stun[{index}] must be stun:host:port");
        }
        let c = &self.turntf.credentials;
        ensure!(
            if c.login_name.trim().is_empty() { c.node_id > 0 && c.user_id > 0 } else { c.node_id == 0 && c.user_id == 0 },
            "turntf.credentials requires either login_name or positive node_id and user_id, not both"
        );
        ensure!(
            !c.password.value.trim().is_empty(),
            "turntf.credentials.password.value is required"
        );
        ensure!(
            matches!(
                c.password.source.trim().to_ascii_lowercase().as_str(),
                "" | "plain" | "hashed"
            ),
            "invalid turntf.credentials.password.source"
        );
        ensure!(
            self.peer.server_user.node_id > 0 && self.peer.server_user.user_id > 0,
            "peer.server_user.node_id and user_id must be positive"
        );
        ensure!(
            !self.peer.remote_rule.trim().is_empty(),
            "peer.remote_rule is required"
        );

        let a = &self.audio;
        ensure!(
            matches!(
                a.backend.trim().to_ascii_lowercase().as_str(),
                "" | "auto" | "coreaudio" | "ffmpeg" | "pulse" | "pipewire" | "wasapi"
            ),
            "invalid audio.backend {:?}",
            a.backend
        );
        ensure!(
            matches!(a.frame_duration_ms, 0 | 5 | 10 | 20 | 40 | 60),
            "invalid audio.frame_duration_ms {}",
            a.frame_duration_ms
        );
        ensure!(
            a.buffer_frames <= 4096,
            "invalid audio.buffer_frames {}",
            a.buffer_frames
        );
        a.bitrate_bps()?;
        ensure!(
            a.local_rtp_port != 0 && a.local_rtcp_port != 0 && a.relay_udp_port != 0,
            "audio ports must be positive"
        );
        ensure!(
            a.local_rtp_port != a.local_rtcp_port
                && a.local_rtp_port != a.relay_udp_port
                && a.local_rtcp_port != a.relay_udp_port,
            "audio local_rtp_port, local_rtcp_port, and relay_udp_port must be distinct"
        );
        ensure!(
            matches!(
                self.media.backend.trim().to_ascii_lowercase().as_str(),
                "" | "auto" | "media-control" | "applescript" | "mpris" | "smtc" | "none"
            ),
            "invalid media.backend {:?}",
            self.media.backend
        );
        ensure!(
            !self.media.poll_interval.is_zero(),
            "media.poll_interval must be positive"
        );
        let p = &self.probe;
        ensure!(!p.interval.is_zero(), "probe.interval must be positive");
        ensure!(!p.timeout.is_zero(), "probe.timeout must be positive");
        ensure!(
            !p.direct_threshold_rtt.is_zero(),
            "probe.direct_threshold_rtt must be positive"
        );
        ensure!(
            p.up_success_count > 0,
            "probe.up_success_count must be positive"
        );
        ensure!(
            p.down_fail_count > 0,
            "probe.down_fail_count must be positive"
        );
        for ip in &p.fallback_lan_ips {
            ip.trim()
                .parse::<IpAddr>()
                .with_context(|| format!("invalid probe.fallback_lan_ips entry {ip:?}"))?;
        }
        Ok(())
    }
}
