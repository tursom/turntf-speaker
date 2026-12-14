use super::{device::command, AudioConfig, Incoming, Pcm, Source, Switcher, RATE};
use anyhow::{Context, Result};
use cpal::{
    traits::{DeviceTrait, HostTrait, StreamTrait},
    BufferSize, SampleRate, StreamConfig,
};
use std::{
    path::Path,
    sync::{Arc, OnceLock},
};

pub const BACKENDS: &[&str] = &["coreaudio"];
pub struct Mac(String);

pub fn devices(cfg: &AudioConfig) -> Result<Mac> {
    let mut bin = cfg.switch_audio_source_path.trim();
    if bin.is_empty() {
        bin = [
            "/opt/homebrew/bin/SwitchAudioSource",
            "/usr/local/bin/SwitchAudioSource",
        ]
        .into_iter()
        .find(|p| Path::new(p).is_file())
        .unwrap_or("SwitchAudioSource");
    }
    Ok(Mac(bin.into()))
}
impl Switcher for Mac {
    fn current(&self) -> Result<String> {
        command(&self.0, &["-c", "-t", "output"])
    }
    fn outputs(&self) -> Result<Vec<String>> {
        Ok(command(&self.0, &["-a", "-t", "output"])?
            .lines()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .collect())
    }
    fn set(&self, name: &str) -> Result<()> {
        command(&self.0, &["-t", "output", "-s", name])?;
        Ok(())
    }
}

struct CoreAudio {
    _stream: cpal::Stream,
    incoming: Incoming,
    error: Arc<OnceLock<String>>,
}
impl Source for CoreAudio {
    fn poll(&mut self, pcm: &mut Pcm) -> Result<()> {
        if let Some(e) = self.error.get() {
            anyhow::bail!("CoreAudio stream: {e}");
        }
        self.incoming.drain(pcm);
        Ok(())
    }
}

pub fn open(cfg: &AudioConfig) -> Result<Box<dyn Source>> {
    let device = cpal::default_host()
        .input_devices()?
        .find(|d| d.name().ok().as_ref() == Some(&cfg.device))
        .with_context(|| format!("CoreAudio input not found: {}", cfg.device))?;
    let incoming = Incoming::default();
    let error = Arc::new(OnceLock::new());
    let build = |buffer_size| {
        let sender = incoming.clone();
        let failed = error.clone();
        let config = StreamConfig {
            channels: 2,
            sample_rate: SampleRate(RATE),
            buffer_size,
        };
        device.build_input_stream(
            &config,
            move |data: &[f32], _| {
                sender.0.lock().unwrap().push(data.iter().copied());
            },
            move |e| {
                let _ = failed.set(e.to_string());
            },
            None,
        )
    };
    let stream = if cfg.buffer_frames == 0 {
        build(BufferSize::Default)?
    } else {
        build(BufferSize::Fixed(cfg.buffer_frames as u32))
            .or_else(|_| build(BufferSize::Default))?
    };
    stream.play()?;
    Ok(Box::new(CoreAudio {
        _stream: stream,
        incoming,
        error,
    }))
}
