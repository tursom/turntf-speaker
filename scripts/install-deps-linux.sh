#!/usr/bin/env bash
# Run as the developer. Only system package installation needs root privileges.
set -euo pipefail

if [[ $(uname -s) != Linux || ! -r /etc/os-release ]]; then
  echo 'Requires Debian/Ubuntu, Fedora or Arch Linux.' >&2
  exit 1
fi
. /etc/os-release

as_root=()
if (( EUID != 0 )); then
  if ! command -v sudo >/dev/null; then
    echo 'sudo is required to install system packages.' >&2
    exit 1
  fi
  as_root=(sudo)
fi

# Keep rustup-managed toolchains (especially on Arch, where rust conflicts
# with rustup). Never bootstrap a developer toolchain in root's home via sudo.
rust=()
if ! command -v rustup >/dev/null && [[ ! -x ${CARGO_HOME:-$HOME/.cargo}/bin/rustup ]] &&
   { ! command -v rustc >/dev/null || ! command -v cargo >/dev/null; }; then
  rust=(rustc cargo)
fi

# Install pactl and client libraries, not a replacement for the user's
# PulseAudio or PipeWire-Pulse server. The daemon owns the virtual sink.
case " $ID ${ID_LIKE:-} " in
  *' debian '*|*' ubuntu '*)
    "${as_root[@]}" apt-get update
    "${as_root[@]}" apt-get install -y \
      build-essential cmake pkg-config git curl ca-certificates file \
      "${rust[@]}" protobuf-compiler nodejs npm \
      libopus-dev libpulse-dev libpipewire-0.3-dev libasound2-dev libdbus-1-dev \
      libssl-dev libgtk-3-dev libwebkit2gtk-4.1-dev libayatana-appindicator3-dev \
      librsvg2-dev patchelf pulseaudio-utils ffmpeg
    ;;
  *' fedora '*)
    if (( ${#rust[@]} )); then rust=(rust cargo); fi
    ffmpeg=()
    if ! command -v ffmpeg >/dev/null; then ffmpeg=(ffmpeg-free); fi
    "${as_root[@]}" dnf install -y \
      gcc gcc-c++ make cmake pkgconf-pkg-config git curl ca-certificates file \
      "${rust[@]}" protobuf-compiler nodejs npm \
      opus-devel pulseaudio-libs-devel pipewire-devel alsa-lib-devel dbus-devel \
      openssl-devel gtk3-devel webkit2gtk4.1-devel libayatana-appindicator-gtk3-devel \
      librsvg2-devel patchelf pulseaudio-utils "${ffmpeg[@]}"
    ;;
  *' arch '*)
    if (( ${#rust[@]} )); then rust=(rust); fi
    "${as_root[@]}" pacman -S --needed --noconfirm \
      base-devel cmake pkgconf git curl ca-certificates file \
      "${rust[@]}" protobuf nodejs npm \
      opus libpulse libpipewire alsa-lib dbus openssl gtk3 webkit2gtk-4.1 \
      libayatana-appindicator librsvg patchelf ffmpeg
    ;;
  *)
    echo "Unsupported distribution: $ID (expected Debian/Ubuntu, Fedora or Arch)." >&2
    exit 1
    ;;
esac

echo 'Dependencies installed. Use current stable Rust and a running PulseAudio or PipeWire-Pulse session.'
