# PK95 Time – design

Status: version 1.0.0. The API contract is [api.md](api.md); this file records why the implementation looks the way
it does. Example values only from documentation ranges (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24,
2001:db8::/32) and `example.com` / `muster.internal`.

## 1. Shape

One Go binary (`pk95time`) supervises one `chronyd` in the same container and talks to it with `chronyc` over a Unix
socket. The binary owns all configuration: it renders `chrony.conf` and a sources file from SQLite, starts and
restarts chronyd, polls its state every 10 s and serves the API from that snapshot.

```
main.go              wiring, environment, shutdown
internal/config      environment, settings, server part, network, presets, validation
internal/store       SQLite (modernc.org/sqlite): kv, sources, clients, hits, samples
internal/chrony      chrony.conf rendering, chronyc client and CSV parsers, chronyd supervisor, source probe
internal/netcfg      own address: interface info, validation, conflict check, ip addr, /proc/net/udp
internal/monitor     the state machine: poll, status, warnings, events, statistics
internal/events      events to PK95 Core with a one-hour retry queue
internal/api         HTTP API (docs/api.md)
```

## 2. The clock belongs to the host: `chronyd -x`

An unprivileged LXC shares the kernel clock with the Proxmox host and has no `CAP_SYS_TIME`. chronyd therefore runs
with `-x`: it measures the clock against the sources and serves it, but never adjusts it. The Proxmox host keeps the
clock in sync from external sources (Proxmox VE ships chrony). **The host must never use PK95 Time as its source**:
PK95 Time serves the host's own clock, so the host would follow itself and drift freely while every status still
looked healthy. The README says this, and Core's `lxc-setup.md` should too.

Consequences:

- The offset that `/api/status` shows (`tracking` "System time") is the host clock against the sources. It is what
  the clients get, so it is the right figure to warn on (`offset_warn_ms`).
- chronyd still selects sources and computes stratum and leap status; `synchronized` means a remote source is
  selected (not the local reference `7F7F0101`).
- `local stratum N orphan` keeps answering from the host clock (marked with a high stratum) when no source is
  reachable. The status calls that `local`, and `time.unsynced` fires after `unsync_grace_minutes`.

## 3. chronyd invocation and configuration

`chronyd -d -x -r -f <data>/chrony/chrony.conf -u _chrony`

- `-d`: foreground, log to stderr. The supervisor reads stderr for the version line and for bind errors
  (`Could not open NTP socket on X`, fatal `Could not open NTP sockets`).
- `-r`: reload the measurement history from `dumpdir` on start, so a restart does not lose the sync state.
- `-u _chrony`: Debian's chrony user. The data and run directories are chowned to it; the data directory itself
  only gets search permission for others.

Rendered `chrony.conf`:

- `cmdport 0` and `bindcmdaddress <run>/chronyd.sock`: no UDP command port (port 323 may be taken on the host, and
  nothing outside the container needs it). chronyc uses the socket.
- `sourcedir <data>/chrony/sources.d`: the sources live in one file there and change with `chronyc reload sources`,
  without a restart.
- `bindaddress <ipv4>` and `bindaddress <ipv6>`. Without an IPv6 server address chronyd starts with `-4` (there is
  no config directive for it), so it opens no IPv6 socket at all: neither `[::]:123` nor `[::1]:123`. Then sources
  are also resolved and polled over IPv4 only. `port 0` while the server is not set up (client only).
- `allow` / `deny` from the server settings. A change is applied at runtime with `chronyc -m 'deny all' 'allow …'`
  where possible; changes that need a new config (ratelimit, local stratum, bind address) restart chronyd.
- `ratelimit interval I burst B leak L`, `local stratum N orphan`, `minsources`, `clientloglimit 8388608`,
  `driftfile`, `dumpdir`, `ntsdumpdir`, `leapseclist /usr/share/zoneinfo/leap-seconds.list` (when it exists).

## 4. Port 123 and the AD's chrony

The PK95 LXC may also run PK95 AD, whose Samba DC runs its own chrony (signed NTP for Windows clients) bound to the
LXC's address or the wildcard. PK95 Time therefore binds **only its own server address**, never the wildcard.

chronyd sets `SO_REUSEADDR`, `SO_REUSEPORT` and `IP_FREEBIND` on its server sockets, so a wildcard socket of another
chronyd does not block a specific address. If all server sockets still fail, chronyd exits fatally. The supervisor
reports that as `port_in_use`; the monitor then starts chronyd client-only (so the clock state stays visible) and
checks the port every minute with a bind probe (same socket options). When the probe says free, chronyd restarts as
a server; if it still cannot bind, the next restart backs off from 1 to 30 minutes. Whether a socket is
really listening comes from `/proc/net/udp` and `udp6` (address words in host byte order).

**Two servers on one address (1.0.2).** The same socket options cut the other way: `SO_REUSEPORT` lets a second
chronyd bind exactly the address another one already uses, and the kernel then load-balances incoming requests
between the two. With `ip_mode: existing` on the LXC's main address, half of the Windows clients' requests would
reach PK95 Time, which cannot sign them for the domain. chrony sets `SO_REUSEPORT` unconditionally on Linux for
every socket with a port (`socket.c`, "allow multiple instances to bind to the same port"); there is no directive to
turn it off. A test bind would succeed for the same reason, so the app looks at the sockets instead:

- `/proc/net/udp` and `udp6`: every socket whose local address is exactly `<address>:123` (v4-mapped entries in
  `udp6` count as IPv4; wildcard sockets do not count, see above).
- The sockets are counted. chronyd opens one server socket per `bindaddress`, and `SO_REUSEPORT` sockets each have
  their own line. On an address our chronyd was started on, one socket is ours and a second one is foreign; on any
  other address, and before a start (chronyd is not running then), every socket is foreign.
- 1.0.2 compared the socket inodes with the links in `/proc/<pid>/fd` of our chronyd instead. Reading them takes
  `CAP_SYS_PTRACE`, because chronyd drops its privileges. The container does not have it, so 1.0.2 took its own
  chronyd for a foreign one and restarted it every minute. The count needs no privilege, so the app behaves the same
  in the container and as full root.
- Limit of the count: if our chronyd has no socket on an address it was started on, a single foreign one there passes
  for ours. That is the case while chronyd is down (the check before the next start finds it), after a failed bind
  (reported as `port_in_use` through chronyd's log) and for a family without any network in `allow` (chronyd opens
  that socket only when a network is allowed; it would answer nobody there, so no requests are split).
- A held address is left out of `bindaddress`, the status shows `port_in_use` with the message, and
  `time.port_in_use` fires once. The check runs before every chronyd start and on every 60 s tick; when the other
  socket is gone, chronyd restarts with the address. `network/check` and `PUT /api/network` refuse a new address
  that is held (`422`).
- The wizard's suggestion for `existing` (`defaults.existing_ipv4`) skips the main address and held addresses, and
  `host_ips` lists the main address last.

Up to 1.0.1 the configuration bound the IPv6 socket to `::1` when no IPv6 server address was set, so `[::1]:123`
was shared with the AD's chrony in the same way (only reachable inside the LXC, but the same class of error). Since
1.0.2 chronyd runs with `-4` in that case and has no IPv6 socket; with an IPv6 server address it binds only that
address. So PK95 Time never binds `::1`, and there is nothing of its own to check there.

The fix on the AD side (bind its chrony to its own address) is not part of this app.

## 5. The server's own address

Like PK95 File, the NTP server gets an address of its own in the LXC's subnet, so clients and the DNS name never
depend on what else runs in the LXC.

- `managed`: the app adds the address to the default interface (`ip addr replace`) and removes it on change or
  delete. Before adding, duplicate address detection (`arping -D` for IPv4, `ndisc6` for IPv6) refuses addresses
  that someone else answers for; afterwards a gratuitous ARP announces it. Every 5 minutes the conflict check runs
  again; a conflicting managed address is removed and `time.ip_conflict` fires. IPv6 also watches the kernel's
  `dadfailed` flag (`/proc/net/if_inet6`).
- `existing`: the operator configured the address in Proxmox (e.g. `net1`); the app only checks that it is there.

Validation: IPv4 inside the interface's subnet, not network or broadcast; IPv6 inside one of the interface's
non-temporary prefixes, not the subnet-router anycast address; never loopback, link-local or multicast; an address
the LXC already has needs mode `existing`.

`dns_name` is set only through `PUT /api/network` and is only displayed; Core offers to create the record in PK95 DNS.

## 6. Polling and response times

The monitor polls every 10 s: `tracking`, `sources` (with `-N` for the configured names), `sourcestats`, `authdata`.
`/api/status`, `/api/dashboard` and `/api/client-setup` answer from that snapshot (no chronyc call per request). Once
a minute it stores a sample (offset, RMS offset, frequency, stratum, state) and reads `clients -r` (counters since
the last reset, so every poll is a delta).

## 7. Statistics storage

| table | content | kept |
|---|---|---|
| `samples` | one row per minute | `stats_days` (default 90) |
| `client_hits` | requests and drops per client and 5-minute bucket | 48 h |
| `client_hits_hourly` | the same per hour | `stats_days` |
| `clients` | per client: totals, first and last contact, interval | until not seen for `stats_days` |

`/api/stats` groups in SQL: 24 h in 5-minute steps, 7 and 30 days hourly, 90 days daily. The worst state of a step
wins. 90 days of minute samples are about 130 000 rows; the query stays well below the 3 s limit.

## 8. Source probe

`POST /api/sources/test` runs a one-shot chronyd that measures the server and exits:

```
chronyd -Q -t 10 -x -f /dev/null "server <addr> iburst maxsamples 4 [nts]" "logdir <tmp>" "log measurements"
        "port 0" "cmdport 0" "bindcmdaddress /" "pidfile <tmp>/pid"
```

The result comes from `measurements.log` (stratum, offset, delay of the last good sample). The endpoint is limited to
one probe every 5 s.

## 9. Testing

The unit tests run without chrony: `internal/chrony/testdata` holds synthetic `chronyc -c` output (CSV formats of
chrony 4.6) and a measurements log; the monitor and API tests use fakes for the network, the process and chronyc.
The CI job `smoke` (`scripts/smoke.sh`) starts the binary against the real chronyd of the runner: rendered config
accepted, client-only start, server on the runner's own address (mode `existing`), a probe against it, back to
client-only, clean shutdown. The job removes Ubuntu's AppArmor profile for `/usr/sbin/chronyd` first: it only allows
chrony's standard paths, so chronyd could not read a config in a temp directory. Inside the image chronyd runs under
the container's profile and is not affected; running the binary directly on an Ubuntu host would need the same step
or the data directory below `/var/lib/chrony`.

The CI job `container` (`scripts/smoke-container.sh`) runs the image like PK95 Core does: host network, root, Docker's
default capabilities plus `NET_ADMIN` and `NET_RAW`. It first makes sure that chronyd's descriptors are unreadable
there, then expects the same chronyd pid over at least two address checks, and finally starts a second chronyd on the
same address, which the app must find and give way to.

## 10. Demo mode

`PK95_DEMO=1` (ui-kit/README.md → "Demo mode" of PK95 Core 1.39.0) swaps every backend for a fake from
`internal/demo` and keeps the rest (monitor, API, interface, background jobs) as it is: `demo.Chronyc` answers the
chronyc commands as CSV from the sample data and from the sources in the store; `demo.Proc` stands in for the supervisor
and only lets the monitor write chrony.conf; `demo.Net` validates addresses with the real rules and knows the taken
addresses of the demo LAN; `demo.Prober` and `demo.Resolve` replace the source test and reverse DNS; events only go to
the log. The data are Core's `app/Demo/Apps/TimeDemo.php`, taken as they are (the Muster GmbH LAN 192.168.10.0/24,
`muster.internal` and documentation ranges). `demo.Seed` writes them into a store in a fresh
temporary directory before the monitor starts, with 12 days of samples and client counters relative to the start; the
directory is removed at the stop, the data volume is never opened. `TestDemo` in `main_test.go` runs the real `run()`
with trap programs on `PATH` and recording DNS and HTTP clients and fails if anything goes out or lands in the volume.

The demo is read-only, because a public demo must not be defaced or emptied by its visitors. `demo.ReadOnly` wraps the
finished handler in `main.go` and refuses everything but `GET`, `HEAD` and the exact routes in `demo.AllowedWrites`
(deny by default: a new route is locked until it is listed there with a reason). `checkReadOnly` in `main_test.go`
walks `api.Routes()` and the interface's paths with every writing method and compares the data before and after.
