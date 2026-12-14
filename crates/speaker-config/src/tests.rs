use super::*;
use serde_json::json;

const LOGIN: &str = r#"
turntf:
  base_url: "https://turntf.example.com"
  credentials:
    login_name: mac-speaker-client
    password: { source: plain, value: secret-pw }
peer:
  server_user: { node_id: 4096, user_id: 1036 }
  remote_rule: audio
"#;

fn load(text: &str) -> Result<Config> {
    let dir = tempfile::tempdir()?;
    let path = dir.path().join("pc.yaml");
    fs::write(&path, text)?;
    Config::load(path.to_str().unwrap())
}

#[test]
fn spec_example() {
    let cfg = load(&format!(
        r#"
audio:
  device: BlackHole 2ch
  bitrate: 96k
  local_rtp_port: 15000
  local_rtcp_port: 15001
  relay_udp_port: 15002
media: {{ enabled: true, backend: auto }}
probe:
  interval: 2s
  timeout: 300ms
  direct_threshold_rtt: 80ms
  up_success_count: 2
  down_fail_count: 3
  fallback_lan_ips: [192.168.1.99]
{LOGIN}"#
    ))
    .unwrap();
    assert!(cfg.audio.enabled && cfg.audio.switch_device);
    assert_eq!(cfg.audio.backend, "auto");
    assert_eq!(cfg.audio.frame_duration_ms, 20);
    assert_eq!(cfg.audio.buffer_frames, 256);
    assert!(cfg.media.enabled);
    assert_eq!(cfg.media.backend, "auto");
    assert_eq!(cfg.media.poll_interval, Duration::from_secs(2));
    assert_eq!(cfg.probe.interval, Duration::from_secs(2));
    assert_eq!(cfg.probe.timeout, Duration::from_millis(300));
    assert_eq!(cfg.probe.direct_threshold_rtt, Duration::from_millis(80));
    assert_eq!(cfg.turntf.base_url, ["https://turntf.example.com"]);
    assert_eq!(cfg.turntf.credentials.login_name, "mac-speaker-client");
    assert_eq!(cfg.turntf.credentials.password.value, "secret-pw");
    assert!(!format!("{cfg:?}").contains("secret-pw"));
}

#[test]
fn p2p_is_opt_in_and_accepts_only_udp_stun_servers() {
    assert_eq!(load(LOGIN).unwrap().p2p, P2pConfig::default());
    let cfg = load(&format!(
        "{LOGIN}p2p:\n  enabled: true\n  stun: [' stun:example.com:3478 ', 'stun:[::1]:3478']"
    ))
    .unwrap();
    assert!(cfg.p2p.enabled);
    assert_eq!(cfg.p2p.stun, ["stun:example.com:3478", "stun:[::1]:3478"]);
    for bad in [
        "turn:host:3478",
        "stun:host:0",
        "stun:host:3478?transport=tcp",
        "stun://host:3478",
        "stun:user@host:3478",
        "stun::3478",
    ] {
        assert!(
            load(&format!("{LOGIN}p2p:\n  stun: ['{bad}']")).is_err(),
            "{bad}"
        );
    }
    let mut cfg = cfg;
    cfg.p2p.stun = vec!["stun:localhost:3478".into(); 5];
    assert!(cfg.validate().is_err());
}

#[test]
fn urls_normalize_and_preserve_order() {
    let cfg = load(&LOGIN.replace("\"https://turntf.example.com\"", r#"[" https://node1.example.com/ ", "https://node2.example.com", "https://node1.example.com"]"#)).unwrap();
    assert_eq!(
        cfg.turntf.base_url,
        ["https://node1.example.com", "https://node2.example.com"]
    );
    for invalid in [
        "[]",
        "['']",
        "[ftp://node1.example.com]",
        "'https://'",
        "null",
        "'ws:///missing-host'",
    ] {
        let raw = LOGIN.replace("\"https://turntf.example.com\"", invalid);
        assert!(load(&raw).is_err(), "{invalid}");
    }
}

#[test]
fn invalid_sections() {
    for invalid in [
        "probe: {fallback_lan_ips: [not-an-ip]}",
        "media: {backend: invalid-backend}",
        "audio: {backend: unknown}",
        "audio: {frame_duration_ms: 15}",
        "audio: {local_rtp_port: 15001}",
        "audio: {local_rtcp_port: 65536}",
        "audio: {buffer_frames: 4097}",
        "audio: {bitrate: 5k}",
        "audio: {unknown: true}",
        "probe: {interval: -2s}",
        "media: {poll_interval: 5days}",
        "extra: {}",
        "---\n{}",
    ] {
        assert!(load(&format!("{LOGIN}{invalid}")).is_err(), "{invalid}");
    }
    assert!(load(&LOGIN.replace("source: plain", "source: other")).is_err());
    assert!(load(&LOGIN.replace("user_id: 1036", "user_id: 0")).is_err());
    assert!(load(&LOGIN.replace("mac-speaker-client", "''")).is_err());
}

#[test]
fn cross_platform_defaults_and_explicit_disables() {
    let mut cfg = load(&format!("{LOGIN}audio: {{enabled: false, switch_device: false, backend: ' WASAPI ', frame_duration_ms: 0}}\nmedia: {{enabled: false, backend: ' NONE '}}\nprobe: {{timeout: 0s}}\n")).unwrap();
    assert!(!cfg.audio.enabled && !cfg.audio.switch_device && !cfg.media.enabled);
    assert_eq!(cfg.audio.backend, "wasapi");
    assert_eq!(cfg.media.backend, "none");
    assert_eq!(cfg.audio.frame_duration_ms, 20);
    assert_eq!(cfg.probe.timeout, Duration::from_millis(300));
    assert_eq!(
        (cfg.probe.default_audio_port, cfg.probe.default_probe_port),
        (5000, 5002)
    );
    #[cfg(target_os = "linux")]
    assert_eq!(cfg.audio.device, "turntf_speaker");
    assert!(Path::new(&default_config_path()).ends_with("turntf-speaker/pc.yaml"));
    assert_eq!(
        expand_path(" ~/speaker "),
        home().join("speaker").to_string_lossy()
    );
    for backend in ["auto", "coreaudio", "pulse", "pipewire", "wasapi", "ffmpeg"] {
        cfg.audio.backend = backend.into();
        cfg.validate().unwrap();
    }
    for backend in [
        "auto",
        "media-control",
        "applescript",
        "mpris",
        "smtc",
        "none",
    ] {
        cfg.media.backend = backend.into();
        cfg.validate().unwrap();
    }
}

#[test]
fn parse_bitrate_bps() {
    for (raw, want) in [
        ("", 96000),
        ("96k", 96000),
        ("128K", 128000),
        ("64kbps", 64000),
        ("48000", 48000),
        ("48000bps", 48000),
        ("6 k", 6000),
        ("510K", 510000),
    ] {
        let cfg = AudioConfig {
            bitrate: raw.into(),
            ..AudioConfig::default()
        };
        assert_eq!(cfg.bitrate_bps().unwrap(), want);
    }
    for raw in ["bad", "1000", "900k", "2147483647k"] {
        let cfg = AudioConfig {
            bitrate: raw.into(),
            ..AudioConfig::default()
        };
        assert!(cfg.bitrate_bps().is_err());
    }
}

#[test]
fn json_round_trip_and_atomic_save() {
    let mut cfg = load(&format!(
        "{LOGIN}daemon: {{state_dir: ~/test-state}}\nmodules: {{demo: {{name: test}}}}"
    ))
    .unwrap();
    cfg.turntf.base_url = vec![
        "https://node1.example.com/".into(),
        "https://node2.example.com".into(),
    ];
    cfg.apply_defaults();
    let data = serde_json::to_value(&cfg).unwrap();
    assert_eq!(data["peer"]["udp_idle_timeout"], "2m0s");
    assert_eq!(data["probe"]["timeout"], "300ms");
    let mut decoded: Config = serde_json::from_value(data).unwrap();
    assert_eq!(cfg, decoded);
    let dir = tempfile::tempdir().unwrap();
    let target = dir.path().join("nested/pc.yaml");
    let path = target.to_str().unwrap();
    decoded.save(path).unwrap();
    let yaml = fs::read_to_string(path).unwrap();
    for key in ["socket_path:", "pid_file:", "log_file:"] {
        assert!(!yaml.contains(key));
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            fs::metadata(path).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }
    let reloaded = Config::load(path).unwrap();
    assert_eq!(cfg, reloaded);
    assert_eq!(reloaded.turntf.base_url[0], "https://node1.example.com");
    assert_eq!(reloaded.turntf.credentials.password.value, "secret-pw");
    decoded.turntf.credentials.password.value.clear();
    assert!(decoded.save(path).is_err());
    assert_eq!(fs::read_to_string(path).unwrap(), yaml);
    decoded.turntf.credentials.password = PasswordConfig {
        source: "hashed".into(),
        value: "  pass-through  ".into(),
    };
    decoded.daemon.log_file = "custom.log".into();
    decoded.save(path).unwrap();
    assert_eq!(Config::load(path).unwrap(), decoded);
}

#[test]
fn lenient_load_only_allows_missing_or_semantically_invalid_files() {
    let dir = tempfile::tempdir().unwrap();
    let target = dir.path().join("pc.yaml");
    let path = target.to_str().unwrap();
    assert!(Config::load(path).is_err());
    assert_eq!(Config::load_lenient(path).unwrap(), Config::default());
    fs::write(path, "audio: {device: custom}").unwrap();
    assert_eq!(Config::load_lenient(path).unwrap().audio.device, "custom");
    assert!(Config::load(path).is_err());
    for bad in ["audio: [", "bad: 1", "audio: {typo: 2}", "{}\n---\n{}"] {
        fs::write(path, bad).unwrap();
        assert!(Config::load_lenient(path).is_err());
    }
}

#[test]
fn go_durations_and_numeric_credentials() {
    let mut cfg: Config = serde_json::from_value(json!({
        "turntf": {"base_url":"wss://example.com", "credentials":{"node_id":1,"user_id":2,"password":{"value":"pw"}}},
        "peer": {"server_user":{"node_id":1,"user_id":3}},
        "probe": {"timeout": 123456789, "interval":"1h2m3.004s", "direct_threshold_rtt":".5ms2us3ns"}
    })).unwrap();
    cfg.apply_defaults();
    cfg.validate().unwrap();
    assert_eq!(cfg.probe.timeout, Duration::from_nanos(123456789));
    assert_eq!(cfg.probe.interval, Duration::from_millis(3723004));
    assert_eq!(cfg.probe.direct_threshold_rtt, Duration::from_nanos(502003));
    let data = serde_json::to_value(&cfg).unwrap();
    assert_eq!(data["probe"]["interval"], "1h2m3.004s");
    assert_eq!(serde_json::from_value::<Config>(data).unwrap(), cfg);
}
