use anyhow::{ensure, Result};
use base64::{engine::general_purpose::STANDARD, Engine};
use image::{codecs::jpeg::JpegEncoder, imageops, ImageReader, Limits};
use sha2::{Digest, Sha256};
use speaker_protocol::MediaState;
use std::io::Cursor;

pub const MAX_INPUT: usize = 2 * 1024 * 1024;
const MAX_OUTPUT: usize = 128 * 1024;

#[derive(Clone)]
pub struct Artwork {
    hash: String,
    data: String,
}

impl Artwork {
    pub fn attach(&self, state: &mut MediaState) {
        state.artwork_hash.clone_from(&self.hash);
        state.artwork_mime_type = "image/jpeg".into();
        state.artwork_data.clone_from(&self.data);
    }
}

pub fn process(bytes: &[u8]) -> Result<Artwork> {
    ensure!(bytes.len() <= MAX_INPUT, "artwork input too large");
    let mut reader = ImageReader::new(Cursor::new(bytes)).with_guessed_format()?;
    let mut limits = Limits::default();
    limits.max_image_width = Some(4096);
    limits.max_image_height = Some(4096);
    limits.max_alloc = Some(64 * 1024 * 1024);
    reader.limits(limits);
    let mut pixels = reader.decode()?.into_rgba8();
    // Premultiply before interpolation so transparent RGB cannot bleed into the JPEG.
    for pixel in pixels.pixels_mut() {
        let alpha = u16::from(pixel[3]);
        for c in &mut pixel.0[..3] {
            *c = ((u16::from(*c) * alpha + 127) / 255) as u8;
        }
        pixel[3] = 255;
    }
    let img = image::DynamicImage::ImageRgba8(pixels);
    let img = if img.width().max(img.height()) > 256 {
        img.resize(256, 256, imageops::FilterType::Triangle)
    } else {
        img
    };
    let mut jpeg = Vec::new();
    JpegEncoder::new_with_quality(&mut jpeg, 80).encode_image(&img.into_rgb8())?;
    ensure!(jpeg.len() <= MAX_OUTPUT, "artwork output too large");
    Ok(Artwork {
        hash: format!("{:x}", Sha256::digest(&jpeg)),
        data: STANDARD.encode(jpeg),
    })
}

#[cfg(unix)]
pub mod urls {
    use super::*;
    use anyhow::bail;
    use reqwest::{Client, Url};
    use std::time::{Duration, Instant};
    use tokio::io::AsyncReadExt;

    // A single current cover also bounds memory on long-running radio streams.
    #[derive(Default)]
    pub struct Cache {
        entry: Option<(String, Instant, Option<Artwork>)>,
    }

    impl Cache {
        pub async fn attach(&mut self, url: &str, state: &mut MediaState) {
            if url.is_empty() {
                return;
            }
            let hit = self
                .entry
                .as_ref()
                .is_some_and(|(key, expiry, _)| key == url && *expiry > Instant::now());
            if !hit {
                let art = match fetch(url).await {
                    Ok(bytes) => tokio::task::spawn_blocking(move || process(&bytes))
                        .await
                        .ok()
                        .and_then(Result::ok),
                    Err(_) => None,
                };
                let ttl = if art.is_some() { 300 } else { 10 };
                self.entry = Some((url.into(), Instant::now() + Duration::from_secs(ttl), art));
            }
            if let Some((_, _, Some(art))) = &self.entry {
                art.attach(state);
            }
        }
    }

    async fn fetch(raw: &str) -> Result<Vec<u8>> {
        let url = Url::parse(raw)?;
        let mut bytes = Vec::new();
        match url.scheme() {
            "file" => {
                let path = url
                    .to_file_path()
                    .map_err(|_| anyhow::anyhow!("invalid local artwork path"))?;
                ensure!(tokio::fs::metadata(&path).await?.is_file(), "not a file");
                tokio::fs::File::open(path)
                    .await?
                    .take(MAX_INPUT as u64 + 1)
                    .read_to_end(&mut bytes)
                    .await?;
                ensure!(bytes.len() <= MAX_INPUT, "artwork too large");
            }
            "http" | "https" => {
                let client = Client::builder().timeout(Duration::from_secs(3)).build()?;
                let mut response = client.get(url).send().await?.error_for_status()?;
                ensure!(
                    response.content_length().unwrap_or(0) <= MAX_INPUT as u64,
                    "artwork too large"
                );
                while let Some(chunk) = response.chunk().await? {
                    ensure!(bytes.len() + chunk.len() <= MAX_INPUT, "artwork too large");
                    bytes.extend_from_slice(&chunk);
                }
            }
            _ => bail!("unsupported artwork URL"),
        }
        Ok(bytes)
    }

    #[cfg(test)]
    #[tokio::test]
    async fn chunked_http_limit_without_content_length() -> Result<()> {
        use tokio::{
            io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
            net::TcpListener,
        };
        let server = TcpListener::bind("127.0.0.1:0").await?;
        let url = format!("http://{}/cover", server.local_addr()?);
        let serve = tokio::spawn(async move {
            for len in [1024, MAX_INPUT + 1] {
                let (mut stream, _) = server.accept().await?;
                let mut headers = BufReader::new(&mut stream).lines();
                while let Some(line) = headers.next_line().await? {
                    if line.is_empty() {
                        break;
                    }
                }
                let header = format!("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n{len:x}\r\n");
                stream.write_all(header.as_bytes()).await?;
                stream.write_all(&vec![1; len]).await?;
                let _ = stream.write_all(b"\r\n0\r\n\r\n").await;
            }
            std::io::Result::Ok(())
        });
        assert_eq!(fetch(&url).await?, vec![1; 1024]);
        assert_eq!(
            fetch(&url).await.unwrap_err().to_string(),
            "artwork too large"
        );
        serve.await??;
        Ok(())
    }

    #[cfg(test)]
    #[tokio::test]
    async fn cached_local_art_and_size_limits() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("art work.png");
        let url = Url::from_file_path(&path).unwrap();
        std::fs::write(&path, super::tests::png(8, 8)).unwrap();
        let mut cache = Cache::default();
        let mut first = MediaState::stopped();
        cache.attach(url.as_str(), &mut first).await;
        assert!(!first.artwork_hash.is_empty());
        std::fs::write(&path, vec![0; MAX_INPUT + 1]).unwrap();
        assert!(fetch(url.as_str()).await.is_err());
        let mut second = MediaState::stopped();
        cache.attach(url.as_str(), &mut second).await;
        assert_eq!(first.artwork_hash, second.artwork_hash);
        assert!(fetch("ftp://localhost/art").await.is_err());
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use image::{ImageFormat, Rgba, RgbaImage};

    pub(super) fn png(w: u32, h: u32) -> Vec<u8> {
        let mut out = Cursor::new(Vec::new());
        RgbaImage::from_pixel(w, h, Rgba([255, 255, 255, 0]))
            .write_to(&mut out, ImageFormat::Png)
            .unwrap();
        out.into_inner()
    }

    #[test]
    fn bounded_black_jpeg_with_wire_digest() {
        for (w, h, expected) in [(512, 256, (256, 128)), (7, 13, (7, 13))] {
            let mut state = MediaState::stopped();
            process(&png(w, h)).unwrap().attach(&mut state);
            let bytes = STANDARD.decode(state.artwork_data).unwrap();
            assert!(bytes.len() <= MAX_OUTPUT);
            assert_eq!(state.artwork_mime_type, "image/jpeg");
            assert_eq!(state.artwork_hash, format!("{:x}", Sha256::digest(&bytes)));
            let out = image::load_from_memory_with_format(&bytes, ImageFormat::Jpeg)
                .unwrap()
                .into_rgb8();
            assert_eq!(out.dimensions(), expected);
            assert!(out.as_raw().iter().all(|&v| v < 3));
        }
        assert!(process(&png(4097, 1)).is_err());
        assert!(process(b"invalid").is_err());
    }
}
