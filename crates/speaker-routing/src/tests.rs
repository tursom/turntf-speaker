use super::*;
use std::net::Ipv4Addr;

const A: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);
const B: IpAddr = IpAddr::V4(Ipv4Addr::new(127, 0, 0, 2));

fn setup() -> (Router, mpsc::Receiver<Vec<u8>>) {
    let (tx, rx) = mpsc::channel(2);
    let cfg = ProbeConfig {
        fallback_lan_ips: vec![A.to_string()],
        ..Default::default()
    };
    (Router::new(cfg, "relay".into(), tx), rx)
}
fn ok(ip: IpAddr, ms: u64) -> Outcome {
    (ip, Ok(Duration::from_millis(ms)))
}
fn miss(ip: IpAddr) -> Outcome {
    (ip, Err(anyhow::anyhow!("timeout")))
}

#[test]
fn hysteresis_and_fresh_failover() {
    let (mut r, mut rx) = setup();
    r.forwarder.forward(b"initial");
    assert_eq!(rx.try_recv().unwrap(), b"initial");
    r.update(&[A, B], 5000, 5002);
    r.evaluate(vec![ok(A, 15), ok(B, 3)]);
    assert_eq!(r.mode(), RouteMode::Relay);
    assert!(r.next_delay() < r.cfg.interval);
    r.evaluate(vec![ok(A, 10), ok(B, 4)]);
    assert_eq!(r.targets(true), vec![B]);
    r.evaluate(vec![miss(B)]);
    assert!(r.next_delay() < r.cfg.interval);
    r.evaluate(vec![ok(B, 5)]);
    for _ in 0..2 {
        r.evaluate(vec![miss(B)]);
    }
    assert_eq!(r.mode(), RouteMode::Direct);
    r.evaluate(vec![miss(B)]);
    assert_eq!(r.mode(), RouteMode::Relay); // A's old measurements don't count
    for _ in 0..2 {
        r.evaluate(vec![ok(B, 4)]);
    }
    for _ in 0..3 {
        r.evaluate(vec![miss(B), ok(A, 5)]);
    }
    assert_eq!(r.targets(true), vec![A]);
    assert_eq!(r.transitions, 4);
    r.update(&[], 5000, 5002);
    assert_eq!(r.mode(), RouteMode::Relay);
    assert_eq!(r.candidates.len(), 1);
    assert_eq!(r.candidates[&A].up, 0);
}

#[test]
fn redial_and_port_change_keep_the_encoder_callback() {
    let sink = UdpSocket::bind("127.0.0.1:0").unwrap();
    sink.set_read_timeout(Some(Duration::from_secs(1))).unwrap();
    let (mut r, _rx) = setup();
    let f = r.forwarder();
    r.set_override("force_direct").unwrap();
    r.update(&[A], sink.local_addr().unwrap().port(), 5002);
    let first = f.direct.load_full().unwrap();
    let before = r.transitions;
    r.refresh();
    assert!(!Arc::ptr_eq(&first, &f.direct.load_full().unwrap()));
    assert_eq!(before, r.transitions);
    f.forward(b"rtp");
    let mut buf = [0; 3];
    sink.recv(&mut buf).unwrap();
    assert_eq!(&buf, b"rtp");
    r.set_override("force_relay").unwrap();
    for _ in 0..3 {
        r.evaluate(vec![ok(A, 1)]);
    }
    assert_eq!(r.mode(), RouteMode::Relay);
    assert!(r.set_override("bogus").is_err());
}

#[test]
fn failed_write_falls_back_without_waiting_for_probe() {
    let (r, mut rx) = setup();
    // An unconnected socket makes send fail deterministically, even on loopback.
    r.forwarder.direct.store(Some(Arc::new(Direct {
        socket: UdpSocket::bind("127.0.0.1:0").unwrap(),
        addr: SocketAddr::new(A, 5000),
        forced: false,
        errors: 1.into(),
        failed: false.into(),
    })));
    r.forwarder.forward(b"resend");
    assert_eq!(r.mode(), RouteMode::Relay);
    assert_eq!(rx.try_recv().unwrap(), b"resend");
}

#[test]
fn source_only_advertises_private_ipv4() {
    for addr in ["192.168.0.50", "192.168.101.97", "10.1.0.2"] {
        assert_eq!(private_ipv4(addr.parse().unwrap()).unwrap(), addr);
    }
    for addr in ["127.0.0.1", "203.0.113.1", "::1", "0.0.0.0"] {
        assert!(private_ipv4(addr.parse().unwrap()).is_none());
    }
}

#[tokio::test]
async fn ignores_stale_or_malformed_pongs() {
    let server = tokio::net::UdpSocket::bind("127.0.0.1:0").await.unwrap();
    let addr = server.local_addr().unwrap();
    tokio::spawn(async move {
        let mut buf = [0; 256];
        let (n, peer) = server.recv_from(&mut buf).await.unwrap();
        let ping = std::str::from_utf8(&buf[..n]).unwrap();
        let ms = ping.strip_prefix("TA-PING 7 ").unwrap();
        for msg in [
            "BAD".into(),
            format!("TA-PONG 6 {ms}"),
            "TA-PONG 7 0".into(),
            format!("TA-PONG 7 {ms}"),
        ] {
            server.send_to(msg.as_bytes(), peer).await.unwrap();
        }
    });
    probe(addr, 7, Duration::from_millis(500)).await.unwrap();
}
