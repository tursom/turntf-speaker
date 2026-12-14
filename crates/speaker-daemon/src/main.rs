#[tokio::main]
async fn main() -> anyhow::Result<()> {
    speaker_daemon::cli().await
}
