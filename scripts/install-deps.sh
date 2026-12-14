#!/usr/bin/env bash
set -euo pipefail

echo "==> Checking Homebrew dependencies..."
brew install ffmpeg switchaudio-osx
brew tap ungive/media-control
brew install media-control

if [ ! -d "/Library/Audio/Plug-Ins/HAL/BlackHole2ch.driver" ]; then
  echo "==> Installing BlackHole 2ch virtual audio driver (requires admin password)..."
  brew install --cask blackhole-2ch
  echo "NOTE: Reboot macOS (or restart coreaudiod) if 'BlackHole 2ch' does not appear immediately."
else
  echo "[OK] BlackHole2ch.driver already installed."
fi
