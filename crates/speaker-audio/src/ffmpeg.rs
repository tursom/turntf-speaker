use super::{AudioConfig, Incoming, Pcm, Source};
use anyhow::{bail, Context, Result};
use std::{
    io::Read,
    process::{Child, Command, Stdio},
    thread,
};

struct Ffmpeg {
    child: Child,
    incoming: Incoming,
    reader: Option<thread::JoinHandle<std::io::Result<()>>>,
}

pub fn open(cfg: &AudioConfig) -> Result<Box<dyn Source>> {
    let mut bin = cfg.ffmpeg_path.trim();
    if bin.is_empty() {
        bin = "ffmpeg";
        #[cfg(target_os = "macos")]
        if std::path::Path::new("/opt/homebrew/bin/ffmpeg").exists() {
            bin = "/opt/homebrew/bin/ffmpeg";
        }
    }
    let mut cmd = Command::new(bin);
    cmd.args([
        "-nostdin",
        "-hide_banner",
        "-loglevel",
        "error",
        "-probesize",
        "32",
        "-analyzeduration",
        "0",
    ]);
    #[cfg(target_os = "linux")]
    cmd.args([
        "-f",
        "pulse",
        "-fragment_size",
        "3840",
        "-i",
        &super::platform::monitor(cfg)?,
    ]);
    #[cfg(target_os = "macos")]
    cmd.args(["-f", "avfoundation", "-i", &format!(":{}", cfg.device)]);
    #[cfg(windows)]
    cmd.args([
        "-f",
        "dshow",
        "-i",
        &format!("audio={}", super::platform::recording_name(&cfg.device)),
    ]);
    let child = cmd
        .args([
            "-vn",
            "-ac",
            "2",
            "-ar",
            "48000",
            "-f",
            "f32le",
            "-flush_packets",
            "1",
            "pipe:1",
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .spawn()
        .with_context(|| format!("launch {bin}"))?;
    let mut source = Ffmpeg {
        child,
        incoming: Incoming::default(),
        reader: None,
    };
    let mut pipe = source.child.stdout.take().unwrap();
    let incoming = source.incoming.clone();
    source.reader = Some(
        thread::Builder::new()
            .name("ffmpeg-pcm".into())
            .spawn(move || {
                // A pipe read can split a sample or stereo pair.
                let mut buf = [0; 4096];
                let mut tail = 0;
                loop {
                    let n = pipe.read(&mut buf[tail..])?;
                    if n == 0 {
                        return Ok(());
                    }
                    let end = tail + n;
                    tail = end % 8;
                    incoming.0.lock().unwrap().bytes(&buf[..end - tail]);
                    buf.copy_within(end - tail..end, 0);
                }
            })?,
    );
    Ok(Box::new(source))
}

impl Source for Ffmpeg {
    fn poll(&mut self, pcm: &mut Pcm) -> Result<()> {
        if let Some(status) = self.child.try_wait()? {
            bail!("ffmpeg exited: {status}");
        }
        if self.reader.as_ref().unwrap().is_finished() {
            self.reader
                .take()
                .unwrap()
                .join()
                .map_err(|_| anyhow::anyhow!("ffmpeg reader panicked"))??;
            bail!("ffmpeg closed its output");
        }
        self.incoming.drain(pcm);
        Ok(())
    }
}

impl Drop for Ffmpeg {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
        if let Some(reader) = self.reader.take() {
            let _ = reader.join();
        }
    }
}
