use crate::{
    ipc::{Call, Operation, Server},
    modules::{ContextData, Message, Module},
};
use anyhow::{bail, Context, Result};
use chrono::Utc;
use serde::Deserialize;
use serde_json::{json, Value};
use speaker_config::Config;
use speaker_routing::network_fingerprint;
use std::{collections::VecDeque, sync::Arc, time::Duration};
use tokio::{sync::mpsc, time};
use turntf::realtime::{self, Event, UserRef};
use turntf_port_forward::PACKET_MAGIC;

pub fn settings(cfg: &Config) -> realtime::Config {
    let c = &cfg.turntf.credentials;
    realtime::Config {
        base_urls: cfg.turntf.base_url.clone(),
        login_name: c.login_name.trim().into(),
        node_id: c.node_id,
        user_id: c.user_id,
        password: c.password.value.clone(),
        request_timeout: cfg.turntf.request_timeout,
        ping_interval: cfg.turntf.ping_interval,
    }
}

#[derive(Default)]
struct LogRing(VecDeque<Value>);
impl LogRing {
    fn add(&mut self, message: impl AsRef<str>) {
        let message = message.as_ref();
        let now = Utc::now();
        eprintln!("{now} {message}");
        if self.0.len() == 250 {
            self.0.pop_front();
        }
        self.0.push_back(json!({"timestamp":now,"message":message}));
    }
}

fn destination(
    peer: UserRef,
    sender: UserRef,
    body: Vec<u8>,
    transient: bool,
) -> Option<(&'static str, Message)> {
    if peer != sender {
        return None;
    }
    if body.starts_with(&PACKET_MAGIC) {
        return Some(("audio", Message::Packet(body)));
    }
    #[derive(Deserialize)]
    struct Header {
        r#type: String,
    }
    match serde_json::from_slice::<Header>(&body)
        .ok()?
        .r#type
        .as_str()
    {
        "audio_lan_info" => Some(("audio", Message::Packet(body))),
        "turntf_p2p_answer" if transient && body.len() <= 16 * 1024 => {
            Some(("audio", Message::Answer(sender, body)))
        }
        "audio_media_command" => Some(("media", Message::Packet(body))),
        _ => None,
    }
}

async fn shutdown_signal() -> Result<()> {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{signal, SignalKind};
        let mut term = signal(SignalKind::terminate())?;
        tokio::select! { _=term.recv()=>{}, r=tokio::signal::ctrl_c()=>r? }
    }
    #[cfg(windows)]
    tokio::signal::ctrl_c().await?;
    Ok(())
}

pub async fn run(cfg: Config, path: String) -> Result<()> {
    let mut server = Server::start(&cfg.daemon)?;
    let mut logs = LogRing::default();
    logs.add("starting turntf-speaker");
    let start = Utc::now();
    let (requests, mut calls) = mpsc::channel::<Call>(32);
    let (log_tx, mut log_rx) = mpsc::channel(64);
    let user = cfg.peer.server_user;
    let peer = UserRef {
        node_id: user.node_id,
        user_id: user.user_id,
    };
    let cfg = Arc::new(cfg);
    let (bus, mut events) = realtime::start(settings(&cfg));
    let context = Arc::new(ContextData {
        cfg: cfg.clone(),
        bus: bus.clone(),
        peer,
        logs: log_tx,
    });
    let mut modules = [
        Module::new(
            "audio",
            "System Audio Stream",
            "Opus RTP over LAN or turntf",
        ),
        Module::new("media", "Media Control", "Now playing and remote control"),
    ];
    let dispatch = |modules: &[Module], sender, body, transient| {
        if let Some((id, message)) = destination(peer, sender, body, transient) {
            if let Some(module) = modules.iter().find(|m| m.id == id) {
                module.post(message);
            }
        }
    };
    let mut shutdown = None;
    let mut session = None;
    let mut logins = 0u64;
    let mut connection = json!({"connected":false,"base_url":cfg.turntf.base_url.first(),"base_urls":cfg.turntf.base_url,"login_count":0,
        "peer_node_id":peer.node_id,"peer_user_id":peer.user_id,"peer_rule":cfg.peer.remote_rule});
    let mut fp = network_fingerprint().ok();
    let mut check = time::interval(Duration::from_secs(1));
    let signal = shutdown_signal();
    tokio::pin!(signal);
    let mut result:Result<()>=async {
        // Register signal handlers before the first output device change.
        tokio::select! {biased; r=&mut signal=>return r,_=std::future::ready(())=>{}}
        speaker_audio::recover(&cfg.daemon.state_dir,&cfg.audio).await?;
        for (module,enabled) in modules.iter_mut().zip([cfg.audio.enabled,cfg.media.enabled]) {
            if enabled {module.start(context.clone(),None).await.with_context(||format!("start {}",module.id))?;}
        }
        logs.add("daemon ready");
        loop {
            tokio::select! {
                r=&mut signal=>return r,
                r=server.accept(requests.clone())=>r?,
                Some(message)=log_rx.recv()=>logs.add(message),
                _=check.tick()=>{
                    for module in &modules {module.check()?;}
                    if let Ok(new_fp)=network_fingerprint(){
                        if fp.as_ref()!=Some(&new_fp){
                            logs.add("network changed; refreshing routes and reconnecting");
                            fp=Some(new_fp);
                            bus.reconnect();
                            for m in &modules {m.post(Message::NetworkChange);}
                        }
                    }
                }
                event=events.recv()=>match event.context("turntf supervisor stopped")? {
                    Event::Fatal(e)=>bail!("turntf: {e}"),
                    Event::Login(login)=>{
                        logins+=1;
                        logs.add(format!("turntf connected: {}",login.base_url));
                        connection["connected"]=json!(true);connection["login_count"]=json!(logins);
                        connection["base_url"]=json!(login.base_url);connection["session_id"]=json!(login.session.session_id);
                        connection["serving_node_id"]=json!(login.session.serving_node_id);connection["last_error"]=json!("");
                        session=Some(login.session);
                        for m in &modules {m.session(session.clone()).await;}
                    }
                    Event::Disconnected(e)=>{
                        logs.add(format!("turntf: {e}"));
                        connection["connected"]=json!(false);connection["last_error"]=json!(e);
                        session=None;
                        for m in &modules {m.session(None).await;}
                    }
                    Event::Packet{sender,body}=>dispatch(&modules,sender,body,true),
                    Event::Message{sender,body}=>dispatch(&modules,sender,body,false),
                },
                Some(Call{op,response})=calls.recv()=>{
                    let value=match op {
                        Operation::Status(include)=>{
                            let mut status=json!({"running":true,"pid":std::process::id(),"started_at":start,
                                "uptime_sec":(Utc::now()-start).num_seconds(),"config_path":path,"socket_path":cfg.daemon.socket_path,
                                "turntf":connection,"modules":modules.iter().map(Module::snapshot).collect::<Vec<_>>()});
                            if include {status["logs"]=json!(logs.0);}
                            Ok(status)
                        }
                        Operation::Logs=>Ok(json!({"logs":logs.0})),
                        Operation::Shutdown=>{shutdown=Some(response);return Ok(());}
                        Operation::Module{id,op,params}=>{
                            logs.add(format!("module {id} {op}"));
                            match modules.iter_mut().find(|m|m.id==id) {
                                None=>Err(anyhow::anyhow!("unknown module {id}")),
                                Some(m) if op=="action"=>{m.action(params,response);continue;}
                                Some(m)=>{
                                    let res=if op=="enable" {m.start(context.clone(),session.clone()).await}else{m.stop().await};
                                    if let Err(e)=&res {logs.add(format!("{id}: {e}"));}
                                    res.map(|_|json!({"ok":true}))
                                }
                            }
                        }
                    };
                    let _=response.send(value);
                }
            }
        }
    }.await;
    drop(calls);
    for module in modules.iter_mut().rev() {
        if let Err(e) = module.stop().await {
            logs.add(format!("stop {}: {e}", module.id));
            result = Err(e);
        }
    }
    drop(events);
    bus.close().await;
    if let Some(reply) = shutdown {
        let _ = reply.send(
            result
                .as_ref()
                .map(|_| json!({"ok":true}))
                .map_err(|e| anyhow::anyhow!("{e}")),
        );
    }
    server.drain().await;
    logs.add("daemon stopped");
    result
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn only_the_configured_peer_can_control_modules() {
        let peer = UserRef {
            node_id: 2,
            user_id: 3,
        };
        for body in [
            br#"{"type":"audio_media_command"}"#.as_slice(),
            br#"{"type":"audio_lan_info"}"#,
            br#"{"type":"turntf_p2p_answer"}"#,
            &PACKET_MAGIC,
        ] {
            assert!(destination(peer, peer, body.to_vec(), true).is_some());
            assert!(
                destination(peer, UserRef { user_id: 4, ..peer }, body.to_vec(), true).is_none()
            );
            assert!(
                destination(peer, UserRef { node_id: 4, ..peer }, body.to_vec(), true).is_none()
            );
        }
        assert!(destination(
            peer,
            peer,
            br#"{"type":"turntf_p2p_answer"}"#.to_vec(),
            false
        )
        .is_none());
    }
}
