#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
state=$(mktemp -d)
export PULSE_SERVER="unix:$state/native"
cleanup() {
    kill "$pid" 2>/dev/null || true
    wait "$pid" || true
    rm -rf -- "$state"
}
args=()
if [[ -n ${PULSE_TEST_MODULE_DIR:-} ]]; then args+=(--dl-search-path="$PULSE_TEST_MODULE_DIR"); fi
HOME="$state" XDG_RUNTIME_DIR="$state" pulseaudio -n --daemonize=no --exit-idle-time=-1 \
  --use-pid-file=no "${args[@]}" -L "module-native-protocol-unix socket=$state/native auth-anonymous=1" \
  -L 'module-null-sink sink_name=original rate=48000 channels=2' &
pid=$!
trap cleanup EXIT
for _ in {1..100}; do
    [[ -S $state/native ]] && break
    sleep .05
done
[[ $(pactl get-default-sink) == original ]]
cargo test --locked -p speaker-audio pulse_end_to_end -- --ignored
cargo test --locked -p speaker-daemon --test cli direct_rtp_and_kill_recovery -- --ignored
