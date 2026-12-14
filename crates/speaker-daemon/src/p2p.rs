//! Speaker initiates ICE over transient turntf packets. Never log signal bodies:
//! they carry short-lived ICE credentials and the peer's certificate pin.
use crate::modules::ContextData;
use speaker_routing::{RouteMode, Router};
use std::{future::Future, sync::Arc, time::Duration};
use tokio::{
    sync::mpsc,
    task::JoinSet,
    time::{timeout, Instant},
};
use turntf::realtime::{DeliveryMode, SessionRef, UserRef};
use turntf_p2p::{Config, Offer, Session};

type Answer = (UserRef, Vec<u8>);
const RETRY: Duration = Duration::from_secs(30);

fn encrypted(base: &str) -> bool {
    url::Url::parse(base).is_ok_and(|u| matches!(u.scheme(), "https" | "wss"))
}

async fn negotiate<F: Future<Output = bool>>(
    config: Config,
    peer: UserRef,
    send: impl FnOnce(Vec<u8>) -> F,
    mut answers: mpsc::Receiver<Answer>,
) -> Option<Session> {
    let offer = Offer::gather(config, (peer.node_id, peer.user_id))
        .await
        .ok()?;
    timeout(Duration::from_secs(15), async {
        if !send(offer.body().to_vec()).await {
            return None;
        }
        while let Some((sender, body)) = answers.recv().await {
            let sender = (sender.node_id, sender.user_id);
            if offer.matches(sender, &body) {
                return offer.connect(sender, &body).await.ok();
            }
        }
        None
    })
    .await
    .ok()
    .flatten()
}

/// At most one job: negotiate an authenticated path, then watch its lifetime.
/// Replacing the set cancels the job and also discards already completed results.
pub struct P2p {
    login: Option<SessionRef>,
    answers: Option<mpsc::Sender<Answer>>,
    jobs: JoinSet<Option<Session>>,
    retry_at: Instant,
}

impl P2p {
    pub fn new() -> Self {
        Self {
            login: None,
            answers: None,
            jobs: JoinSet::new(),
            retry_at: Instant::now(),
        }
    }

    pub fn reset(&mut self, router: &mut Router, session: Option<SessionRef>) {
        router.clear_p2p("signaling session changed");
        self.cancel();
        self.login = session;
        // Give the initial LAN discovery and probes a head start.
        self.retry_at = Instant::now() + Duration::from_secs(1);
    }

    pub fn cancel(&mut self) {
        self.answers = None;
        self.jobs = JoinSet::new();
    }

    pub fn answer(&self, sender: UserRef, body: Vec<u8>) {
        if let Some(tx) = &self.answers {
            let _ = tx.try_send((sender, body));
        }
    }

    pub fn tick(&mut self, ctx: &ContextData, router: &mut Router) -> &'static str {
        if !ctx.cfg.p2p.enabled {
            return "disabled";
        }
        if !router.allows_p2p() {
            if !self.jobs.is_empty() {
                self.cancel();
            }
            return if router.p2p_too_large() {
                "oversized"
            } else {
                "standby"
            };
        }
        let Some(login) = ctx
            .bus
            .current_login()
            .filter(|l| Some(&l.session) == self.login.as_ref())
        else {
            self.reset(router, None);
            return "offline";
        };
        if !encrypted(&login.base_url) {
            return "requires_wss";
        }

        if let Some(result) = self.jobs.try_join_next() {
            self.answers = None;
            if let Ok(Some(path)) = result {
                let path = Arc::new(path);
                if router.activate_p2p(path.clone()) {
                    self.jobs.spawn(async move {
                        path.closed().await;
                        None
                    });
                    return "connected";
                }
            }
            router.clear_p2p("QUIC disconnected");
            self.retry_at = Instant::now() + RETRY;
        }
        if router.mode() == RouteMode::P2p {
            return "connected";
        }
        if self.answers.is_some() {
            return "negotiating";
        }
        // A failed send already removed the path while its close watcher was pending.
        if !self.jobs.is_empty() {
            self.cancel();
            self.retry_at = Instant::now() + RETRY;
        }
        if Instant::now() < self.retry_at {
            return "waiting";
        }
        let config = Config {
            stun: ctx.cfg.p2p.stun.clone(),
            ..Config::default()
        };
        let (tx, rx) = mpsc::channel(4);
        self.answers = Some(tx);
        let (bus, peer) = (ctx.bus.clone(), ctx.peer);
        self.jobs.spawn(negotiate(
            config,
            peer,
            move |offer| async move {
                bus.send_on(&login.session, peer, offer, DeliveryMode::RouteRetry)
                    .await
                    .is_ok()
            },
            rx,
        ));
        "negotiating"
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::sync::oneshot;
    use turntf_p2p::MAX_DATAGRAM;

    const PHONE: UserRef = UserRef {
        node_id: 1,
        user_id: 2,
    };

    fn local() -> Config {
        Config {
            allow_loopback: true,
            ..Default::default()
        }
    }

    #[test]
    fn requires_encrypted_signaling() {
        assert!(encrypted("https://example.org"));
        assert!(encrypted("wss://example.org/path"));
        for addr in ["ws://example.org", "http://example.org/https://", "invalid"] {
            assert!(!encrypted(addr));
        }
    }

    #[tokio::test]
    async fn authenticated_datagrams_and_route_fallbacks() {
        let (offer_tx, offer_rx) = oneshot::channel::<Vec<u8>>();
        let (answers, rx) = mpsc::channel(4);
        let pc = negotiate(
            local(),
            PHONE,
            |offer| async move { offer_tx.send(offer).is_ok() },
            rx,
        );
        let phone = async {
            let body = offer_rx.await.unwrap();
            local()
                .accept((1, 1), (1, 1), &body, |answer| async move {
                    answers.send((PHONE, b"malformed".to_vec())).await.unwrap();
                    answers
                        .send((
                            UserRef {
                                node_id: 2,
                                ..PHONE
                            },
                            answer.clone(),
                        ))
                        .await
                        .unwrap();
                    answers.send((PHONE, answer)).await.unwrap();
                    Ok(())
                })
                .await
                .unwrap()
        };
        let (pc, phone) = tokio::join!(pc, phone);
        let pc = Arc::new(pc.unwrap());
        let (tx, mut relay) = mpsc::channel(8);
        let mut router = Router::new(Default::default(), "relay".into(), tx);
        let encoder = router.forwarder();
        assert!(router.activate_p2p(pc.clone()));
        assert_eq!(router.snapshot()["mode"], "P2P");
        assert!(router.snapshot()["last_rtt_ms"].is_number());
        let mut rtp = vec![0x42; MAX_DATAGRAM];
        rtp[..4].copy_from_slice(&[0x80, 96, 0, 1]);
        encoder.forward(&rtp);
        assert_eq!(
            timeout(Duration::from_secs(2), phone.recv())
                .await
                .unwrap()
                .unwrap(),
            rtp
        );
        assert!(relay.try_recv().is_err());
        assert_eq!(router.snapshot()["p2p_packets"], 1);

        router.set_override("force_relay").unwrap();
        assert!(!router.activate_p2p(pc.clone()));
        encoder.forward(&rtp);
        assert_eq!(relay.try_recv().unwrap(), rtp);
        router.set_override("auto").unwrap();
        assert!(router.activate_p2p(pc.clone()));
        let lan = "127.0.0.1".parse().unwrap();
        router.update(&[lan], 5000, 5002);
        for _ in 0..2 {
            router.evaluate(vec![(lan, Ok(Duration::from_millis(1)))]);
        }
        assert_eq!(router.mode(), RouteMode::Direct);
        assert_eq!(router.snapshot()["last_transition"]["from"], "P2P");
        assert!(!router.activate_p2p(pc.clone()));
        router.update(&[], 5000, 5002);
        assert_eq!(router.mode(), RouteMode::Relay);
        assert!(router.activate_p2p(pc.clone()));
        let oversized = vec![7; MAX_DATAGRAM + 1];
        encoder.forward(&oversized);
        assert_eq!(relay.try_recv().unwrap(), oversized);
        assert_eq!(router.mode(), RouteMode::P2p);
        encoder.forward(&rtp);
        for _ in 0..3 {
            encoder.forward(&oversized);
            assert_eq!(relay.try_recv().unwrap(), oversized);
        }
        router.check_writes();
        assert!(router.p2p_too_large());
        assert_eq!(router.mode(), RouteMode::Relay);
        assert!(!router.activate_p2p(pc));
    }

    #[tokio::test]
    async fn reset_cancels_in_progress_offer() {
        let (tx, mut relay) = mpsc::channel(1);
        let mut router = Router::new(Default::default(), "relay".into(), tx);
        let mut p2p = P2p::new();
        let (sent, offer) = oneshot::channel();
        let (answers, rx) = mpsc::channel(4);
        p2p.answers = Some(answers.clone());
        p2p.jobs.spawn(negotiate(
            local(),
            PHONE,
            move |_| async move { sent.send(()).is_ok() },
            rx,
        ));
        timeout(Duration::from_secs(5), offer)
            .await
            .unwrap()
            .unwrap();
        router.forwarder().forward(b"during handshake");
        assert_eq!(relay.try_recv().unwrap(), b"during handshake");
        p2p.reset(&mut router, None);
        timeout(Duration::from_secs(1), answers.closed())
            .await
            .unwrap();
        assert!(p2p.jobs.is_empty());
        assert_eq!(router.mode(), RouteMode::Relay);
    }
}
