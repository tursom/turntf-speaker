use super::*;
use serde_json::json;

const START: i64 = 1765627200000;

#[test]
fn discovery_and_lan_info() {
    let packet: serde_json::Value = serde_json::from_slice(&discover("10.0.0.2")).unwrap();
    assert_eq!(packet["type"], "audio_lan_discover");
    assert_eq!(packet["source_ip"], "10.0.0.2");
    let ns = packet["request_id"]
        .as_str()
        .unwrap()
        .strip_prefix("req-")
        .unwrap()
        .parse::<i64>()
        .unwrap();
    assert_eq!(packet["timestamp_ms"], ns / 1_000_000);
    let info = LanInfo::parse(
        br#"{
        "type":"audio_lan_info", "request_id":"req-1765627200",
        "lan_ips":["192.168.1.50", "bad-ip", "192.168.1.50", "0.0.0.0", " 10.0.0.8 ",
                   "::ffff:10.0.0.8", "::", "ff02::1", "224.0.0.1", "2001:db8::1"],
        "audio_udp_port":5000,"probe_udp_port":5002,"timestamp_ms":1765627200123
    }"#,
    )
    .unwrap();
    assert_eq!(
        info.lan_ips
            .iter()
            .map(ToString::to_string)
            .collect::<Vec<_>>(),
        ["192.168.1.50", "10.0.0.8", "2001:db8::1"]
    );
    assert_eq!((info.audio_udp_port, info.probe_udp_port), (5000, 5002));
    assert_eq!(info.timestamp_ms, START + 123);
}

#[test]
fn lan_defaults_and_invalid_packets() {
    let raw = br#"{"type":"audio_lan_info","audio_udp_port":0}"#;
    let info = LanInfo::parse(raw).unwrap();
    assert!(info.lan_ips.is_empty());
    assert_eq!((info.audio_udp_port, info.probe_udp_port), (5000, 5002));
    let info = LanInfo::parse_with_ports(raw, 7000, 7002).unwrap();
    assert_eq!((info.audio_udp_port, info.probe_udp_port), (7000, 7002));
    for invalid in [
        "",
        "{}",
        r#"{"type":"audio_lan_discover"}"#,
        r#"{"type":"audio_lan_info","audio_udp_port":-1}"#,
        r#"{"type":"audio_lan_info","probe_udp_port":65536}"#,
    ] {
        assert!(LanInfo::parse(invalid.as_bytes()).is_err());
    }
}

#[test]
fn ping_pong_codec_and_filtering() {
    let ts = START + 500;
    assert_eq!(ping(42, ts), b"TA-PING 42 1765627200500");
    let pong = b"TA-PONG 42 1765627200500";
    assert!(valid_pong(pong, 42, ts));
    assert!(!valid_pong(pong, 43, ts));
    assert!(!valid_pong(pong, 42, ts + 1));
    for invalid in [
        "GARBAGE 42 1765627200500",
        "TA-PONG 42",
        "TA-PONG 42 1765627200500 extra",
        "TA-PONG +42 1765627200500",
        "TA-PONG 42 x",
    ] {
        assert!(!valid_pong(invalid.as_bytes(), 42, ts));
    }
    assert!(valid_pong(
        b"  TA-PONG\t18446744073709551615 -1\n",
        u64::MAX,
        -1
    ));
}

#[test]
fn media_commands() {
    for name in [
        "play",
        "pause",
        "play_pause",
        "next",
        "previous",
        "stop",
        "seek",
        "sync",
    ] {
        let raw = json!({"type":"audio_media_command","request_id":"r1","command":format!(" {} ", name.to_uppercase()),"position_ms":30000,"timestamp_ms":START});
        let cmd = MediaCommand::parse(raw.to_string().as_bytes()).unwrap();
        assert_eq!(cmd.command, name);
        assert_eq!(cmd.position_ms, 30000);
    }
    assert_eq!(
        MediaCommand::parse(br#"{"type":"audio_media_command","command":"seek"}"#)
            .unwrap()
            .position_ms,
        0
    );
    for bad in [
        r#"{"type":"audio_media_state","command":"play"}"#,
        r#"{"type":"audio_media_command","command":""}"#,
        r#"{"type":"audio_media_command","command":"skip"}"#,
        r#"{"type":"audio_media_command","command":"seek","position_ms":-1}"#,
    ] {
        assert!(MediaCommand::parse(bad.as_bytes()).is_err());
    }
}

fn playing() -> MediaState {
    MediaState {
        active: true,
        playback_state: "playing".into(),
        timestamp_ms: START,
        title: "Song A".into(),
        artist: "Artist".into(),
        album: "Album".into(),
        app: "Music".into(),
        duration_ms: 200000,
        position_ms: 10000,
        playback_rate: 1.0,
        ..MediaState::stopped()
    }
}

#[test]
fn throttle_progress_and_track_resets() {
    let base = playing();
    assert!(base.should_publish(None));
    for (elapsed, position, expected) in [
        (5000, 15500, false),
        (5000, 25000, true),
        (5000, 17000, false),
        (5000, 17001, true),
        (200, 8800, true),
        (200, 9500, false),
        (200, 9499, true),
    ] {
        let next = MediaState {
            position_ms: position,
            timestamp_ms: START + elapsed,
            ..base.clone()
        };
        assert_eq!(
            next.should_publish(Some(&base)),
            expected,
            "position={position}"
        );
    }
    let mut next = MediaState {
        title: "Song B".into(),
        ..base.clone()
    };
    assert!(next.should_publish(Some(&base)));
    next.position_ms = 0;
    for elapsed in [799, 800, 1200] {
        let reset = MediaState {
            timestamp_ms: START + elapsed,
            ..next.clone()
        };
        assert_eq!(reset.should_publish(Some(&next)), elapsed >= 800);
    }
    assert!(!MediaState::stopped().should_publish(Some(&MediaState::stopped())));
}

#[test]
fn media_wire_and_artwork_deduplication() {
    let mut state = playing();
    let wire = serde_json::to_value(&state).unwrap();
    assert_eq!(wire["type"], "audio_media_state");
    assert_eq!(wire["artwork_hash"], "");
    assert!(wire.get("artwork_mime_type").is_none() && wire.get("artwork_data").is_none());
    assert_eq!(serde_json::from_value::<MediaState>(wire).unwrap(), state);
    state.artwork_hash = "hash".into();
    assert!(state.should_publish(Some(&playing())));
    let prev = state.clone();
    state.artwork_data = "data".into();
    assert!(!state.should_publish(Some(&prev)));
    state.playback_rate = 1.5;
    assert!(state.should_publish(Some(&prev)));
}

#[test]
fn extrapolate_for_sync_and_pause() {
    let mut state = MediaState {
        position_ms: 0,
        ..playing()
    };
    state.extrapolate(START + 25000);
    assert_eq!(
        (state.position_ms, state.timestamp_ms),
        (25000, START + 25000)
    );
    state.playback_state = "paused".into();
    state.extrapolate(START + 60000);
    assert_eq!(
        (state.position_ms, state.timestamp_ms),
        (25000, START + 25000)
    );
    state.playback_state = "playing".into();
    state.playback_rate = 1.5;
    state.extrapolate(START + 25001);
    assert_eq!(state.position_ms, 25002);
    state.playback_rate = 0.0;
    state.extrapolate(START + 300000);
    assert_eq!(state.position_ms, state.duration_ms);
}

#[test]
fn opus_rtp_header_and_rollover() {
    let mut rtp = RtpPacketizer {
        sequence: u16::MAX,
        timestamp: u32::MAX - 959,
        ssrc: 0x01020304,
    };
    assert_eq!(
        rtp.packet(&[9, 8], 960),
        [0x80, 96, 255, 255, 255, 255, 0xfc, 0x40, 1, 2, 3, 4, 9, 8]
    );
    assert_eq!(
        rtp.packet(&[7], 240),
        [0x80, 96, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 7]
    );
    assert_eq!(
        rtp.packet(&[6], 480),
        [0x80, 96, 0, 1, 0, 0, 0, 240, 1, 2, 3, 4, 6]
    );
}
