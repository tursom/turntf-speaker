use serde_json::{json, Value};
use std::{
    io::Write,
    path::PathBuf,
    process::{Command, Stdio},
    time::Duration,
};

struct Instance(PathBuf);

impl Instance {
    fn command(&self, args: &[&str]) -> Command {
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_turntf-speaker"));
        cmd.env("TURNTF_SPEAKER_CONFIG", &self.0).args(args);
        cmd
    }
    fn invoke(&self, args: &[&str]) -> Value {
        let out = self.command(args).output().unwrap();
        assert!(
            out.status.success(),
            "{args:?}: {}",
            String::from_utf8_lossy(&out.stderr)
        );
        serde_json::from_slice(&out.stdout).unwrap()
    }
}

impl Drop for Instance {
    fn drop(&mut self) {
        let _ = self.command(&["stop"]).output();
    }
}

#[test]
fn lifecycle_without_desktop_or_server() {
    let dir = tempfile::tempdir().unwrap();
    let app = Instance(dir.path().join("pc.yaml"));
    app.invoke(&["init-config"]);
    assert!(!app
        .command(&["init-config"])
        .output()
        .unwrap()
        .status
        .success());
    let mut cfg = app.invoke(&["config", "get"])["config"].take();
    cfg["audio"]["enabled"] = json!(false);
    cfg["media"] = json!({"enabled":false,"backend":"none"});
    cfg["turntf"]["base_url"] = json!("http://127.0.0.1:1");
    cfg["daemon"] = json!({"state_dir":dir.path()});
    #[cfg(windows)]
    {
        cfg["daemon"]["socket_path"] = json!(format!(
            r"\\.\pipe\turntf-speaker-test-{}",
            std::process::id()
        ));
    }
    let mut set = app
        .command(&["config", "set"])
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .spawn()
        .unwrap();
    set.stdin
        .take()
        .unwrap()
        .write_all(cfg.to_string().as_bytes())
        .unwrap();
    assert!(set.wait().unwrap().success());
    assert_eq!(app.invoke(&["status", "--json"])["running"], false);
    let info = app.invoke(&["toggle"]);
    assert_eq!(info["running"], true);
    assert!(!app.command(&["run"]).output().unwrap().status.success());
    let status = app.invoke(&["status", "--json"]);
    assert_eq!(status["pid"], info["pid"]);
    assert!(status["logs"].as_array().unwrap().len() >= 2);
    assert_eq!(app.invoke(&["module", "enable", "media"])["ok"], true);
    assert_eq!(
        app.invoke(&["module", "action", "media", "sync"])["ok"],
        true
    );
    assert_eq!(
        app.invoke(&["status", "--json"])["modules"][1]["state"],
        "running"
    );
    assert!(!app
        .command(&["module", "enable", "unknown"])
        .output()
        .unwrap()
        .status
        .success());
    assert_eq!(app.invoke(&["module", "disable", "media"])["ok"], true);
    assert_eq!(app.invoke(&["stop"])["running"], false);
    for _ in 0..50 {
        if !dir.path().join("turntf-speaker.pid").exists() {
            break;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    assert!(!dir.path().join("turntf-speaker.pid").exists());
    assert!(!dir.path().join("turntf-speaker.sock").exists());
    assert_eq!(app.invoke(&["status", "--json"])["running"], false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        assert_eq!(
            std::fs::metadata(&app.0).unwrap().permissions().mode() & 0o777,
            0o600
        );
    }
}

#[cfg(target_os = "linux")]
#[test]
#[ignore = "use scripts/test-pulse.sh to provide an isolated server"]
fn direct_rtp_and_kill_recovery() {
    use std::{fs, net::UdpSocket};
    let dir = tempfile::tempdir().unwrap();
    let app = Instance(dir.path().join("pc.yaml"));
    let sink = || {
        String::from_utf8(
            Command::new("pactl")
                .arg("get-default-sink")
                .output()
                .unwrap()
                .stdout,
        )
        .unwrap()
        .trim()
        .to_string()
    };
    assert_eq!(sink(), "original");
    let audio = UdpSocket::bind("127.0.0.1:0").unwrap();
    let probe = UdpSocket::bind("127.0.0.1:0").unwrap();
    let relay = UdpSocket::bind("127.0.0.1:0").unwrap();
    let cfg = json!({
        "daemon":{"state_dir":dir.path()},"media":{"enabled":false},
        "audio":{"backend":"pulse","relay_udp_port":relay.local_addr().unwrap().port()},
        "probe":{"fallback_lan_ips":["127.0.0.1"],"interval":"100ms","timeout":"60ms",
            "default_audio_port":audio.local_addr().unwrap().port(),"default_probe_port":probe.local_addr().unwrap().port()},
        "turntf":{"base_url":"http://127.0.0.1:1","credentials":{"login_name":"test","password":{"value":"test"}}},
        "peer":{"server_user":{"node_id":1,"user_id":2}}
    });
    drop(relay);
    fs::write(&app.0, cfg.to_string()).unwrap();
    let mut daemon = app.command(&["run"]).spawn().unwrap();
    let mut buf = [0; 2048];
    for socket in [&probe, &audio] {
        socket
            .set_read_timeout(Some(Duration::from_secs(5)))
            .unwrap();
    }
    for _ in 0..2 {
        let (n, source) = probe.recv_from(&mut buf).unwrap();
        let request = std::str::from_utf8(&buf[..n]).unwrap();
        assert!(request.starts_with("TA-PING "));
        probe
            .send_to(request.replace("TA-PING", "TA-PONG").as_bytes(), source)
            .unwrap();
    }
    let mut frame = || {
        assert!(audio.recv(&mut buf).unwrap() > 12);
        assert_eq!(&buf[..2], &[0x80, 96]);
        (
            u16::from_be_bytes(buf[2..4].try_into().unwrap()),
            u32::from_be_bytes(buf[4..8].try_into().unwrap()),
        )
    };
    let (seq, ts) = frame();
    assert_eq!(frame(), (seq.wrapping_add(1), ts.wrapping_add(960)));
    assert_eq!(sink(), "turntf_speaker");
    let status = app.invoke(&[
        "module",
        "--mode",
        "force_relay",
        "action",
        "audio",
        "set_route_mode",
    ]);
    assert_eq!(status["mode"], "RELAY");
    daemon.kill().unwrap();
    daemon.wait().unwrap();
    assert!(dir.path().join("linux-null-sink.id").exists());
    let mut cfg = cfg;
    cfg["audio"]["enabled"] = json!(false);
    fs::write(&app.0, cfg.to_string()).unwrap();
    app.invoke(&["toggle"]);
    assert_eq!(sink(), "original");
    assert!(!dir.path().join("linux-null-sink.id").exists());
    app.invoke(&["module", "enable", "audio"]);
    assert_eq!(sink(), "turntf_speaker");
    app.invoke(&["stop"]);
    assert_eq!(sink(), "original");
    assert!(!dir.path().join("saved-audio-device.txt").exists());
}
