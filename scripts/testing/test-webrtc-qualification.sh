#!/usr/bin/env bash
set -euo pipefail

# Release qualification requires an explicitly disposable public deployment.
# Tokens configure this test client only and are never written to the manifest.
required=(DAPTIN_REAL_E2E DAPTIN_E2E_MAIL_POSTGRES_BIN DAPTIN_E2E_PLAYWRIGHT_MODULE
          DAPTIN_RTC_BROWSER_URL DAPTIN_RTC_BROWSER_APP_URL DAPTIN_RTC_BROWSER_TOKEN
          DAPTIN_RTC_LOAD_URL DAPTIN_RTC_LOAD_TOKEN)
for name in "${required[@]}"; do
  if [[ -z "${!name:-}" ]]; then
    echo "Required qualification setting missing: $name" >&2
    exit 1
  fi
done
[[ "$DAPTIN_REAL_E2E" == 1 ]] || { echo 'DAPTIN_REAL_E2E must be 1.' >&2; exit 1; }
python3 - <<'PY_TARGETS'
import os
from urllib.parse import urlsplit
for name in ('DAPTIN_RTC_BROWSER_URL', 'DAPTIN_RTC_BROWSER_APP_URL', 'DAPTIN_RTC_LOAD_URL'):
    target = urlsplit(os.environ[name])
    if target.scheme != 'https' or not target.hostname or target.username or target.password or target.query or target.fragment:
        raise SystemExit(name + ' must be a public HTTPS URL without credentials, query or fragment; use public origins rather than an SSH control forward')
PY_TARGETS
[[ -x "$DAPTIN_E2E_MAIL_POSTGRES_BIN/pg_ctl" ]] || { echo 'PostgreSQL bin directory unavailable.' >&2; exit 1; }
for tool in go python3 ffmpeg node; do
  command -v "$tool" >/dev/null || { echo "Required command missing: $tool" >&2; exit 1; }
done
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
node -e 'const p=require(process.env.DAPTIN_E2E_PLAYWRIGHT_MODULE); for(const e of ["chromium","firefox","webkit"]) if(!require("fs").existsSync(p[e].executablePath())) throw Error("Browser executable missing: "+e)'
qualification_dir="$(mktemp -d "${TMPDIR:-/tmp}/daptin-rtc-qualification.XXXXXX")"
trap 'printf "WebRTC qualification evidence: %s\n" "$qualification_dir"' EXIT
go version > "$qualification_dir/toolchain.txt"
go test -json ./server/rtc ./server/resource ./server/media ./server -count=1 > "$qualification_dir/packages.jsonl"
go vet ./server/rtc ./server/resource ./server/media ./server > "$qualification_dir/vet.log" 2>&1
go test -race -json ./server/rtc ./server/resource ./server/media -count=1 > "$qualification_dir/race.jsonl"
go test ./server/rtc -run '^$' -fuzz '^FuzzRTCSignalingBoundaries$' -fuzztime=20s -parallel=2 > "$qualification_dir/fuzz.log" 2>&1
go build -o "$qualification_dir/daptin" ./cmd/daptin
export DAPTIN_E2E_BINARY="$qualification_dir/daptin"
export DAPTIN_E2E_DIAGNOSTICS="$qualification_dir/diagnostics"
export DAPTIN_RTC_BROWSER_ENGINES=chromium,firefox,webkit
export DAPTIN_RTC_BROWSER_PROFILES=auto,relay-udp,relay-tcp,relay-tls
export DAPTIN_RTC_BROWSER_SOAK_SECONDS=300
export DAPTIN_RTC_BROWSER_RESULTS="$qualification_dir/browser"
export DAPTIN_RTC_LOAD=1 DAPTIN_RTC_LOAD_RELAY=1 DAPTIN_RTC_LOAD_VIEWERS=16 DAPTIN_RTC_LOAD_SECONDS=300
export DAPTIN_RTC_LOAD_RESULTS="$qualification_dir/soak-16.json"
go test -json ./cmd/daptin -count=1 -timeout=20m \
  -run '^TestRTC.*RealE2E$|^TestRTPCameraSourceSnapshotTranscriptionAndHarnessRealE2E$|^TestMediaSnapshotsDecisionsAndAutomaticTranscriptionRealE2E$' \
  -skip '^TestRTCBrowserNetworkAndNativeTURNRealE2E$|^TestRTCCapacityAndSoakRealE2E$|^TestRTCExtendedCapacityRealE2E$' > "$qualification_dir/core.jsonl"
go test -json ./cmd/daptin -count=1 -timeout=13m -run '^TestRTCBrowserNetworkAndNativeTURNRealE2E$' > "$qualification_dir/browser.jsonl"
go test -json ./cmd/daptin -count=1 -timeout=12m -run '^TestRTCCapacityAndSoakRealE2E$' > "$qualification_dir/load.jsonl"
python3 scripts/testing/check-webrtc-release.py "$qualification_dir" > "$qualification_dir/release.json"
python3 - "$qualification_dir" <<'PY'
import hashlib, json, os, pathlib, sys
root=pathlib.Path(sys.argv[1])
(root/'manifest.json').write_text(json.dumps({'client_binary_sha256':hashlib.sha256((root/'daptin').read_bytes()).hexdigest(),
 'browser_engines':os.environ['DAPTIN_RTC_BROWSER_ENGINES'],'browser_profiles':os.environ['DAPTIN_RTC_BROWSER_PROFILES'],
 'browser_soak_seconds':300,'load_viewers':16,'load_seconds':300,'load_relay_only':True},indent=2)+'\n')
PY
git diff --check
