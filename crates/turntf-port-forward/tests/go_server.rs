//! TURNTF_BIN=/path/to/turntf cargo test -p turntf-port-forward --test go_server -- --ignored
use std::{
    env, fs,
    net::TcpListener,
    process::{Child, Command},
    time::Duration,
};

use anyhow::{bail, Result};
use tokio::{sync::mpsc, time::timeout};
use turntf::realtime::*;
use turntf_port_forward::{
    decode_packet_frame, encode_packet_frame,
    proto::{self, tunnel_envelope::Body},
    UdpRelay,
};

struct Server(Child);

impl Drop for Server {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

async fn login(rx: &mut mpsc::Receiver<Event>) -> Result<Login> {
    loop {
        match rx.recv().await {
            Some(Event::Login(info)) => return Ok(info),
            Some(Event::Disconnected(reason)) => eprintln!("waiting for server: {reason}"),
            other => bail!("unexpected login event: {other:?}"),
        }
    }
}

// Some servers also echo packets to the originating session. Select by source.
async fn receive(
    rx: &mut mpsc::Receiver<Event>,
    source: &SessionRef,
) -> Result<proto::TunnelEnvelope> {
    loop {
        let Some(Event::Packet { body, .. }) = rx.recv().await else {
            bail!("unexpected event during relay test")
        };
        let Ok(env) = decode_packet_frame(&body) else {
            continue;
        };
        if env
            .source_session
            .as_ref()
            .is_some_and(|s| s.session_id == source.session_id)
        {
            return Ok(env);
        }
    }
}

async fn roundtrip(
    a: &Bus,
    rx: &mut mpsc::Receiver<Event>,
    b: &Bus,
    peer: &mut mpsc::Receiver<Event>,
) -> Result<()> {
    let first = a.current_login().unwrap();
    let second = b.current_login().unwrap();
    let mut relay = UdpRelay::new(
        a.clone(),
        second.user,
        "audio".into(),
        Duration::ZERO,
        Duration::ZERO,
    );
    relay.login(Some(first.session.clone()));
    let payload = b"\x80\x60\0\x01\0\0\x03\xc0\x01\x02\x03\x04\xf8\xff\xfe";
    relay.send(payload.to_vec()).await?;
    let open = receive(peer, &first.session).await?;
    assert!(
        matches!(open.body,Some(Body::OpenRequest(ref req)) if req.rule=="audio" && req.network==proto::Network::Udp as i32)
    );
    let reply = |body| {
        encode_packet_frame(proto::TunnelEnvelope {
            body: Some(body),
            source_session: Some(proto::SessionRef {
                serving_node_id: second.session.serving_node_id,
                session_id: second.session.session_id.clone(),
            }),
            ..open.clone()
        })
    };
    let accepted = reply(Body::OpenResponse(proto::OpenResponse {
        accepted: true,
        ..Default::default()
    }))?;
    b.send(first.user, accepted, DeliveryMode::RouteRetry)
        .await?;
    let ack = receive(rx, &second.session).await?;
    relay
        .receive(second.user, &encode_packet_frame(ack)?)
        .await?;
    let packet = receive(peer, &first.session).await?;
    assert_eq!(packet.association_id, open.association_id);
    let Some(Body::Data(data)) = packet.body else {
        bail!("expected data")
    };
    let udp = tokio::net::UdpSocket::bind("127.0.0.1:0").await?;
    udp.send_to(&data.payload, udp.local_addr()?).await?;
    let mut buf = [0; 1500];
    let n = udp.recv(&mut buf).await?;
    assert_eq!(&buf[..n], payload);
    let response = reply(Body::Data(proto::Data {
        payload: buf[..n].to_vec(),
    }))?;
    b.send(first.user, response, DeliveryMode::BestEffort)
        .await?;
    let echo = receive(rx, &second.session).await?;
    assert_eq!(
        relay
            .receive(second.user, &encode_packet_frame(echo)?)
            .await?
            .as_deref(),
        Some(payload.as_slice())
    );
    relay.close().await;
    assert!(matches!(
        receive(peer, &first.session).await?.body,
        Some(Body::Close(_))
    ));
    Ok(())
}

#[tokio::test]
#[ignore = "requires a local Go turntf server binary"]
async fn go_realtime() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let addr = TcpListener::bind("127.0.0.1:0")?.local_addr()?;
    // Test-only bootstrap credentials from the server's config.example.toml.
    fs::write(
        dir.path().join("config.toml"),
        format!(
            r#"
[services.http]
listen_addr = "{addr}"
[cluster]
secret = "isolated-loopback-cluster"
[auth]
token_secret = "isolated-loopback-test"
[auth.bootstrap_admin]
username = "root"
login_name = "root"
password_hash = "$2a$10$1gGoT/pdOu8vX1W28skBPOB7ICjISmVgt9lMyZf9c6re6cMHU6mAa"
[logging]
level = "warn"
"#
        ),
    )?;
    let _server = Server(
        Command::new(env::var("TURNTF_BIN")?)
            .current_dir(dir.path())
            .args(["serve", "-c", "config.toml"])
            .spawn()?,
    );
    timeout(Duration::from_secs(12), async {
        let mut cfg = Config {
            base_urls: vec![format!("http://{addr}")],
            login_name: "root".into(),
            password: "root".into(),
            ping_interval: Duration::from_millis(200),
            ..Config::default()
        };
        let (a, mut rx) = start(cfg.clone());
        let first = login(&mut rx).await?;
        let user = UserRef {
            node_id: first.session.serving_node_id,
            user_id: 1,
        };
        assert_eq!(a.current_login().unwrap().user, user);
        cfg.login_name.clear();
        cfg.node_id = user.node_id;
        cfg.user_id = user.user_id;
        let (b, mut peer) = start(cfg);
        let second = login(&mut peer).await?;
        assert_ne!(second.session, first.session);
        for (mode, body) in [
            (
                DeliveryMode::RouteRetry,
                br#"{"type":"audio_lan_discover"}"#.to_vec(),
            ),
            (DeliveryMode::BestEffort, b"\0TPF\x01\xff\0".to_vec()),
        ] {
            a.send(user, body.clone(), mode).await?;
            match peer.recv().await {
                Some(Event::Packet {
                    sender,
                    body: received,
                }) => {
                    assert_eq!(sender, user);
                    assert_eq!(received, body);
                }
                other => bail!("unexpected packet event: {other:?}"),
            }
        }
        roundtrip(&a, &mut rx, &b, &mut peer).await?;
        b.reconnect();
        assert_ne!(login(&mut peer).await?.session, second.session);
        a.close().await;
        b.close().await;
        Ok(())
    })
    .await?
}
