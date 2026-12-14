use anyhow::{bail, Context, Result};
use chrono::Utc;
use serde_json::{json, Value};
use speaker_config::Config;
use speaker_protocol::{discover, LanInfo, MediaCommand, MediaState};
use speaker_routing::Router;
use std::{sync::Arc, time::Duration};
use tokio::{
    net::UdpSocket,
    sync::{mpsc, oneshot, watch},
    task::{JoinHandle, JoinSet},
    time::{self, timeout, Instant},
};
use turntf::realtime::{Bus, DeliveryMode, SessionRef, UserRef};
use turntf_port_forward::{UdpRelay, PACKET_MAGIC};

pub enum Message {
    Session(Option<SessionRef>),
    Packet(Vec<u8>),
    Answer(UserRef, Vec<u8>),
    NetworkChange,
    Action(Value, oneshot::Sender<Result<Value>>),
}

pub struct ContextData {
    pub cfg: Arc<Config>,
    pub bus: Bus,
    pub peer: UserRef,
    pub logs: mpsc::Sender<String>,
}

pub struct Module {
    pub id: &'static str,
    tx: Option<mpsc::Sender<Message>>,
    snapshot: watch::Receiver<Value>,
    status: watch::Sender<Value>,
    task: Option<JoinHandle<()>>,
    capture: Option<speaker_audio::Capture>,
}

impl Module {
    pub fn new(id: &'static str, name: &str, description: &str) -> Self {
        let (status, snapshot) = watch::channel(
            json!({"id":id,"display_name":name,"description":description,
            "state":"stopped","enabled":false,"updated_at":Utc::now(),"summary":"stopped","actions":[]}),
        );
        Self {
            id,
            tx: None,
            status,
            snapshot,
            task: None,
            capture: None,
        }
    }

    pub fn snapshot(&self) -> Value {
        self.snapshot.borrow().clone()
    }

    pub fn check(&self) -> Result<()> {
        if let Some(e) = self.capture.as_ref().and_then(|c| c.error()) {
            bail!("capture stopped: {e}");
        }
        if self.task.as_ref().is_some_and(|j| j.is_finished()) {
            bail!("{} worker stopped", self.id);
        }
        Ok(())
    }

    pub fn post(&self, msg: Message) {
        if let Some(tx) = &self.tx {
            let _ = tx.try_send(msg);
        }
    }

    pub async fn session(&self, login: Option<SessionRef>) {
        if let Some(tx) = &self.tx {
            let _ = tx.send(Message::Session(login)).await;
        }
    }

    pub fn action(&self, params: Value, response: oneshot::Sender<Result<Value>>) {
        if let Some(tx) = &self.tx {
            if let Err(err) = tx.try_send(Message::Action(params, response)) {
                if let Message::Action(_, reply) = err.into_inner() {
                    let _ = reply.send(Err(anyhow::anyhow!("module busy")));
                }
            }
        } else {
            let _ = response.send(Err(anyhow::anyhow!("module disabled")));
        }
    }

    pub async fn start(&mut self, ctx: Arc<ContextData>, login: Option<SessionRef>) -> Result<()> {
        if self.tx.is_some() {
            return Ok(());
        }
        let cfg = &ctx.cfg;
        let (tx, rx) = mpsc::channel(64);
        let status = self.status.clone();
        let worker = if self.id == "audio" {
            let (packets, queue) = mpsc::channel(32);
            let label = format!(
                "{}:{}/{}",
                ctx.peer.node_id, ctx.peer.user_id, cfg.peer.remote_rule
            );
            let router = Router::new(cfg.probe.clone(), label, packets);
            let f = router.forwarder();
            let local = UdpSocket::bind(("127.0.0.1", cfg.audio.relay_udp_port)).await?;
            let capture = speaker_audio::start(
                &cfg.audio,
                &cfg.daemon.state_dir,
                Arc::new(move |bytes| f.forward(bytes)),
            )
            .await?;
            let backend = capture.active_backend();
            self.capture = Some(capture);
            tokio::spawn(audio(
                ctx,
                rx,
                status,
                Audio {
                    router,
                    local,
                    queue,
                    backend,
                },
            ))
        } else {
            let provider = speaker_media::open(&cfg.media).await?;
            tokio::spawn(media(ctx, rx, status, provider))
        };
        self.tx = Some(tx);
        self.task = Some(worker);
        self.status.send_modify(|v| {
            v["enabled"] = json!(true);
            v["state"] = json!("running");
            v["updated_at"] = json!(Utc::now());
        });
        self.session(login).await;
        Ok(())
    }

    pub async fn stop(&mut self) -> Result<()> {
        self.tx = None;
        let result = if let Some(mut capture) = self.capture.take() {
            capture.stop().await
        } else {
            Ok(())
        };
        if let Some(mut worker) = self.task.take() {
            if timeout(Duration::from_secs(2), &mut worker).await.is_err() {
                worker.abort();
            }
        }
        self.status.send_modify(|v| {
            v["enabled"] = json!(false);
            v["state"] = json!("stopped");
            v["summary"] = json!("stopped");
            v["updated_at"] = json!(Utc::now());
            v["actions"] = json!([]);
            v.as_object_mut().unwrap().remove("details");
            if let Err(e) = &result {
                v["state"] = json!("error");
                v["last_error"] = json!(e.to_string());
            }
        });
        result
    }
}

struct Audio {
    router: Router,
    local: UdpSocket,
    queue: mpsc::Receiver<Vec<u8>>,
    backend: &'static str,
}

async fn audio(
    ctx: Arc<ContextData>,
    mut rx: mpsc::Receiver<Message>,
    status: watch::Sender<Value>,
    args: Audio,
) {
    let Audio {
        mut router,
        local,
        mut queue,
        backend,
    } = args;
    let cfg = &ctx.cfg;
    let peer = &cfg.peer;
    let mut relay = UdpRelay::new(
        ctx.bus.clone(),
        ctx.peer,
        peer.remote_rule.clone(),
        peer.handshake_timeout,
        peer.udp_idle_timeout,
    );
    let mut tick = time::interval(Duration::from_millis(100));
    tick.set_missed_tick_behavior(time::MissedTickBehavior::Skip);
    let mut probe = JoinSet::new();
    let mut discover_jobs = JoinSet::new();
    let mut next_probe = Instant::now();
    let mut next_discover = Instant::now();
    let mut online = false;
    let mut last_source = None;
    let mut p2p = crate::p2p::P2p::new();
    let mut buf = vec![0; 65535];
    let mut last_error = String::new();
    let mut transitions = 0;
    let saved = std::fs::read_to_string(
        std::path::Path::new(&cfg.daemon.state_dir).join("saved-audio-device.txt"),
    )
    .unwrap_or_default();
    loop {
        let result: Result<()> = tokio::select! {
            msg=rx.recv()=>match msg {
                None=>break,
                Some(Message::Answer(sender,body))=>{p2p.answer(sender,body);Ok(())}
                Some(Message::Session(session))=>{
                    p2p.reset(&mut router,session.clone());
                    online=session.is_some(); relay.login(session); next_discover=Instant::now(); Ok(())
                }
                Some(Message::NetworkChange)=>{
                    p2p.reset(&mut router,None);
                    router.refresh();probe.abort_all();next_probe=Instant::now();next_discover=Instant::now();Ok(())
                }
                Some(Message::Packet(bytes)) if bytes.starts_with(&PACKET_MAGIC)=>{
                    match relay.receive(ctx.peer,&bytes).await {
                        Ok(Some(data)) if last_source.is_some()=>local.send_to(&data,last_source.unwrap()).await.map(|_|()).map_err(Into::into),
                        Err(e)=>Err(e),_=>Ok(())
                    }
                }
                Some(Message::Packet(bytes))=>{
                    if let Ok(info)=LanInfo::parse_with_ports(&bytes,cfg.probe.default_audio_port,cfg.probe.default_probe_port){
                        router.update(&info.lan_ips,info.audio_udp_port,info.probe_udp_port);
                        probe.abort_all();next_probe=Instant::now();relay.refresh().await
                    } else {Ok(())}
                }
                Some(Message::Action(req,reply))=>{
                    let res=match req["action"].as_str(){
                        Some("set_route_mode")=>router.set_override(req["params"]["mode"].as_str().unwrap_or_default()),
                        Some("discover_lan")=>{next_probe=Instant::now();next_discover=Instant::now();Ok(())},
                        _=>Err(anyhow::anyhow!("unknown audio action")),
                    };
                    if !router.allows_p2p(){p2p.cancel();}
                    let _=reply.send(res.map(|_|json!({"ok":true,"result":router.snapshot()})));Ok(())
                }
            },
            Some(packet)=queue.recv()=>{if online {relay.send(packet).await}else{Ok(())}},
            result=local.recv_from(&mut buf)=>match result {
                Ok((len,source))=>{last_source=Some(source);relay.send(buf[..len].to_vec()).await},
                Err(e)=>Err(e.into()),
            },
            Some(round)=probe.join_next()=>{
                if let Ok(outcomes)=round {router.evaluate(outcomes);next_probe=Instant::now()+router.next_delay();} Ok(())
            },
            Some(result)=discover_jobs.join_next()=>result.unwrap_or_else(|e|Err(e.into())),
            _=tick.tick()=>{
                router.check_writes();
                let now=Instant::now();
                if now>=next_probe && probe.is_empty() {probe.spawn(router.round(false));}
                let p2p_state=p2p.tick(&ctx,&mut router);
                let mut rs=router.snapshot();
                rs["p2p_state"]=json!(p2p_state);
                if rs["transitions"]!=transitions {
                    transitions=rs["transitions"].as_u64().unwrap_or_default();next_discover=now;
                    let _=ctx.logs.try_send(format!("route: {}",rs["last_transition"]));
                }
                if online && now>=next_discover && discover_jobs.is_empty(){
                    let bus=ctx.bus.clone();let target=ctx.peer;let bytes=discover(&router.source_ip());
                    discover_jobs.spawn(async move{bus.send(target,bytes,DeliveryMode::RouteRetry).await});
                    next_discover=now+Duration::from_secs(if rs["mode"]=="DIRECT" {30}else{5});
                }
                let mut details=json!({"backend":backend,"router":rs,"bitrate":cfg.audio.bitrate,"virtual_device":cfg.audio.device,
                    "device_active":cfg.audio.switch_device,"previous_device":saved.trim(),"frame_duration_ms":cfg.audio.frame_duration_ms,
                    "buffer_frames":cfg.audio.buffer_frames,"local_rtp_port":cfg.audio.local_rtp_port,"local_rtcp_port":cfg.audio.local_rtcp_port,
                    "relay_listen":local.local_addr().ok()});
                details.as_object_mut().unwrap().extend(relay.stats().as_object().unwrap().clone());
                status.send_modify(|v|{
                    v["summary"]=json!(format!("{} • {}",rs["mode"].as_str().unwrap_or_default(),rs["target"].as_str().unwrap_or_default()));
                    v["actions"]=json!([{"id":"set_route_mode","label":"Route Mode","kind":"choice","param":"mode","options":["auto","force_direct","force_relay"],"current":rs["override"]},
                        {"id":"discover_lan","label":"Refresh LAN & Probe","kind":"button"}]);
                    v["details"]=details;v["updated_at"]=json!(Utc::now());v["last_error"]=json!(last_error);
                });
                relay.tick().await
            }
        };
        if let Err(e) = result {
            if online && e.to_string() != last_error {
                last_error = e.to_string();
                let _ = ctx.logs.try_send(format!("audio: {e}"));
            }
        }
    }
    p2p.cancel();
    router.clear_p2p("audio stopped");
    relay.close().await;
}

fn local_command(req: &Value) -> Result<MediaCommand> {
    let cmd = json!({"type":"audio_media_command","command":req["action"],"position_ms":req["params"]["position_ms"].as_i64().unwrap_or(0)});
    MediaCommand::parse(&serde_json::to_vec(&cmd)?)
}

async fn media(
    ctx: Arc<ContextData>,
    mut rx: mpsc::Receiver<Message>,
    status: watch::Sender<Value>,
    mut provider: Box<dyn speaker_media::MediaProvider>,
) {
    let mut tick = time::interval(ctx.cfg.media.poll_interval);
    tick.set_missed_tick_behavior(time::MissedTickBehavior::Skip);
    let (mut sent, mut received, mut rejected, mut executed) = (0u64, 0u64, 0u64, 0u64);
    let mut online = false;
    let mut previous: Option<MediaState> = None;
    loop {
        let mut force = false;
        let mut reply = None;
        let command = tokio::select! {
            _=tick.tick()=>None,
            _=provider.changed()=>None,
            msg=rx.recv()=>match msg {
                None=>break,
                Some(Message::Session(login))=>{online=login.is_some();force=true;previous=None;None},
                Some(Message::NetworkChange | Message::Answer(..))=>continue,
                Some(Message::Packet(bytes))=>{received+=1; Some(MediaCommand::parse(&bytes))},
                Some(Message::Action(req,response))=>{reply=Some(response);Some(local_command(&req))},
            }
        };
        let result:Result<()>=async {
            if let Some(cmd)=command {
                let cmd=cmd?;
                if cmd.command!="sync" {
                    timeout(Duration::from_secs(4),provider.command(&cmd)).await.context("media command timeout")??;
                    executed+=1;
                }
                force=true;
            }
            let mut st=timeout(Duration::from_secs(6),provider.state()).await.context("media state timeout")??;
            let mut error=String::new();
            if online && (force || st.should_publish(previous.as_ref())) {
                if !force && previous.as_ref().is_some_and(|p| p.artwork_hash==st.artwork_hash) {
                    st.artwork_data.clear();st.artwork_mime_type.clear();
                }
                match ctx.bus.send(ctx.peer,serde_json::to_vec(&st)?,DeliveryMode::RouteRetry).await {
                    Ok(())=>{sent+=1;previous=Some(st.clone());},Err(e)=>error=e.to_string(),
                }
            }
            st.artwork_data.clear();st.artwork_mime_type.clear();
            status.send_modify(|v|{
                v["summary"]=json!(format!("{} {}",st.playback_state,st.title));v["updated_at"]=json!(Utc::now());
                v["last_error"]=json!(error);
                v["details"]=json!({"backend":ctx.cfg.media.backend,"active_backend":provider.backend(),"state":st,
                    "media_control_available":provider.backend()=="media-control","states_sent":sent,"commands_received":received,"commands_executed":executed,"commands_rejected":rejected});
                v["actions"]=json!([{"id":"previous","label":"Previous","kind":"button"},
                    {"id":"play_pause","label":if st.playback_state=="playing"{"Pause"}else{"Play"},"kind":"button"},
                    {"id":"next","label":"Next","kind":"button"}]);
            });
            Ok(())
        }.await;
        if let Err(e) = &result {
            rejected += 1;
            status.send_modify(|v| v["last_error"] = json!(e.to_string()));
            let _ = ctx.logs.try_send(format!("media: {e}"));
        }
        if let Some(reply) = reply {
            let _ = reply.send(result.map(|_| json!({"ok":true,"result":{"ok":true}})));
        }
    }
}
