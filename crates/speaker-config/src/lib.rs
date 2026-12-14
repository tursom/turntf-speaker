//! Shared pc.yaml model, including the JSON representation used by the settings UI.
use anyhow::{ensure, Context, Result};
use serde::{Deserialize, Deserializer, Serialize};
use std::collections::BTreeMap;
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::time::Duration;
use std::{env, fs};

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct Config {
    pub audio: AudioConfig,
    pub media: MediaConfig,
    pub probe: ProbeConfig,
    pub p2p: P2pConfig,
    pub turntf: TurntfConfig,
    pub peer: PeerConfig,
    pub daemon: DaemonConfig,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub modules: BTreeMap<String, serde_json::Value>,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct AudioConfig {
    pub enabled: bool,
    pub backend: String,
    pub switch_device: bool,
    pub device: String,
    pub bitrate: String,
    pub frame_duration_ms: usize,
    pub buffer_frames: usize,
    pub local_rtp_port: u16,
    pub local_rtcp_port: u16,
    pub relay_udp_port: u16,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub ffmpeg_path: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub switch_audio_source_path: String,
}

impl Default for AudioConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            switch_device: true,
            backend: "auto".into(),
            device: if cfg!(windows) {
                "CABLE Input (VB-Audio Virtual Cable)"
            } else if cfg!(target_os = "macos") {
                "BlackHole 2ch"
            } else {
                "turntf_speaker"
            }
            .into(),
            bitrate: "96k".into(),
            frame_duration_ms: 20,
            buffer_frames: 256,
            local_rtp_port: 15000,
            local_rtcp_port: 15001,
            relay_udp_port: 15002,
            ffmpeg_path: String::new(),
            switch_audio_source_path: String::new(),
        }
    }
}

impl AudioConfig {
    pub fn bitrate_bps(&self) -> Result<i32> {
        let raw = self.bitrate.trim().to_ascii_lowercase();
        if raw.is_empty() {
            return Ok(96000);
        }
        let (value, multiplier) = match raw.strip_suffix('k').or_else(|| raw.strip_suffix("kbps")) {
            Some(value) => (value, 1000),
            None => (raw.strip_suffix("bps").unwrap_or(&raw), 1),
        };
        let bps = value
            .trim()
            .parse::<i32>()
            .ok()
            .and_then(|v| v.checked_mul(multiplier))
            .with_context(|| format!("invalid audio bitrate {raw:?}"))?;
        ensure!(
            (6000..=510000).contains(&bps),
            "audio bitrate {bps} bps out of Opus range [6000..510000]"
        );
        Ok(bps)
    }
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct MediaConfig {
    pub enabled: bool,
    pub backend: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub media_control_path: String,
    #[serde(with = "duration")]
    pub poll_interval: Duration,
}

impl Default for MediaConfig {
    fn default() -> Self {
        Self {
            enabled: true,
            backend: "auto".into(),
            media_control_path: String::new(),
            poll_interval: Duration::from_secs(2),
        }
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct P2pConfig {
    pub enabled: bool,
    pub stun: Vec<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct ProbeConfig {
    #[serde(with = "duration")]
    pub interval: Duration,
    #[serde(with = "duration")]
    pub timeout: Duration,
    #[serde(with = "duration")]
    pub direct_threshold_rtt: Duration,
    pub up_success_count: u32,
    pub down_fail_count: u32,
    pub fallback_lan_ips: Vec<String>,
    pub default_audio_port: u16,
    pub default_probe_port: u16,
}

impl Default for ProbeConfig {
    fn default() -> Self {
        Self {
            interval: Duration::from_secs(2),
            timeout: Duration::from_millis(300),
            direct_threshold_rtt: Duration::from_millis(80),
            up_success_count: 2,
            down_fail_count: 3,
            fallback_lan_ips: Vec::new(),
            default_audio_port: 5000,
            default_probe_port: 5002,
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct TurntfConfig {
    #[serde(deserialize_with = "base_urls")]
    pub base_url: Vec<String>,
    pub credentials: CredentialsConfig,
    #[serde(with = "duration")]
    pub request_timeout: Duration,
    #[serde(with = "duration")]
    pub ping_interval: Duration,
}

fn base_urls<'de, D: Deserializer<'de>>(d: D) -> Result<Vec<String>, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Urls {
        Single(String),
        Many(Vec<String>),
    }
    Ok(match Option::<Urls>::deserialize(d)? {
        Some(Urls::Single(s)) if !s.trim().is_empty() => vec![s],
        Some(Urls::Many(list)) => list,
        _ => Vec::new(),
    })
}

impl Default for TurntfConfig {
    fn default() -> Self {
        Self {
            base_url: Vec::new(),
            credentials: CredentialsConfig::default(),
            request_timeout: Duration::from_secs(10),
            ping_interval: Duration::from_secs(10),
        }
    }
}

#[derive(Clone, Default, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct CredentialsConfig {
    pub node_id: i64,
    pub user_id: i64,
    pub login_name: String,
    pub password: PasswordConfig,
}

#[derive(Clone, Default, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct PasswordConfig {
    pub source: String,
    pub value: String,
}

impl std::fmt::Debug for PasswordConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("PasswordConfig")
            .field("source", &self.source)
            .finish_non_exhaustive()
    }
}

#[derive(Clone, Copy, Default, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(default, deny_unknown_fields)]
pub struct UserRefConfig {
    pub node_id: i64,
    pub user_id: i64,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct PeerConfig {
    pub server_user: UserRefConfig,
    pub remote_rule: String,
    #[serde(with = "duration")]
    pub handshake_timeout: Duration,
    #[serde(with = "duration")]
    pub udp_idle_timeout: Duration,
}

impl Default for PeerConfig {
    fn default() -> Self {
        Self {
            server_user: UserRefConfig::default(),
            remote_rule: "audio".into(),
            handshake_timeout: Duration::from_secs(10),
            udp_idle_timeout: Duration::from_secs(120),
        }
    }
}

#[derive(Clone, Default, Debug, Serialize, Deserialize, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct DaemonConfig {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub state_dir: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub socket_path: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub pid_file: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub log_file: String,
}

fn env_dir(key: &str) -> Option<PathBuf> {
    env::var_os(key)
        .map(PathBuf::from)
        .filter(|dir| dir.is_absolute())
}

fn home() -> PathBuf {
    env::home_dir().unwrap_or_else(env::temp_dir)
}

pub fn default_config_path() -> String {
    let dir = if cfg!(windows) {
        env_dir("APPDATA").unwrap_or_else(|| home().join("AppData/Roaming"))
    } else if cfg!(target_os = "macos") {
        home().join(".config")
    } else {
        env_dir("XDG_CONFIG_HOME").unwrap_or_else(|| home().join(".config"))
    };
    dir.join("turntf-speaker")
        .join("pc.yaml")
        .to_string_lossy()
        .into_owned()
}

pub fn default_state_dir() -> String {
    let dir = if cfg!(windows) {
        env_dir("LOCALAPPDATA")
            .unwrap_or_else(|| home().join("AppData/Local"))
            .join("turntf-speaker")
            .join("state")
    } else {
        let xdg = if cfg!(target_os = "macos") {
            None
        } else {
            env_dir("XDG_STATE_HOME")
        };
        xdg.unwrap_or_else(|| home().join(".local/state"))
            .join("turntf-speaker")
    };
    dir.to_string_lossy().into_owned()
}

pub fn expand_path(path: &str) -> String {
    let path = path.trim();
    if let Ok(rest) = Path::new(path).strip_prefix("~") {
        let mut dir = home();
        if !rest.as_os_str().is_empty() {
            dir.push(rest);
        }
        return dir.to_string_lossy().into_owned();
    }
    path.to_string()
}

fn config_path(path: &str) -> String {
    if path.trim().is_empty() {
        default_config_path()
    } else {
        expand_path(path)
    }
}

impl DaemonConfig {
    fn derived_paths(&self) -> [String; 3] {
        let dir = Path::new(&self.state_dir);
        let path = |file: &str| dir.join(file).to_string_lossy().into_owned();
        let socket = if cfg!(windows) {
            r"\\.\pipe\turntf-speaker".into()
        } else {
            path("turntf-speaker.sock")
        };
        [
            socket,
            path("turntf-speaker.pid"),
            path("turntf-speaker.log"),
        ]
    }

    fn resolve(&mut self) {
        self.state_dir = expand_path(&self.state_dir);
        if self.state_dir.is_empty() {
            self.state_dir = default_state_dir();
        }
        let defaults = self.derived_paths();
        for (field, default) in [
            &mut self.socket_path,
            &mut self.pid_file,
            &mut self.log_file,
        ]
        .into_iter()
        .zip(defaults)
        {
            *field = if field.trim().is_empty() {
                default
            } else {
                expand_path(field)
            };
        }
    }
}

impl Default for Config {
    fn default() -> Self {
        let mut daemon = DaemonConfig::default();
        daemon.resolve();
        Self {
            audio: AudioConfig::default(),
            media: MediaConfig::default(),
            probe: ProbeConfig::default(),
            p2p: P2pConfig::default(),
            turntf: TurntfConfig::default(),
            peer: PeerConfig::default(),
            daemon,
            modules: BTreeMap::new(),
        }
    }
}

impl Config {
    pub fn load(path: &str) -> Result<Self> {
        let cfg = Self::read(path, false)?;
        cfg.validate()?;
        Ok(cfg)
    }

    pub fn load_lenient(path: &str) -> Result<Self> {
        Self::read(path, true)
    }

    fn read(path: &str, missing_ok: bool) -> Result<Self> {
        let path = config_path(path);
        let bytes = match fs::read(&path) {
            Err(e) if missing_ok && e.kind() == io::ErrorKind::NotFound => {
                return Ok(Self::default())
            }
            result => result.with_context(|| format!("read config {path}"))?,
        };
        let mut cfg: Self =
            serde_yaml::from_slice(&bytes).with_context(|| format!("parse config {path}"))?;
        cfg.apply_defaults();
        Ok(cfg)
    }

    pub fn save(&self, path: &str) -> Result<()> {
        let mut cfg = self.clone();
        cfg.apply_defaults();
        cfg.validate()?;
        let d = &mut cfg.daemon;
        let defaults = d.derived_paths();
        for (field, default) in [&mut d.socket_path, &mut d.pid_file, &mut d.log_file]
            .into_iter()
            .zip(defaults)
        {
            if *field == default {
                field.clear();
            }
        }
        let path = PathBuf::from(config_path(path));
        let dir = path.parent().context("invalid config path")?;
        fs::create_dir_all(dir)?;
        let mut tmp = tempfile::NamedTempFile::new_in(dir)?;
        tmp.write_all(serde_yaml::to_string(&cfg)?.as_bytes())?;
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            tmp.as_file()
                .set_permissions(fs::Permissions::from_mode(0o600))?;
        }
        tmp.persist(&path)
            .with_context(|| format!("save config {}", path.display()))?;
        Ok(())
    }
}

mod duration;
mod validation;

#[cfg(test)]
mod tests;
