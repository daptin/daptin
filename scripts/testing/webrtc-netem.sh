#!/usr/bin/env bash
# Run only on a disposable Linux TURN stage. Affect outbound TURN replies
# to one IPv4 test client, never management, HTTPS or other destinations.
set -euo pipefail
tls_port=${4:-5349}
[[ ( $# == 3 || $# == 4 ) && ( $tls_port == 443 || $tls_port == 5349 ) && $3 =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || {
  echo "usage: $0 start|check|stop interface test-client-ipv4 [5349|443]" >&2
  exit 2
}
dev=$2
client=$3
root=$(tc qdisc show dev "$dev" root)
if [[ $1 == stop || $1 == check ]]; then
  grep -q '^qdisc prio 7a01: root ' <<<"$root" || exit 1
  tc filter show dev "$dev" parent 7a01: | awk -v client="$client" -v tls="$tls_port" '
    $1=="dst_ip" && $2==client {matches++}
    $1=="src_port" && $2==tls {listener++}
    END {exit matches!=3 || listener!=1}'
fi
case "$1" in
  start)
    # Only replace a kernel default queue. Do not overwrite custom shaping.
    grep -Eq '^qdisc (mq|fq_codel|pfifo_fast|noqueue) 0: root ' <<<"$root" || exit 1
    tc qdisc add dev "$dev" root handle 7a01: prio bands 4 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0
    trap 'tc qdisc del dev "$dev" root handle 7a01:' ERR
    for band in 2 3 4; do
      case "$band" in
        2) proto=udp port=3478 ;;
        3) proto=tcp port=3478 ;;
        4) proto=tcp port=$tls_port ;;
      esac
      tc qdisc add dev "$dev" parent "7a01:$band" handle "7a0$band:" netem \
        delay 45ms 8ms 25% loss 0.5% rate 4mbit
      tc filter add dev "$dev" protocol ip parent 7a01: prio "$band" flower \
        dst_ip "$client/32" ip_proto "$proto" src_port "$port" classid "7a01:$band"
    done
    tc filter show dev "$dev" parent 7a01:
    ;;
  check)
    tc -s qdisc show dev "$dev" | tee /dev/stderr | awk '
      $1=="qdisc" {handle=$3}
      $1=="Sent" && handle ~ /^7a0[234]:$/ && $4>0 {used[handle]=1; dropped+=$7}
      END {if (length(used)!=3 || !dropped) exit 1}'
    ;;
  stop)
    tc qdisc del dev "$dev" root handle 7a01:
    tc qdisc show dev "$dev" root
    ;;
  *) exit 2 ;;
esac
