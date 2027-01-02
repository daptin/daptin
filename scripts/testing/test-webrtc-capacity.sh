#!/usr/bin/env bash
# Run one explicitly selected destructive workload on a disposable deployment.
set -euo pipefail
umask 077
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
[[ ${DAPTIN_REAL_E2E:-} == 1 && $# == 1 ]] || {
  echo 'Set DAPTIN_REAL_E2E=1 and select one profile.' >&2
  exit 2
}
profile=$1
test_name=TestRTCExtendedCapacityRealE2E
case "$profile" in
  gate) test_name=TestRTCCapacityAndSoakRealE2E; limit=12m ;;
  cluster)
    [[ -x "${DAPTIN_E2E_MAIL_POSTGRES_BIN:?private PostgreSQL binaries required}/pg_ctl" ]]
    test_name='TestRTC(ClusterOwnershipFailoverAndHarness|NativeTURNClusterFailuresAndHarness|LocalDrainRebindAndHarness)RealE2E'
    limit=20m ;;
  churn|conference|rooms) limit=12m ;;
  webinar16|webinar32|webinar64) limit=45m ;;
  endurance8h) limit=10h ;;
  endurance24h) limit=30h ;;
  *) echo 'Choose gate, cluster, churn, conference, rooms, webinar16, webinar32, webinar64, endurance8h or endurance24h.' >&2; exit 2 ;;
esac
if [[ "$profile" != cluster ]]; then
  export DAPTIN_RTC_LOAD=1 DAPTIN_RTC_LOAD_RELAY=1 DAPTIN_RTC_WORKLOAD="$profile"
  export DAPTIN_RTC_LOAD_VIEWERS=16 DAPTIN_RTC_LOAD_SECONDS=300
  python3 - <<'PY'
import os
from urllib.parse import urlsplit
target = urlsplit(os.getenv("DAPTIN_RTC_LOAD_URL", ""))
if target.geturl() or os.getenv("DAPTIN_RTC_LOAD_TOKEN"):
    if not (target.scheme == "https" and target.hostname and os.getenv("DAPTIN_RTC_LOAD_TOKEN")) or (
            target.username is not None or target.query or target.fragment):
        raise SystemExit("Use a disposable HTTPS target and separate admin token.")
PY
fi
dir=$(mktemp -d "${TMPDIR:-/tmp}/rtc-$profile.XXXXXX")
echo "Evidence in $dir"
export DAPTIN_RTC_LOAD_RESULTS="$dir/load.json"
if [[ -z ${DAPTIN_E2E_BINARY:-} ]]; then
  go build -ldflags=-w -o "$dir/daptin" ./cmd/daptin
  export DAPTIN_E2E_BINARY="$dir/daptin"
  trap 'rm -f "$dir/daptin"' EXIT
fi
go test -ldflags=-w -json ./cmd/daptin -count=1 -timeout="$limit" -run "^$test_name$" > "$dir/events.jsonl"
python3 - "$dir/events.jsonl" "$test_name" "$profile" <<'PY'
import json, re, sys
passed = set()
with open(sys.argv[1]) as events:
    for line in events:
        event = json.loads(line)
        if event['Action'] in ('skip', 'fail'):
            raise SystemExit('Incomplete qualification')
        if event['Action'] == 'pass' and re.fullmatch(sys.argv[2], event.get('Test', '')):
            passed.add(event['Test'])
if len(passed) != (3 if sys.argv[3] == 'cluster' else 1):
    raise SystemExit('Missing qualification result')
PY
if [[ "$profile" != cluster ]]; then
  python3 scripts/testing/webrtc-capacity.py "$dir/load.json" | tee "$dir/summary.json"
fi
