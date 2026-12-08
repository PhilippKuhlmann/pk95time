#!/bin/sh
# Smoke test against the real chronyd (CI job "smoke"; needs root, chrony, jq, curl).
#   sudo ./scripts/smoke.sh ./pk95time
# Starts pk95time standalone in temp directories, waits for chronyd, puts the NTP server on the
# machine's own IPv4 address (IP mode "existing", nothing is added to the interface), queries
# it with a chronyd probe and shuts everything down again.
set -eu

BIN=${1:?usage: smoke.sh path/to/pk95time}
TOKEN=smoke-0123456789abcdef0123456789abcdef
BASE=http://127.0.0.1:8123
WORK=$(mktemp -d)
chmod 755 "$WORK"
LOG=$WORK/pk95time.log
PID=

cleanup() {
	status=$?
	if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then
		kill -TERM "$PID"
		wait "$PID" || true
	fi
	if [ "$status" -ne 0 ]; then
		echo "---- pk95time log"
		cat "$LOG" || true
		echo "---- chrony.conf"
		cat "$WORK/data/chrony/chrony.conf" "$WORK/data/chrony/sources.d/"* 2>/dev/null || true
	fi
	rm -rf "$WORK"
	exit "$status"
}
trap cleanup EXIT INT TERM

api() { # method path [body]
	if [ $# -ge 3 ]; then
		curl -sS -X "$1" -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d "$3" "$BASE$2"
	else
		curl -sS -X "$1" -H "Authorization: Bearer $TOKEN" "$BASE$2"
	fi
}

wait_for() { # seconds jq-expression description
	i=0
	while [ "$i" -lt "$1" ]; do
		if api GET /api/status | jq -e "$2" >/dev/null 2>&1; then
			echo "ok: $3 (${i}s)"
			return 0
		fi
		sleep 1
		i=$((i + 1))
	done
	echo "FAIL: $3"
	api GET /api/status | jq . || true
	return 1
}

PK95TIME_LISTEN=127.0.0.1:8123 PK95TIME_DATA_DIR=$WORK/data PK95TIME_RUN_DIR=$WORK/run \
	PK95TIME_TOKEN=$TOKEN "$BIN" >"$LOG" 2>&1 &
PID=$!

i=0
until curl -fsS "$BASE/core/health" >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -lt 20 ] || { echo "FAIL: no health"; exit 1; }
	sleep 0.5
done
curl -fsS "$BASE/core/health" | jq -e '.ok == true and .state == "unconfigured"'

# Before setup chronyd runs as a client only.
wait_for 30 '.chronyd.state == "running" and .chronyd.version != "" and .server.state == "unconfigured"' \
	"chronyd running client-only"
api GET /api/sources | jq -e '.items | length == 2'

# The NTP server on the machine's own address.
IFACE=$(ip -4 route show default | awk '{print $5; exit}')
IP=$(ip -4 -o addr show dev "$IFACE" scope global | awk '{split($4, a, "/"); print a[1]; exit}')
api PUT /api/network "{\"ip_mode\":\"existing\",\"ipv4\":\"$IP\"}" | jq -e ".ipv4 == \"$IP\""
api PUT /api/server '{"allow":["0.0.0.0/0","::/0"]}' | jq -e '.allow | length == 2'
wait_for 60 '.server.state == "serving" and .server.ipv4.listening == true' "serving on the own address"

# Ask our own server like a client would (chronyd -Q via the probe endpoint).
api POST /api/sources/test "{\"address\":\"$IP\"}" | tee "$WORK/probe.json" | jq .
jq -e '.ok == true and .stratum >= 1' "$WORK/probe.json"

# A public server, if the runner can reach one (informational only).
sleep 6
api POST /api/sources/test '{"address":"time.cloudflare.com","nts":true}' | jq . || true

# Back to client-only.
api DELETE /api/network
wait_for 30 '.server.state == "unconfigured" and .chronyd.state == "running"' "client-only again"

kill -TERM "$PID"
wait "$PID"
PID=
if pgrep -f "$WORK/data/chrony/chrony.conf" >/dev/null; then
	echo "FAIL: chronyd still running after shutdown"
	exit 1
fi
echo "smoke test passed"
