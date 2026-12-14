use super::*;
use opus::Decoder;
use std::cell::RefCell;

#[test]
fn all_frame_sizes_are_decodable_and_advance_rtp_clock() -> Result<()> {
    for ms in [5, 10, 20, 40, 60] {
        let mut encoder = Pipeline::new(&AudioConfig {
            frame_duration_ms: ms,
            ..Default::default()
        })?;
        let mut input = Pcm::default();
        let mut decoder = Decoder::new(RATE, Channels::Stereo)?;
        let mut output = vec![0.; 2 * 48 * ms];
        let a = encoder.packet(&mut input)?;
        let b = encoder.packet(&mut input)?;
        for p in [&a, &b] {
            assert_eq!(&p[..2], &[128, 96]);
            assert_eq!(decoder.decode_float(&p[12..], &mut output, false)?, 48 * ms);
            assert!(output.iter().all(|s| s.abs() < 0.001));
        }
        let ts = |p: &[u8]| u32::from_be_bytes(p[4..8].try_into().unwrap());
        assert_eq!(ts(&b).wrapping_sub(ts(&a)), 48 * ms as u32);
        assert_eq!(a[8..12], b[8..12]);
    }
    Ok(())
}

#[test]
fn suspended_input_still_emits_rtp_until_stopped() -> Result<()> {
    struct Idle;
    impl Source for Idle {
        fn poll(&mut self, _: &mut Pcm) -> Result<()> {
            Ok(())
        }
    }
    let mut pipeline = Pipeline::new(&AudioConfig::default())?;
    let (stop, stopped) = mpsc::channel();
    let (tx, rx) = mpsc::channel();
    let worker = thread::spawn(move || {
        pipeline.run(
            &mut Idle,
            stopped,
            Arc::new(move |p| {
                let _ = tx.send(u32::from_be_bytes(p[4..8].try_into().unwrap()));
            }),
        )
    });
    let first = rx.recv_timeout(Duration::from_secs(1))?;
    let second = rx.recv_timeout(Duration::from_secs(1))?;
    drop(stop);
    worker.join().unwrap()?;
    assert_eq!(second.wrapping_sub(first), 960);
    Ok(())
}

#[test]
fn validates_before_switching() {
    for cfg in [
        AudioConfig {
            frame_duration_ms: 15,
            ..Default::default()
        },
        AudioConfig {
            bitrate: "511k".into(),
            ..Default::default()
        },
    ] {
        assert!(Pipeline::new(&cfg).is_err());
    }
}

#[test]
fn pcm_discards_oldest_and_zero_fills_only_missing_samples() {
    let mut pcm = Pcm::default();
    pcm.push((0..10000).map(|n| n as f32));
    let mut frame = [1.; 9602];
    pcm.take(&mut frame);
    assert_eq!(frame[0], 400.);
    assert_eq!(&frame[9598..], &[9998., 9999., 0., 0.]);
}

struct Fake(RefCell<String>);
impl Switcher for Fake {
    fn current(&self) -> Result<String> {
        Ok(self.0.borrow().clone())
    }
    fn outputs(&self) -> Result<Vec<String>> {
        Ok(vec!["HDMI".into(), "Speakers".into(), "Virtual".into()])
    }
    fn set(&self, name: &str) -> Result<()> {
        self.0.replace(name.into());
        Ok(())
    }
}

#[test]
fn recover_after_config_change_and_respect_manual_output() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let dev = Fake(RefCell::new("HDMI".into()));
    device::switch(&dev, dir.path(), "Virtual")?;
    assert_eq!(dev.current()?, "Virtual");
    device::restore(&dev, dir.path(), "New config")?;
    assert_eq!(dev.current()?, "HDMI");
    device::switch(&dev, dir.path(), "Virtual")?;
    dev.set("Speakers")?;
    device::restore(&dev, dir.path(), "Virtual")?;
    assert_eq!(dev.current()?, "Speakers");
    assert_eq!(dir.path().read_dir()?.count(), 0);
    Ok(())
}

#[test]
fn unplugged_original_falls_back_to_speakers() -> Result<()> {
    let dir = tempfile::tempdir()?;
    let dev = Fake(RefCell::new("Bluetooth".into()));
    device::switch(&dev, dir.path(), "Virtual")?;
    device::restore(&dev, dir.path(), "Virtual")?;
    device::restore(&dev, dir.path(), "Virtual")?;
    assert_eq!(dev.current()?, "Speakers");
    Ok(())
}

#[cfg(target_os = "linux")]
#[tokio::test]
async fn ffmpeg_exit_is_reported_without_device_switch() -> Result<()> {
    let cfg = AudioConfig {
        switch_device: false,
        device: "test".into(),
        backend: "ffmpeg".into(),
        ffmpeg_path: "/bin/false".into(),
        ..Default::default()
    };
    let mut capture = start(&cfg, "", Arc::new(|_| {})).await?;
    tokio::time::timeout(Duration::from_secs(2), async {
        while capture.error().is_none() {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    })
    .await?;
    assert!(capture.error().unwrap().contains("ffmpeg"));
    assert!(capture.stop().await.is_err());
    capture.stop().await?;
    Ok(())
}

#[cfg(target_os = "linux")]
#[tokio::test]
#[ignore = "requires an isolated PulseAudio server with a single sink named original, pacat and ffmpeg"]
async fn pulse_end_to_end() -> Result<()> {
    use std::{
        io::Write,
        process::{Command, Stdio},
    };
    let dir = tempfile::tempdir()?;
    let path = dir.path().to_str().unwrap();
    let mut cfg = AudioConfig::default();
    let dev = platform::devices(&cfg)?;
    assert_eq!(outputs(&cfg).await?, ["original"]);
    device::switch(&dev, dir.path(), &cfg.device)?;
    recover(path, &cfg).await?;
    assert_eq!(dev.current()?, "original");
    assert_eq!(dev.outputs()?, ["original"]);
    let bad = AudioConfig {
        backend: "ffmpeg".into(),
        ffmpeg_path: dir.path().join("no-such-ffmpeg").display().to_string(),
        ..cfg.clone()
    };
    assert!(start(&bad, path, Arc::new(|_| {})).await.is_err());
    assert_eq!(dev.current()?, "original");
    assert_eq!(dev.outputs()?, ["original"]);
    assert_eq!(dir.path().read_dir()?.count(), 0);
    for backend in ["pulse", "ffmpeg"] {
        cfg.backend = backend.into();
        let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
        let mut c = start(
            &cfg,
            path,
            Arc::new(move |p| {
                let _ = tx.send(p.to_owned());
            }),
        )
        .await?;
        assert_eq!(c.active_backend(), backend);
        assert_eq!(dev.current()?, cfg.device);
        let mut player = Command::new("pacat")
            .args([
                "--playback",
                "--format=float32le",
                "--rate=48000",
                "--channels=2",
                "--latency-msec=30",
            ])
            .stdin(Stdio::piped())
            .spawn()?;
        let mut input = player.stdin.take().unwrap();
        let writer = thread::spawn(move || {
            let tone: Vec<u8> = (0..48000)
                .flat_map(|i| ((i as f32 * 0.05).sin() * 0.4).to_le_bytes())
                .collect();
            for _ in 0..5 {
                input.write_all(&tone)?;
            }
            std::io::Result::Ok(())
        });
        let mut decoder = Decoder::new(RATE, Channels::Stereo)?;
        let mut frame = [0.; 1920];
        let mut heard = false;
        while let Some(p) = tokio::time::timeout(Duration::from_secs(2), rx.recv()).await? {
            assert_eq!(decoder.decode_float(&p[12..], &mut frame, false)?, 960);
            heard |= frame.iter().any(|s| s.abs() > 0.1);
            if writer.is_finished() {
                break;
            }
        }
        writer.join().unwrap()?;
        player.wait()?;
        c.stop().await?;
        assert_eq!(dev.current()?, "original");
        assert_eq!(dev.outputs()?, ["original"]);
        assert_eq!(dir.path().read_dir()?.count(), 0);
        assert!(heard, "no tone captured via {backend}");
    }
    Ok(())
}
