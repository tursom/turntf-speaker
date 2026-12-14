use super::*;
use crate::proto::{self, client_envelope::Body as Client, server_envelope::Body as Server};
use futures_util::{SinkExt, StreamExt};
use prost::Message;
use tokio::net::{TcpListener, TcpStream};
use tokio_tungstenite::{accept_async, tungstenite::Message as Frame, WebSocketStream};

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
    assert!(bus
        .try_best_effort(&SessionRef::default(), USER, vec![1])
        .is_err());
    let mut pending = Vec::new();
    for seq in 0..32 {
        pending.push(
            bus.try_best_effort(&login.session, USER, vec![seq])
                .unwrap(),
        );
    }
    for seq in 0..32 {
        let Client::SendMessage(req) = read(&mut ws).await else {
            panic!()
        };
        assert_eq!(req.body, [seq]);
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
        session_ref: Some(proto::SessionRef {
            serving_node_id: 21,
            session_id: "test".into(),
        }),
        ..Default::default()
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
    let message = proto::Message {
        node_id: 3,
        seq: 10,
        sender: Some(proto::UserRef {
            node_id: 21,
            user_id: 42,
        }),
        body: vec![0, 255],
        ..Default::default()
    };
    let cursor = proto::MessageCursor {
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
    assert!(
        matches!(event(&mut rx).await, Event::Packet { sender: USER, body } if body == [0, 255])
    );
    assert!(matches!(read(&mut ws).await, Client::AckMessage(ack) if ack.cursor == Some(cursor)));
    drop(ws);
    assert!(matches!(event(&mut rx).await, Event::Disconnected(_)));
    let (_, login) = accept(&listener).await;
    assert_eq!(login.seen_messages, [cursor]);
    bus.close().await;
}

#[tokio::test]
async fn concurrent_rpc_matches_id_and_fails_pending_on_disconnect() {
    let (listener, cfg) = setup().await;
    let (bus, mut rx) = start(cfg);
    let (mut ws, _) = accept(&listener).await;
    write(&mut ws, success()).await;
    assert!(matches!(event(&mut rx).await, Event::Login(_)));
    let client = bus.clone();
    let calls = tokio::spawn(async move {
        tokio::join!(
            client.send(USER, vec![1], DeliveryMode::BestEffort),
            client.send(USER, vec![2], DeliveryMode::RouteRetry),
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
