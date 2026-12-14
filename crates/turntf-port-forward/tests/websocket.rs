mod support;

use std::time::Duration;
use support::{frame, Mock, PEER};
use turntf::realtime::UserRef;
use turntf_port_forward::proto::{tunnel_envelope::Body, Close, Data, Network, OpenResponse};

fn response(accepted: bool) -> Body {
    Body::OpenResponse(OpenResponse {
        accepted,
        ..Default::default()
    })
}

fn data(payload: &[u8]) -> Body {
    Body::Data(Data {
        payload: payload.to_vec(),
    })
}

fn close(code: &str) -> Body {
    Body::Close(Close { code: code.into() })
}

// Leave time running during socket I/O to avoid automatic timer advancement.
async fn elapse(ms: u64) {
    tokio::time::pause();
    tokio::time::advance(Duration::from_millis(ms)).await;
    tokio::time::resume();
}

#[tokio::test]
async fn bidirectional_datagrams_and_refresh() {
    let (mut mock, mut relay) = Mock::connect().await;
    relay.send(vec![0, 0xff]).await.unwrap();
    relay.send(vec![]).await.unwrap();
    let open = mock.next().await;
    let id = &open.association_id;
    let Some(Body::OpenRequest(req)) = &open.body else {
        panic!("expected open")
    };
    assert_eq!(req.rule, "audio");
    assert_eq!(req.network, Network::Udp as i32);
    assert_eq!(req.source_session, open.source_session);
    assert_eq!(req.source_session.as_ref().unwrap().session_id, "sess-1");
    assert_eq!(relay.stats()["relay_state"], "opening");
    assert_eq!(relay.stats()["relay_packets_sent"], 0);

    let other = UserRef {
        user_id: 42,
        ..PEER
    };
    relay
        .receive(other, &frame(id, response(true)))
        .await
        .unwrap();
    relay
        .receive(PEER, &frame(&[1; 15], response(true)))
        .await
        .unwrap();
    assert_eq!(relay.stats()["relay_state"], "opening");
    mock.reply(&mut relay, id, response(true)).await.unwrap();
    relay.send(vec![3]).await.unwrap();
    for payload in [&[0, 0xff][..], &[], &[3]] {
        let sent = mock.next().await;
        assert_eq!(&sent.association_id, id);
        assert_eq!(sent.source_session, open.source_session);
        assert_eq!(sent.body, Some(data(payload)));
    }
    let reverse = [0x80, 0x60, 0, 0xff];
    assert_eq!(
        mock.reply(&mut relay, id, data(&reverse))
            .await
            .unwrap()
            .unwrap(),
        reverse
    );
    assert_eq!(relay.stats()["relay_bytes_sent"], 3);
    assert_eq!(relay.stats()["relay_packets_sent"], 3);
    relay.refresh().await.unwrap();
    assert_eq!(mock.next().await, open);
    mock.reply(&mut relay, id, response(true)).await.unwrap();
    assert_eq!(relay.stats()["relay_state"], "open");
    assert_eq!(relay.stats()["relay_opens"], 1);
    relay.refresh().await.unwrap();
    assert_eq!(mock.next().await, open);
    assert!(mock.reply(&mut relay, id, response(false)).await.is_err());
    assert_eq!(relay.stats()["relay_state"], "idle");
    relay.send(vec![4]).await.unwrap();
    let replacement = mock.next().await;
    assert_ne!(&replacement.association_id, id);
    relay.close().await;
    let shutdown = mock.next().await;
    assert_eq!(shutdown.association_id, replacement.association_id);
    assert_eq!(shutdown.body, Some(close("shutdown")));
    mock.bus.close().await;
}

#[tokio::test]
async fn bounded_queue_and_session_invalidation() {
    let (mut mock, mut relay) = Mock::connect().await;
    relay.send(vec![0]).await.unwrap();
    let stale = mock.next().await.association_id;
    relay.login(None);
    assert!(relay.send(vec![0]).await.is_err());
    relay.login(Some(mock.bus.current_login().unwrap().session));
    for n in 0..66 {
        relay.send(vec![n]).await.unwrap();
    }
    let open = mock.next().await;
    assert_ne!(open.association_id, stale);
    assert_eq!(open.source_session.unwrap().session_id, "sess-1");
    assert_eq!(relay.stats()["relay_packets_dropped"], 4);
    assert!(mock
        .reply(&mut relay, &stale, data(&[1]))
        .await
        .unwrap()
        .is_none());
    mock.reply(&mut relay, &stale, close("stale"))
        .await
        .unwrap();
    mock.reply(&mut relay, &open.association_id, response(true))
        .await
        .unwrap();
    for n in 2..66 {
        assert_eq!(mock.next().await.body, Some(data(&[n])));
    }
    mock.reply(&mut relay, &open.association_id, close("remote"))
        .await
        .unwrap();
    assert_eq!(relay.stats()["relay_state"], "idle");
    mock.bus.close().await;
}

#[tokio::test]
async fn handshake_bounds_server_ack_wait() {
    let (mock, mut relay) = Mock::with_handshake(Duration::from_millis(100), false).await;
    let error = tokio::time::timeout(Duration::from_secs(1), relay.send(vec![1]))
        .await
        .unwrap()
        .unwrap_err();
    assert!(error.to_string().contains("open timeout"));
    assert_eq!(relay.stats()["relay_state"], "idle");
    assert_eq!(relay.stats()["relay_packets_dropped"], 1);
    mock.bus.close().await;
}

#[tokio::test]
async fn late_peer_acceptance_cannot_flush_expired_audio() {
    let (mut mock, mut relay) = Mock::connect().await;
    relay.send(vec![1]).await.unwrap();
    let id = mock.next().await.association_id;
    elapse(10_000).await;
    assert!(mock.reply(&mut relay, &id, response(true)).await.is_err());
    assert_eq!(relay.stats()["relay_state"], "idle");
    assert_eq!(relay.stats()["relay_packets_sent"], 0);
    mock.bus.close().await;
}

#[tokio::test]
async fn retry_cooldown_handshake_and_idle_deadlines() {
    let (mut mock, mut relay) = Mock::connect().await;
    relay.send(vec![1]).await.unwrap();
    let first = mock.next().await;
    elapse(300).await;
    relay.tick().await.unwrap();
    assert_eq!(mock.next().await, first);
    elapse(9700).await;
    assert!(relay.tick().await.is_err());
    assert!(relay.send(vec![2]).await.is_err());
    elapse(500).await;
    relay.send(vec![3]).await.unwrap();
    let second = mock.next().await;
    assert_ne!(first.association_id, second.association_id);
    assert!(mock
        .reply(&mut relay, &second.association_id, response(false))
        .await
        .is_err());
    assert!(relay.send(vec![4]).await.is_err());
    elapse(500).await;
    relay.send(vec![5]).await.unwrap();
    let id = mock.next().await.association_id;
    mock.reply(&mut relay, &id, response(true)).await.unwrap();
    assert_eq!(mock.next().await.body, Some(data(&[5])));
    elapse(90_000).await;
    mock.reply(&mut relay, &id, data(&[6])).await.unwrap();
    elapse(60_000).await;
    relay.tick().await.unwrap();
    assert_eq!(relay.stats()["relay_state"], "open");
    elapse(60_000).await;
    relay.tick().await.unwrap();
    let idle = mock.next().await;
    assert_eq!(idle.association_id, id);
    assert_eq!(idle.body, Some(close("idle_timeout")));
    assert_eq!(relay.stats()["relay_state"], "idle");
    mock.bus.close().await;
}
