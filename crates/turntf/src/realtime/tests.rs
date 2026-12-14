use super::*;
use crate::proto::{self, client_envelope::Body as Client, server_envelope::Body as Server};
use futures_util::{SinkExt, StreamExt};
use prost::Message;
use tokio::net::{TcpListener, TcpStream};
use tokio_tungstenite::{
    accept_async, accept_hdr_async,
    tungstenite::{handshake::server::Request as Handshake, Message as Frame},
    WebSocketStream,
};

type Peer = WebSocketStream<TcpStream>;
const USER: UserRef = UserRef {
    node_id: 21,
    user_id: 42,
};
const LIMIT: Duration = Duration::from_secs(3);

#[tokio::test]
async fn auth_and_version_errors_stop_retries_after_one_pass() {
    let (listener, mut cfg) = setup().await;
    cfg.base_urls.push(format!("{}/proxy", cfg.base_urls[0]));
    let (bus, mut rx) = start(cfg);
    let (mut ws, _) = accept(&listener).await;
    write(
        &mut ws,
        Server::Error(proto::Error {
            code: "unauthorized".into(),
            message: "denied".into(),
            request_id: 0,
        }),
    )
    .await;
    assert!(
        matches!(event(&mut rx).await, Event::Disconnected(msg) if msg.contains("unauthorized: denied"))
    );
    let (mut ws, _) = accept(&listener).await;
    write(
        &mut ws,
        Server::LoginResponse(proto::LoginResponse {
            protocol_version: "client-v1alpha4".into(),
            ..Default::default()
        }),
    )
    .await;
    assert!(
        matches!(event(&mut rx).await, Event::Fatal(msg) if msg.contains("unsupported_protocol_version"))
    );
    assert!(rx.recv().await.is_none());
    bus.close().await;
}

#[tokio::test]
async fn pipelined_audio_is_ordered_and_bound_to_session() {
    let (listener, cfg) = setup().await;
    let (bus, mut rx) = start(cfg);
    let (mut ws, _) = accept(&listener).await;
    write(&mut ws, success()).await;
    let Event::Login(login) = event(&mut rx).await else {
        panic!()
    };
    assert_eq!(login.user, USER);
    assert!(bus
        .send_on(
            &SessionRef::default(),
            USER,
            vec![0],
            DeliveryMode::RouteRetry
        )
        .await
        .unwrap_err()
        .to_string()
        .contains("stale turntf session"));
    assert!(bus
        .try_best_effort(&SessionRef::default(), USER, vec![1])
        .is_err());
    let mut pending = Vec::new();
    for seq in 0..128 {
        pending.push(
            bus.try_best_effort(&login.session, USER, vec![seq])
                .unwrap(),
        );
    }
    assert!(bus
        .try_best_effort(&login.session, USER, vec![128])
        .is_err());
    let mut ids = Vec::new();
    for seq in 0..128 {
        let Client::SendMessage(req) = read(&mut ws).await else {
            panic!()
        };
        assert_eq!(req.body, [seq]);
        ids.push(req.request_id);
        if seq == 63 {
            assert!(pending.iter_mut().all(|r| r.try_result().is_none()));
            for &request_id in ids.iter().rev() {
                write(
                    &mut ws,
                    Server::SendMessageResponse(proto::SendMessageResponse {
                        request_id,
                        body: Some(proto::send_message_response::Body::TransientAccepted(
                            Default::default(),
                        )),
                    }),
                )
                .await;
            }
        }
    }
    for receipt in pending.drain(..64) {
        let mut receipt = receipt;
        receipt.try_result().unwrap().unwrap();
    }
    assert!(pending.iter_mut().all(|r| r.try_result().is_none()));
    bus.close().await;
    assert!(pending.iter_mut().all(|r| r.try_result().unwrap().is_err()));
}

#[tokio::test]
async fn heartbeat_requires_matching_pong() {
    let (listener, mut cfg) = setup().await;
    cfg.ping_interval = Duration::from_millis(20);
    cfg.request_timeout = Duration::from_millis(500);
    let (bus, mut rx) = start(cfg);
    let (mut ws, _) = accept(&listener).await;
    write(&mut ws, success()).await;
    assert!(matches!(event(&mut rx).await, Event::Login(_)));
    let Client::Ping(ping) = read(&mut ws).await else {
        panic!()
    };
    write(
        &mut ws,
        Server::Pong(proto::Pong {
            request_id: ping.request_id,
        }),
    )
    .await;
    assert!(
        matches!(read(&mut ws).await, Client::Ping(next) if next.request_id != ping.request_id)
    );
    write(
        &mut ws,
        Server::Pong(proto::Pong {
            request_id: ping.request_id,
        }),
    )
    .await;
    assert!(
        matches!(event(&mut rx).await, Event::Disconnected(msg) if msg.contains("pong timeout"))
    );
    timeout(LIMIT, bus.close()).await.unwrap();
}

async fn setup() -> (TcpListener, Config) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let cfg = Config {
        base_urls: vec![format!("http://{}", listener.local_addr().unwrap())],
        login_name: "  speaker  ".into(),
        password: " $verbatim ".into(),
        request_timeout: LIMIT,
        ..Config::default()
    };
    (listener, cfg)
}

async fn event(rx: &mut mpsc::Receiver<Event>) -> Event {
    timeout(LIMIT, rx.recv()).await.unwrap().unwrap()
}

async fn read(ws: &mut Peer) -> Client {
    let frame = timeout(LIMIT, ws.next()).await.unwrap().unwrap().unwrap();
    let Frame::Binary(bytes) = frame else {
        panic!("expected binary frame")
    };
    proto::ClientEnvelope::decode(bytes).unwrap().body.unwrap()
}

async fn write(ws: &mut Peer, body: Server) {
    let bytes = proto::ServerEnvelope { body: Some(body) }.encode_to_vec();
    ws.send(Frame::Binary(bytes.into())).await.unwrap();
}

async fn accept(listener: &TcpListener) -> (Peer, proto::LoginRequest) {
    let (socket, _) = timeout(LIMIT, listener.accept()).await.unwrap().unwrap();
    let mut ws = accept_async(socket).await.unwrap();
    let Client::Login(login) = read(&mut ws).await else {
        panic!("missing login")
    };
    assert_eq!(login.protocol_version, "client-v1alpha5");
    assert!(login.transient_only);
    assert_eq!(login.password, " $verbatim ");
    assert_eq!(login.login_name, "speaker");
    assert!(login.user.is_none());
    (ws, login)
}

fn success() -> Server {
    Server::LoginResponse(proto::LoginResponse {
        protocol_version: "client-v1alpha5".into(),
        user: Some(proto::User {
            node_id: USER.node_id,
            user_id: USER.user_id,
            ..Default::default()
        }),
        session_ref: Some(proto::SessionRef {
            serving_node_id: 21,
            session_id: "test".into(),
        }),
    })
}

#[tokio::test]
async fn failover_message_ack_and_cursor_replay() {
    let (listener, mut cfg) = setup().await;
    cfg.base_urls.insert(0, "invalid://bad".into());
    let (bus, mut rx) = start(cfg);
    assert!(matches!(event(&mut rx).await, Event::Disconnected(_)));
    let (mut ws, login) = accept(&listener).await;
    assert!(login.seen_messages.is_empty());
    write(&mut ws, success()).await;
    assert!(matches!(event(&mut rx).await, Event::Login(_)));
    let sender = Some(proto::UserRef {
        node_id: USER.node_id,
        user_id: USER.user_id,
    });
    write(
        &mut ws,
        Server::PacketPushed(proto::PacketPushed {
            packet: Some(proto::Packet {
                sender,
                body: vec![7],
                ..Default::default()
            }),
        }),
    )
    .await;
    let mut cursors = Vec::new();
    for user_id in [101, 102] {
        let recipient = Some(proto::UserRef {
            node_id: 9,
            user_id,
        });
        let message = proto::Message {
            recipient,
            node_id: 3,
            seq: 10,
            sender,
            body: vec![0, 255],
            ..Default::default()
        };
        let cursor = proto::MessageCursor {
            recipient,
            node_id: 3,
            seq: 10,
        };
        write(
            &mut ws,
            Server::MessagePushed(proto::MessagePushed {
                message: Some(message),
            }),
        )
        .await;
        if cursors.is_empty() {
            assert!(
                matches!(event(&mut rx).await, Event::Packet { sender: USER, body } if body == [7])
            );
        }
        assert!(
            matches!(event(&mut rx).await, Event::Message { sender: USER, body } if body == [0, 255])
        );
        assert!(
            matches!(read(&mut ws).await, Client::AckMessage(ack) if ack.cursor == Some(cursor))
        );
        cursors.push(cursor);
    }
    drop(ws);
    assert!(matches!(event(&mut rx).await, Event::Disconnected(_)));
    let (_, login) = accept(&listener).await;
    assert_eq!(login.seen_messages, cursors);
    bus.close().await;
}

#[tokio::test]
async fn concurrent_rpc_matches_id_and_fails_pending_on_disconnect() {
    let (listener, cfg) = setup().await;
    let (bus, mut rx) = start(cfg);
    let (mut ws, _) = accept(&listener).await;
    write(&mut ws, success()).await;
    assert!(matches!(event(&mut rx).await, Event::Login(_)));
    let session = bus.current_login().unwrap().session;
    let client = bus.clone();
    let calls = tokio::spawn(async move {
        tokio::join!(
            client.send(USER, vec![1], DeliveryMode::BestEffort),
            client.send_on(&session, USER, vec![2], DeliveryMode::RouteRetry),
        )
    });
    let mut ids = Vec::new();
    for _ in 0..2 {
        let Client::SendMessage(req) = read(&mut ws).await else {
            panic!()
        };
        assert_eq!(
            req.target,
            Some(proto::UserRef {
                node_id: 21,
                user_id: 42
            })
        );
        assert_eq!(req.delivery_kind, 2);
        assert_eq!(req.delivery_mode, i32::from(req.body[0]));
        assert_eq!(req.sync_mode, 0);
        assert!(req.target_session.is_none());
        ids.push((req.request_id, req.delivery_mode));
    }
    assert_ne!(ids[0].0, ids[1].0);
    for (request_id, mode) in ids.into_iter().rev() {
        let response = if mode == 2 {
            Server::Error(proto::Error {
                request_id,
                code: "unavailable".into(),
                message: "offline".into(),
            })
        } else {
            Server::SendMessageResponse(proto::SendMessageResponse {
                request_id,
                body: Some(proto::send_message_response::Body::TransientAccepted(
                    Default::default(),
                )),
            })
        };
        write(&mut ws, response).await;
    }
    let (ok, err) = calls.await.unwrap();
    ok.unwrap();
    assert!(err
        .unwrap_err()
        .to_string()
        .contains("unavailable: offline"));
    let clone = bus.clone();
    let pending =
        tokio::spawn(async move { clone.send(USER, vec![1], DeliveryMode::BestEffort).await });
    assert!(matches!(read(&mut ws).await, Client::SendMessage(_)));
    bus.reconnect();
    assert!(pending
        .await
        .unwrap()
        .unwrap_err()
        .to_string()
        .contains("disconnected"));
    assert!(matches!(event(&mut rx).await, Event::Disconnected(_)));
    bus.close().await;
    bus.close().await;
}

#[tokio::test]
async fn realtime_url_keeps_proxy_prefix_and_removes_query() {
    let (listener, mut cfg) = setup().await;
    cfg.base_urls[0].push_str("/prefix///?unused=1#test");
    cfg.login_name.clear();
    cfg.node_id = USER.node_id;
    cfg.user_id = USER.user_id;
    let (bus, mut rx) = start(cfg);
    let (socket, _) = timeout(LIMIT, listener.accept()).await.unwrap().unwrap();
    let mut ws = accept_hdr_async(socket, |req: &Handshake, response| {
        assert_eq!(req.uri().to_string(), "/prefix/ws/realtime");
        Ok(response)
    })
    .await
    .unwrap();
    let Client::Login(login) = read(&mut ws).await else {
        panic!()
    };
    assert_eq!(
        login.user,
        Some(proto::UserRef {
            node_id: USER.node_id,
            user_id: USER.user_id
        })
    );
    assert!(login.login_name.is_empty());
    assert_eq!(login.password, " $verbatim ");
    write(&mut ws, success()).await;
    assert!(matches!(event(&mut rx).await, Event::Login(_)));
    bus.close().await;
}

async fn assert_closed(mut ws: Peer) {
    assert!(matches!(
        timeout(LIMIT, ws.next()).await.unwrap(),
        None | Some(Err(_)) | Some(Ok(Frame::Close(_)))
    ));
}

#[tokio::test]
async fn canceled_logins_close_sdk_connections() {
    let (listener, cfg) = setup().await;
    let (bus, rx) = start(cfg.clone());
    let (first, _) = accept(&listener).await;
    bus.reconnect();
    assert_closed(first).await;
    let (second, _) = accept(&listener).await;
    drop(rx);
    assert_closed(second).await;
    timeout(LIMIT, bus.close()).await.unwrap();

    let (bus, _rx) = start(cfg);
    let (third, _) = accept(&listener).await;
    timeout(LIMIT, bus.close()).await.unwrap();
    assert_closed(third).await;
}

#[tokio::test]
async fn login_and_receipt_deadlines() {
    let (listener, mut cfg) = setup().await;
    cfg.request_timeout = Duration::from_millis(250);
    let (bus, mut rx) = start(cfg);
    let (stalled, _) = accept(&listener).await;
    assert!(
        matches!(event(&mut rx).await, Event::Disconnected(msg) if msg.contains("login timed out"))
    );
    assert_closed(stalled).await;
    bus.reconnect(); // Interrupt retry backoff.
    let (mut ws, _) = accept(&listener).await;
    write(&mut ws, success()).await;
    let Event::Login(login) = event(&mut rx).await else {
        panic!()
    };
    let mut receipt = bus.try_best_effort(&login.session, USER, vec![1]).unwrap();
    assert!(matches!(read(&mut ws).await, Client::SendMessage(_)));
    let err = bus
        .send(USER, vec![2], DeliveryMode::RouteRetry)
        .await
        .unwrap_err();
    assert!(err.to_string().contains("timed out"));
    assert!(receipt
        .try_result()
        .unwrap()
        .unwrap_err()
        .to_string()
        .contains("timed out"));
    assert!(bus.current_login().is_some());
    bus.close().await;
}

#[test]
fn default_store_keeps_4096_distinct_cursors() {
    let mut store = MemoryCursorStore::default();
    for seq in 1..=4097 {
        let cursor = MessageCursor {
            recipient: USER,
            node_id: 3,
            seq,
        };
        store.remember(cursor);
        store.remember(cursor);
    }
    let seen = store.snapshot();
    assert_eq!(seen.len(), 4096);
    assert_eq!(seen[0].seq, 2);
    assert_eq!(seen.last().unwrap().seq, 4097);
}

#[tokio::test]
async fn full_event_queue_rejects_push_before_ack_and_replay() {
    let (listener, cfg) = setup().await;
    let (bus, mut rx) = start(cfg);
    let (mut ws, _) = accept(&listener).await;
    write(&mut ws, success()).await;
    assert!(matches!(event(&mut rx).await, Event::Login(_)));
    let sender = Some(proto::UserRef {
        node_id: 1,
        user_id: 2,
    });
    for _ in 0..rx.max_capacity() {
        write(
            &mut ws,
            Server::PacketPushed(proto::PacketPushed {
                packet: Some(proto::Packet {
                    sender,
                    body: vec![1],
                    ..Default::default()
                }),
            }),
        )
        .await;
    }
    timeout(LIMIT, async {
        while rx.capacity() != 0 {
            tokio::task::yield_now().await;
        }
    })
    .await
    .unwrap();
    write(
        &mut ws,
        Server::MessagePushed(proto::MessagePushed {
            message: Some(proto::Message {
                sender,
                recipient: sender,
                node_id: 3,
                seq: 1,
                body: vec![2],
                ..Default::default()
            }),
        }),
    )
    .await;
    assert_closed(ws).await; // An ACK here would lose the rejected message.
    for _ in 0..rx.max_capacity() {
        assert!(matches!(event(&mut rx).await, Event::Packet { .. }));
    }
    assert!(
        matches!(event(&mut rx).await, Event::Disconnected(msg) if msg.contains("event queue unavailable"))
    );
    let (_ws, login) = accept(&listener).await;
    assert!(login.seen_messages.is_empty());
    bus.close().await;
}
