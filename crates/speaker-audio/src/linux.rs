use crate::{
    device::{self, command, Switcher},
    AudioConfig, Pcm, Source, RATE,
};
use anyhow::{ensure, Context, Result};
use libpulse_binding::{
    context::{self, Context as PulseContext},
    def::BufferAttr,
    mainloop::standard::Mainloop,
    sample::{Format, Spec},
    stream::{self, PeekResult, Stream},
};
use std::{
    fs,
    path::Path,
    thread,
    time::{Duration, Instant},
};

pub const BACKENDS: &[&str] = &["pulse", "pipewire"];
const ID: &str = "linux-null-sink.id";

fn pactl(args: &[&str]) -> Result<String> {
    command("pactl", args)
}

pub struct Pulse;
pub fn devices(_: &AudioConfig) -> Result<Pulse> {
    Ok(Pulse)
}

fn owned(modules: &str, id: u32, name: &str) -> bool {
    modules.lines().any(|line| {
        let mut fields = line.split_whitespace();
        fields.next().and_then(|s| s.parse::<u32>().ok()) == Some(id)
            && fields.next() == Some("module-null-sink")
            && fields.any(|s| s.strip_prefix("sink_name=") == Some(name))
    })
}

impl Switcher for Pulse {
    fn current(&self) -> Result<String> {
        pactl(&["get-default-sink"])
    }
    fn outputs(&self) -> Result<Vec<String>> {
        Ok(pactl(&["list", "short", "sinks"])?
            .lines()
            .filter_map(|line| line.split_whitespace().nth(1).map(str::to_owned))
            .collect())
    }
    fn set(&self, name: &str) -> Result<()> {
        let old = self.current()?;
        let sinks = pactl(&["list", "short", "sinks"])?;
        let index = sinks.lines().find_map(|line| {
            let mut fields = line.split_whitespace();
            let id = fields.next()?;
            (fields.next()? == old).then_some(id)
        });
        pactl(&["set-default-sink", name])?;
        // Some servers only reroute new streams. Leave unrelated outputs alone.
        if let Some(index) = index {
            for line in pactl(&["list", "short", "sink-inputs"])?.lines() {
                let mut fields = line.split_whitespace();
                if let (Some(input), Some(sink)) = (fields.next(), fields.next()) {
                    if sink == index {
                        let _ = pactl(&["move-sink-input", input, name]);
                    }
                }
            }
        }
        Ok(())
    }
    fn ensure(&self, dir: &Path, name: &str) -> Result<()> {
        if self.outputs()?.iter().any(|s| s == name) {
            return Ok(());
        }
        ensure!(
            name.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"-_.".contains(&b)),
            "invalid Pulse sink name"
        );
        let id = pactl(&[
            "load-module",
            "module-null-sink",
            &format!("sink_name={name}"),
            "sink_properties=device.description=Turntf_Speaker",
            "rate=48000",
            "channels=2",
        ])?;
        id.parse::<u32>().context("invalid Pulse module id")?;
        if let Err(e) = device::save(&dir.join(ID), &id) {
            let _ = pactl(&["unload-module", &id]);
            return Err(e);
        }
        Ok(())
    }
    fn cleanup(&self, dir: &Path, name: &str) -> Result<()> {
        let Some(id) = device::read(&dir.join(ID))? else {
            return Ok(());
        };
        if owned(&pactl(&["list", "short", "modules"])?, id.parse()?, name) {
            pactl(&["unload-module", &id])?;
        }
        fs::remove_file(dir.join(ID))?;
        Ok(())
    }
}

pub fn monitor(cfg: &AudioConfig) -> Result<String> {
    let mut name = cfg.device.trim().to_owned();
    if !cfg.switch_device
        && (name.is_empty()
            || name == "default"
            || (name == "turntf_speaker" && !Pulse.outputs()?.contains(&name)))
    {
        name = Pulse.current()?;
    }
    if !name.ends_with(".monitor") {
        name.push_str(".monitor");
    }
    Ok(name)
}

struct Monitor {
    stream: Stream,
    context: PulseContext,
    main: Mainloop,
}

fn wait(main: &mut Mainloop, ready: impl Fn() -> Result<bool>) -> Result<()> {
    let until = Instant::now() + Duration::from_secs(4);
    while !ready()? {
        ensure!(Instant::now() < until, "Pulse startup timeout");
        ensure!(main.iterate(false).is_success(), "Pulse mainloop failed");
        thread::sleep(Duration::from_millis(1));
    }
    Ok(())
}

pub fn open(cfg: &AudioConfig) -> Result<Box<dyn Source>> {
    let name = monitor(cfg)?;
    let mut main = Mainloop::new().context("create Pulse mainloop")?;
    let mut context = PulseContext::new(&main, "turntf-speaker").context("create Pulse context")?;
    context.connect(None, context::FlagSet::NOAUTOSPAWN, None)?;
    wait(&mut main, || {
        let state = context.get_state();
        ensure!(state.is_good(), "Pulse connection: {}", context.errno());
        Ok(state == context::State::Ready)
    })?;
    let spec = Spec {
        format: Format::F32le,
        channels: 2,
        rate: RATE,
    };
    let mut stream =
        Stream::new(&mut context, "speaker monitor", &spec, None).context("create Pulse stream")?;
    let attr = BufferAttr {
        maxlength: u32::MAX,
        tlength: u32::MAX,
        prebuf: u32::MAX,
        minreq: u32::MAX,
        fragsize: cfg.buffer_frames.clamp(32, 4096) as u32 * 8,
    };
    stream.connect_record(
        Some(&name),
        Some(&attr),
        stream::FlagSet::ADJUST_LATENCY | stream::FlagSet::DONT_MOVE,
    )?;
    wait(&mut main, || {
        let state = stream.get_state();
        ensure!(
            state.is_good(),
            "open Pulse monitor {name}: {}",
            context.errno()
        );
        Ok(state == stream::State::Ready)
    })?;
    Ok(Box::new(Monitor {
        stream,
        context,
        main,
    }))
}

impl Source for Monitor {
    fn poll(&mut self, pcm: &mut Pcm) -> Result<()> {
        ensure!(
            self.main.iterate(false).is_success()
                && self.stream.get_state() == stream::State::Ready,
            "Pulse monitor disconnected: {}",
            self.context.errno()
        );
        while self.stream.readable_size().unwrap_or(0) > 0 {
            match self.stream.peek()? {
                PeekResult::Empty => break,
                PeekResult::Data(data) => pcm.bytes(data),
                PeekResult::Hole(n) => pcm.push(std::iter::repeat_n(0., (n / 4).min(9600))),
            }
            self.stream.discard()?;
        }
        Ok(())
    }
}

#[test]
fn only_unload_owned_sink() {
    let list = "5\tmodule-null-sink\tsink_name=foo rate=48000\n6 module-other sink_name=foo";
    assert!(owned(list, 5, "foo"));
    assert!(!owned(list, 5, "fo"));
    assert!(!owned(list, 6, "foo"));
    assert!(!owned(list, 7, "foo"));
}
