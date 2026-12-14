//! Minimal client-v1alpha5 test server. Only the protobuf fields used by the
//! mock are declared here; the client runs the actual turntf realtime SDK.
use std::time::Duration;

use futures_util::{SinkExt, StreamExt};
use prost::Message;
use tokio::net::TcpListener;
use tokio::sync::mpsc::{self, Receiver, UnboundedReceiver, UnboundedSender};
use tokio::time::timeout;
use tokio_tungstenite::{
    accept_hdr_async,
    tungstenite::{handshake::server::Request, Message as Ws},
};
use turntf::realtime::{start, Bus, Config, Event, UserRef};
use turntf_port_forward::proto::{tunnel_envelope::Body, SessionRef, TunnelEnvelope};
use turntf_port_forward::{decode_packet_frame, encode_packet_frame, UdpRelay, PROTOCOL_VERSION};

pub const PEER: UserRef = UserRef {
    node_id: 4096,
    user_id: 1036,
};
const LIMIT: Duration = Duration::from_secs(4);

#[derive(Message)]
struct Client {
    #[prost(message, optional, tag = "2")]
    send: Option<SendRequest>,
}

#[derive(Message)]
struct SendRequest {
    #[prost(uint64, tag = "1")]
    id: u64,
    #[prost(message, optional, tag = "2")]
    target: Option<User>,
    #[prost(bytes, tag = "3")]
    body: Vec<u8>,
    #[prost(int32, tag = "4")]
    kind: i32,
    #[prost(int32, tag = "5")]
    mode: i32,
}

#[derive(Message, PartialEq)]
struct User {
    #[prost(int64, tag = "1")]
    node: i64,
    #[prost(int64, tag = "2")]
    user: i64,
}

fn peer() -> User {
    User {
        node: PEER.node_id,
        user: PEER.user_id,
    }
}

#[derive(Message)]
struct Server {
    #[prost(message, optional, tag = "1")]
    login: Option<Login>,
    #[prost(message, optional, tag = "3")]
    ack: Option<Ack>,
    #[prost(message, optional, tag = "6")]
    push: Option<Push>,
}

#[derive(Message)]
struct Login {
    #[prost(message, optional, tag = "1")]
    user: Option<User>,
    #[prost(string, tag = "2")]
    version: String,
    #[prost(message, optional, tag = "3")]
    session: Option<SessionRef>,
}

#[derive(Message)]
struct Ack {
    #[prost(uint64, tag = "1")]
    id: u64,
    #[prost(message, optional, tag = "3")]
    accepted: Option<()>,
}

#[derive(Message)]
struct Push {
    #[prost(message, optional, tag = "1")]
    packet: Option<Packet>,
}

#[derive(Message)]
struct Packet {
    #[prost(message, optional, tag = "5")]
    sender: Option<User>,
    #[prost(bytes, tag = "6")]
    body: Vec<u8>,
}

pub struct Mock {
    pub bus: Bus,
    events: Receiver<Event>,
    sent: UnboundedReceiver<TunnelEnvelope>,
    push: UnboundedSender<Server>,
}

impl Mock {
    pub async fn connect() -> (Self, UdpRelay) {
        Self::with_handshake(Duration::ZERO, true).await
    }

    pub async fn with_handshake(handshake: Duration, acknowledge: bool) -> (Self, UdpRelay) {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let (bus, mut events) = start(Config {
            base_urls: vec![format!("http://{}", listener.local_addr().unwrap())],
            login_name: "test".into(),
            password: "test".into(),
            request_timeout: LIMIT,
            ping_interval: Duration::from_secs(3600),
            ..Default::default()
        });
        let (tx, sent) = mpsc::unbounded_channel();
        let (push, mut rx) = mpsc::unbounded_channel();
        tokio::spawn(async move {
            let (socket, _) = listener.accept().await.unwrap();
            socket.set_nodelay(true).unwrap();
            let mut ws = accept_hdr_async(socket, |req: &Request, resp| {
                assert_eq!(req.uri().path(), "/ws/realtime");
                Ok(resp)
            })
            .await
            .unwrap();
            let login = ws.next().await.unwrap().unwrap().into_data();
            assert_eq!(login[0], 0x0a);
            let welcome = Server {
                login: Some(Login {
                    user: Some(User {
                        node: 4096,
                        user: 1025,
                    }),
                    version: "client-v1alpha5".into(),
                    session: Some(SessionRef {
                        serving_node_id: 4096,
                        session_id: "sess-1".into(),
                    }),
                }),
                ..Default::default()
            };
            ws.send(Ws::Binary(welcome.encode_to_vec().into()))
                .await
                .unwrap();
            loop {
                let response = tokio::select! {
                    Some(push) = rx.recv() => push,
                    item = ws.next() => {
                        let Some(Ok(Ws::Binary(bytes))) = item else { break };
                        let req = Client::decode(bytes).unwrap().send.unwrap();
                        assert_eq!(req.kind, 2); // transient
                        assert_eq!(req.target, Some(peer()));
                        let env = decode_packet_frame(&req.body).unwrap();
                        assert_eq!(env.association_id.len(), 16);
                        let data = matches!(env.body, Some(Body::Data(_)));
                        assert_eq!(req.mode, if data { 1 } else { 2 });
                        tx.send(env).unwrap();
                        if !acknowledge { continue; }
                        Server { ack: Some(Ack { id: req.id, accepted: Some(()) }), ..Default::default() }
                    }
                };
                ws.send(Ws::Binary(response.encode_to_vec().into()))
                    .await
                    .unwrap();
            }
        });
        let event = timeout(LIMIT, events.recv()).await.unwrap().unwrap();
        let Event::Login(login) = event else {
            panic!("login failed: {event:?}")
        };
        let mut relay = UdpRelay::new(bus.clone(), PEER, "audio".into(), handshake, Duration::ZERO);
        relay.login(Some(login.session));
        (
            Self {
                bus,
                events,
                sent,
                push,
            },
            relay,
        )
    }

    pub async fn next(&mut self) -> TunnelEnvelope {
        timeout(LIMIT, self.sent.recv()).await.unwrap().unwrap()
    }

    pub async fn reply(
        &mut self,
        relay: &mut UdpRelay,
        id: &[u8],
        body: Body,
    ) -> anyhow::Result<Option<Vec<u8>>> {
        let packet = Packet {
            sender: Some(peer()),
            body: frame(id, body),
        };
        self.push
            .send(Server {
                push: Some(Push {
                    packet: Some(packet),
                }),
                ..Default::default()
            })
            .unwrap();
        let event = timeout(LIMIT, self.events.recv()).await.unwrap().unwrap();
        let Event::Packet { sender, body } = event else {
            panic!("expected packet: {event:?}")
        };
        relay.receive(sender, &body).await
    }
}

pub fn frame(id: &[u8], body: Body) -> Vec<u8> {
    encode_packet_frame(TunnelEnvelope {
        protocol_version: PROTOCOL_VERSION.into(),
        association_id: id.to_vec(),
        source_session: None,
        body: Some(body),
    })
    .unwrap()
}
