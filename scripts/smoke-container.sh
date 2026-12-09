#!/bin/sh
# Smoke test of the image, started like PK95 Core starts it (CI job "container"; needs docker, jq,
# curl, ss and nothing on 123/udp or 8123/tcp):
#   docker build -t pk95-time:smoke . && ./scripts/smoke-container.sh pk95-time:smoke
# Host network, root, Docker's default capabilities plus NET_ADMIN and NET_RAW. Without
# CAP_SYS_PTRACE the app cannot read the descriptors of chronyd, which drops its privileges;
# scripts/smoke.sh runs with full root rights and does not see what follows from that.
set -eu

IMAGE=${1:?usage: smoke-container.sh image}
TOKEN=smoke-0123456789abcdef0123456789abcdef
BASE=http://127.0.0.1:8123
APP=pk95time-smoke
OTHER=pk95time-smoke-other

cleanup() {
	status=$?
	trap - EXIT INT TERM
	if [ "$status" -ne 0 ]; then
		echo "---- app log"
		docker logs "$APP" 2>&1 || true
		echo "---- other chronyd"
		docker logs "$OTHER" 2>&1 || true
		ss -uln || true
	fi
	docker rm -fv "$APP" "$OTHER" >/dev/null 2>&1 || true
	exit "$status"
}
trap cleanup EXIT INT TERM

fail() {
	echo "FAIL: $1"
	exit 1
}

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
	api GET /api/status | jq . || true
	fail "$3"
}

chronyd_pid() { api GET /api/status | jq -r .chronyd.pid; }
sockets_on_ip() { ss -Huln "sport = :123" | awk '{print $4}' | grep -cx "$IP:123" || true; }

docker run -d --name "$APP" --network host --cap-add NET_ADMIN --cap-add NET_RAW \
	-e PK95TIME_LISTEN=127.0.0.1:8123 -e PK95TIME_TOKEN="$TOKEN" "$IMAGE" >/dev/null
i=0
until curl -fsS "$BASE/core/health" >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -lt 40 ] || fail "no health"
	sleep 0.5
done

IFACE=$(ip -4 route show default | awk '{print $5; exit}')
IP=$(ip -4 -o addr show dev "$IFACE" scope global | awk '{split($4, a, "/"); print a[1]; exit}')
api PUT /api/network "{\"ip_mode\":\"existing\",\"ipv4\":\"$IP\"}" | jq -e ".ipv4 == \"$IP\"" >/dev/null ||
	fail "PUT /api/network"
wait_for 60 '.server.state == "serving" and .server.ipv4.listening == true' "serving on the own address"

# The test is only worth something while chronyd's descriptors are unreadable here.
PID=$(chronyd_pid)
docker exec "$APP" sh -c "ls /proc/$PID/fd" >/dev/null || fail "chronyd (pid $PID) not found in the container"
if [ -n "$(docker exec "$APP" sh -c "for f in /proc/$PID/fd/*; do readlink \$f; done; true")" ]; then
	fail "chronyd's descriptors are readable; this is not the container PK95 Core starts"
fi
echo "ok: chronyd's descriptors are unreadable, as on a real installation"

# Our own chronyd is not a foreign one: the address check runs every minute and must leave it alone.
i=0
while [ "$i" -lt 150 ]; do
	sleep 5
	i=$((i + 5))
	now=$(chronyd_pid)
	[ "$now" = "$PID" ] || fail "chronyd was restarted after ${i}s (pid $PID -> $now)"
done
if docker logs "$APP" 2>&1 | grep 'another process'; then
	fail "the app took its own chronyd for another process"
fi
api GET /api/status | jq -e '.server.state == "serving" and .chronyd.restarts == 0' >/dev/null || fail "not serving"
api GET "/api/network/check?ip=$IP&mode=existing" | jq -e '.ok == true and .port_in_use == false' >/dev/null ||
	fail "network/check refuses the app's own address"
echo "ok: chronyd kept running through the address checks (150s)"

# A real second chronyd on the same address is still found while ours runs.
docker run -d --name "$OTHER" --network host --entrypoint chronyd "$IMAGE" -d -x -f /dev/null \
	"port 123" "bindaddress $IP" "allow" "cmdport 0" "bindcmdaddress /" "pidfile /tmp/other.pid" >/dev/null
sleep 2
[ "$(sockets_on_ip)" -eq 2 ] || fail "expected the other chronyd to share $IP:123"
wait_for 90 '.server.state == "port_in_use" and .server.ipv4.listening == false' "withdrawn from the held address"
[ "$(sockets_on_ip)" -eq 1 ] || fail "still bound next to the other chronyd"
api GET "/api/network/check?ip=$IP&mode=existing" | jq -e '.ok == false and .port_in_use == true' >/dev/null ||
	fail "network/check accepts a held address"

docker rm -f "$OTHER" >/dev/null
wait_for 90 '.server.state == "serving" and .server.ipv4.listening == true' "serving again after the other chronyd stopped"
echo "container smoke test passed"
