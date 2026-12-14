#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN_DIR="${ROOT_DIR}/bin"
APP_DIR="${BIN_DIR}/TurntfSpeaker.app"

mkdir -p "${BIN_DIR}"

echo "==> Building Go CLI (darwin/arm64)..."
(cd "${ROOT_DIR}" && GOOS=darwin GOARCH=arm64 go build -o "${BIN_DIR}/turntf-speaker-darwin-arm64" ./cmd/turntf-speaker)
cp "${BIN_DIR}/turntf-speaker-darwin-arm64" "${BIN_DIR}/turntf-speaker"

echo "==> Building macOS SwiftUI Menu Bar App..."
(cd "${ROOT_DIR}/ui/macos" && swift build --disable-sandbox -c release)
UI_BIN="${ROOT_DIR}/ui/macos/.build/release/TurntfSpeakerUI"

echo "==> Packaging ${APP_DIR}..."
rm -rf "${APP_DIR}"
mkdir -p "${APP_DIR}/Contents/MacOS" "${APP_DIR}/Contents/Resources"
cp "${UI_BIN}" "${APP_DIR}/Contents/MacOS/TurntfSpeakerUI"
cp "${BIN_DIR}/turntf-speaker-darwin-arm64" "${APP_DIR}/Contents/MacOS/turntf-speaker"
chmod +x "${APP_DIR}/Contents/MacOS/TurntfSpeakerUI" "${APP_DIR}/Contents/MacOS/turntf-speaker"

cat > "${APP_DIR}/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleExecutable</key>
  <string>TurntfSpeakerUI</string>
  <key>CFBundleIdentifier</key>
  <string>com.tursom.turntf-speaker.ui</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>Turntf Speaker</string>
  <key>CFBundleDisplayName</key>
  <string>Turntf Speaker</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>0.1.0</string>
  <key>CFBundleVersion</key>
  <string>1</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSMicrophoneUsageDescription</key>
  <string>Turntf Speaker captures virtual audio input (BlackHole 2ch) via ffmpeg to stream Mac system audio to your phone.</string>
  <key>NSLocalNetworkUsageDescription</key>
  <string>Turntf Speaker probes and streams low-latency audio directly to your phone over the local Wi-Fi network.</string>
</dict>
</plist>
PLIST

codesign --force --deep --sign - "${APP_DIR}" >/dev/null 2>&1 || true

LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
INSTALLED_APP="/Applications/TurntfSpeaker.app"
FINAL_APP="${APP_DIR}"
if [[ -d "${INSTALLED_APP}" && -w "/Applications" ]]; then
  echo "==> Syncing ${INSTALLED_APP}..."
  rm -rf "${INSTALLED_APP}"
  ditto "${APP_DIR}" "${INSTALLED_APP}"
  "${LSREGISTER}" -u "${APP_DIR}" >/dev/null 2>&1 || true
  rm -rf "${APP_DIR}"
  "${LSREGISTER}" -f "${INSTALLED_APP}" >/dev/null 2>&1 || true
  mdimport "${INSTALLED_APP}" >/dev/null 2>&1 || true
  FINAL_APP="${INSTALLED_APP}"
fi

echo "Built:"
echo "  CLI: ${BIN_DIR}/turntf-speaker-darwin-arm64"
echo "  App: ${FINAL_APP}"
