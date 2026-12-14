//! Desktop audio capture, device recovery and Opus RTP delivery.

mod device;
mod ffmpeg;
#[cfg(target_os = "linux")]
#[path = "linux.rs"]
mod platform;
#[cfg(target_os = "macos")]
#[path = "macos.rs"]
mod platform;
#[cfg(windows)]
#[path = "win.rs"]
mod platform;
#[cfg(test)]
mod tests;

use anyhow::{anyhow, ensure, Context, Result};
use device::Switcher;
use opus::{Application, Bitrate, Channels, Encoder};
use speaker_config::AudioConfig;
use speaker_protocol::RtpPacketizer;
use std::{
    collections::VecDeque,
    path::PathBuf,
    sync::{mpsc, Arc, Mutex, OnceLock},
    thread,
    time::{Duration, Instant},
};
use tokio::sync::oneshot;

pub type OnRtp = Arc<dyn Fn(&[u8]) + Send + Sync>;
const RATE: u32 = 48000;

/// Dropping disconnects the worker. Call `stop` to wait for device restoration.
pub struct Capture {
    backend: &'static str,
    stop: Option<mpsc::Sender<()>>,
    done: Option<oneshot::Receiver<Result<()>>>,
    error: Arc<OnceLock<String>>,
}

impl Capture {
    pub fn active_backend(&self) -> &'static str {
        self.backend
    }
    pub fn error(&self) -> Option<String> {
        self.error.get().cloned()
    }
    pub async fn stop(&mut self) -> Result<()> {
        self.stop.take();
        if let Some(done) = &mut self.done {
            let result = done.await.context("audio worker terminated")?;
            self.done = None;
            result?;
        }
        Ok(())
    }
}

pub async fn outputs(cfg: &AudioConfig) -> Result<Vec<String>> {
    let cfg = cfg.clone();
    tokio::task::spawn_blocking(move || platform::devices(&cfg)?.outputs()).await?
}

pub async fn recover(state_dir: &str, cfg: &AudioConfig) -> Result<()> {
    let dir = PathBuf::from(state_dir);
    let cfg = cfg.clone();
    tokio::task::spawn_blocking(move || {
        device::restore(&platform::devices(&cfg)?, &dir, &cfg.device)
    })
    .await?
}

pub async fn start(cfg: &AudioConfig, state_dir: &str, on_rtp: OnRtp) -> Result<Capture> {
    let cfg = cfg.clone();
    let dir = PathBuf::from(state_dir);
    let (stop, stopped) = mpsc::channel();
    let (ready, started) = oneshot::channel();
    let (finish, done) = oneshot::channel();
    let error = Arc::new(OnceLock::new());
    let failure = error.clone();
    // Keep the native stream, its control interfaces and COM apartment on one thread.
    thread::Builder::new()
        .name("speaker-audio".into())
        .spawn(move || {
            let mut ready = Some(ready);
            let result = (|| {
                let mut pipeline = Pipeline::new(&cfg)?;
                let dev = platform::devices(&cfg)?;
                let run =
                    std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| -> Result<()> {
                        if cfg.switch_device {
                            device::switch(&dev, &dir, &cfg.device)?;
                        }
                        let (backend, mut source) = open(&cfg)?;
                        if ready.take().unwrap().send(Ok(backend)).is_err() {
                            return Ok(());
                        }
                        pipeline.run(source.as_mut(), stopped, on_rtp)
                    }))
                    .unwrap_or_else(|_| Err(anyhow!("audio worker panicked")));
                if cfg.switch_device {
                    if let Err(e) = device::restore(&dev, &dir, &cfg.device) {
                        let cleanup = format!("restore audio output: {e:#}");
                        return Err(match run {
                            Ok(()) => anyhow!(cleanup),
                            Err(cause) => cause.context(cleanup),
                        });
                    }
                }
                run
            })();
            if let Err(e) = &result {
                let _ = failure.set(format!("{e:#}"));
                if let Some(ready) = ready {
                    let _ = ready.send(Err(anyhow!("{e:#}")));
                }
            }
            let _ = finish.send(result);
        })?;
    let backend = started.await.context("audio worker failed to start")??;
    Ok(Capture {
        backend,
        stop: Some(stop),
        done: Some(done),
        error,
    })
}

trait Source {
    /// Nonblocking: suspended monitors must not stall the RTP clock.
    fn poll(&mut self, pcm: &mut Pcm) -> Result<()>;
}

fn open(cfg: &AudioConfig) -> Result<(&'static str, Box<dyn Source>)> {
    let name = cfg.backend.trim().to_ascii_lowercase();
    if name == "ffmpeg" {
        return Ok(("ffmpeg", ffmpeg::open(cfg)?));
    }
    let auto = matches!(name.as_str(), "auto" | "");
    ensure!(
        auto || platform::BACKENDS.contains(&name.as_str()),
        "unsupported audio backend {name}"
    );
    match platform::open(cfg) {
        Ok(source) => Ok((platform::BACKENDS[0], source)),
        Err(e) if auto => Ok((
            "ffmpeg",
            ffmpeg::open(cfg)
                .with_context(|| format!("native capture failed: {e:#}; ffmpeg fallback"))?,
        )),
        Err(e) => Err(e),
    }
}

// Limit latency after a scheduling stall. All producers submit complete stereo pairs.
#[derive(Default)]
struct Pcm(VecDeque<f32>);
impl Pcm {
    fn push(&mut self, samples: impl Iterator<Item = f32>) {
        self.0.extend(samples);
        let excess = self.0.len().saturating_sub(RATE as usize / 5); // 100ms stereo
        self.0.drain(..excess);
    }
    fn bytes(&mut self, data: &[u8]) {
        self.push(
            data.as_chunks::<4>()
                .0
                .iter()
                .copied()
                .map(f32::from_le_bytes),
        );
    }
    fn take(&mut self, dst: &mut [f32]) {
        let n = dst.len().min(self.0.len());
        for (v, sample) in dst.iter_mut().zip(self.0.drain(..n)) {
            *v = sample;
        }
        dst[n..].fill(0.0);
    }
}

#[derive(Clone, Default)]
struct Incoming(Arc<Mutex<Pcm>>);
impl Incoming {
    fn drain(&self, pcm: &mut Pcm) {
        pcm.push(self.0.lock().unwrap().0.drain(..));
    }
}

struct Pipeline {
    period: Duration,
    frame: Vec<f32>,
    encoder: Encoder,
    rtp: RtpPacketizer,
}
impl Pipeline {
    fn new(cfg: &AudioConfig) -> Result<Self> {
        let ms = cfg.frame_duration_ms;
        ensure!(
            matches!(ms, 5 | 10 | 20 | 40 | 60),
            "unsupported Opus frame duration {ms}ms"
        );
        let mut encoder = Encoder::new(RATE, Channels::Stereo, Application::Audio)?;
        encoder.set_bitrate(Bitrate::Bits(cfg.bitrate_bps()?))?;
        Ok(Self {
            period: Duration::from_millis(ms as u64),
            frame: vec![0.; ms * 48 * 2],
            encoder,
            rtp: RtpPacketizer::default(),
        })
    }
    fn packet(&mut self, pcm: &mut Pcm) -> Result<Vec<u8>> {
        pcm.take(&mut self.frame);
        let mut buf = [0; 4096];
        let n = self.encoder.encode_float(&self.frame, &mut buf)?;
        Ok(self.rtp.packet(&buf[..n], self.frame.len() / 2))
    }
    fn run(
        &mut self,
        source: &mut dyn Source,
        stopped: mpsc::Receiver<()>,
        on_rtp: OnRtp,
    ) -> Result<()> {
        let mut pcm = Pcm::default();
        let mut next = Instant::now() + self.period;
        loop {
            let wait = next
                .saturating_duration_since(Instant::now())
                .min(Duration::from_millis(4));
            if !matches!(
                stopped.recv_timeout(wait),
                Err(mpsc::RecvTimeoutError::Timeout)
            ) {
                return Ok(());
            }
            source.poll(&mut pcm)?;
            let now = Instant::now();
            if now >= next {
                on_rtp(&self.packet(&mut pcm)?);
                next += self.period;
                if next <= now {
                    next = now + self.period;
                }
            }
        }
    }
}
