# PK95 Time – HTTP API

Status: **agreed with the master session** (FREIGABE 2026-12-08). Changes to the contract go to the master session
before they are made. Design and reasons: `docs/design.md`.

PK95 Time is an NTP server for the LAN. It runs chrony in the container, serves NTP on its own LAN address and
exposes one JSON admin API for the PK95 Core module `time` (app protocol v1, see `PK95Core/docs/app-protocol.md`).
There is no own web UI and no own NTP implementation. Default listen address `0.0.0.0:8123` (`PK95TIME_LISTEN`).
The container runs with `network_mode: host`.

## Conventions

The same as PK95 DynDNS and PK95 File:

- Request and response bodies are JSON (`Content-Type: application/json`).
- Timestamps are Unix **milliseconds** (integers). `0` means "never/none". Clock values are floats with their unit
  in the name: `offset_ms`, `rms_offset_ms`, `frequency_ppm`, `poll_s`, `last_rx_s` (same names as the `time` object
  of PK95 AD 1.4).
- Errors: `{"error": "German message"}` with a fitting status. Validation errors are
  `422 {"error": "Bitte Eingaben prüfen.", "fields": {"<field>": "German message"}}`. Field names are JSON keys,
  nested as `ratelimit.burst`, `allow.2`.
- `401` without a valid token, `404` unknown source, `413` body over 1 MiB, `415` writing request with a body but
  without `Content-Type: application/json`. Routes without payload accept no body, `{}` and `[]`.
- Sources are identified by an integer `id`.
- Response times: `/api/status`, `/api/dashboard` and `/api/client-setup` answer from a snapshot that a background
  poller refreshes every 10 s (no `chronyc` call per request, under 1 s). `/api/stats` answers within 3 s for `90d`.
- Example values in this file come only from documentation ranges (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24,
  2001:db8::/32) and `example.com` / `muster.internal`. The public NTP hostnames are the real names of the presets.

## Authentication

**Core mode** (`PK95_CORE_MODE=1`): every `/api/*` and `/core/*` route except `GET /core/health` needs
`Authorization: Bearer <PK95_CORE_TOKEN>` (`subtle.ConstantTimeCompare`; tokens shorter than 32 chars never match).

**Standalone:** `Authorization: Bearer <PK95TIME_TOKEN>` (at least 32 chars). Without `PK95TIME_TOKEN` only
`/core/health` answers.

**Own web interface** (`PK95_UI_PASSWORD` or `PK95_UI_PASSWORD_HASH` set, any mode): `/api/*` also accepts the
interface's session cookie `pk95time_session` (from `POST /login`). With a session, `GET`/`HEAD` need nothing more;
every other method needs the session's CSRF token in `X-CSRF-Token`, else `403 {"error": "Die Sitzung ist abgelaufen
oder das Formular veraltet. Bitte die Seite neu laden."}`. A bearer token always works as before; `/core/*` takes
only the bearer token. The interface itself answers `/`, `/sources`, `/clients`, `/client-setup`, `/settings`,
`/account`, `/login`, `/logout`, `/login/passkey*`, `/account/*`, `/ui/*` and `/static/*`; without a password these
paths behave as before (404). With the interface, a browser (`Accept: text/html`) opening any other path outside
`/api/` and `/core/` gets a German error page in PK95 Design (404); the interface's own errors are pages too (419 for an
expired form, 429 after too many failed logins, 500). `/api/*` and `/core/*` keep answering JSON. Passkeys (`/login/passkey*`, `/account/passkeys*`) follow ui-kit/README.md → "Passkeys"
of PK95 Core 1.38.0 and answer `404 {"error": …}` without a usable `PK95_UI_URL`.

The login limit (five failures in 15 minutes) counts per peer address. Only when the peer is in
`PK95_TRUSTED_PROXIES` (IPs or CIDRs, empty by default, ignored in Core mode) does it take the rightmost address in
`X-Forwarded-For` that is not such a proxy; a missing or invalid header leaves the peer address.

**Demo** (`PK95_DEMO=1`, ignored in Core mode; ui-kit/README.md → "Demo mode" of PK95 Core 1.39.0): the interface
is on with user `demo` and password `pk95-demo-2026`, the API answers from fakes (internal/demo) with the same shapes.
The demo is read-only: every request other than `GET` and `HEAD`, on any path and with any credentials, answers
`403 {"error": "In der Demo nicht möglich."}`, except `POST /login`, `POST /logout` and `POST /api/sources/test`
(`demo.AllowedWrites`). `GET /account/passkeys` answers `[]`, `GET /account/passkeys/options` the same 403,
`GET /login/passkey/options` 404.

## Core protocol routes

- `GET /core/health` → `200 {"ok": true, "version": "1.0.0", "state": "serving"}` as soon as the API serves requests
  (database open and migrated), also while chronyd is down or the server is not set up. `state` is `server.state`
  from `/api/status`. `503 {"ok": false, "version": "1.0.0", "error": "Datenbank antwortet nicht."}` when the
  database does not answer.
- `GET /core/manifest` → below.
- `POST /core/backup/prepare` → `204`. SQLite `wal_checkpoint(TRUNCATE)`, then chronyd is stopped cleanly so it
  writes the drift file and its dump (`chronyd.state: backup`). Core stops the container right after; if it does not
  within 10 minutes, chronyd starts again.

### Manifest

```json
{
  "id": "time",
  "name": "PK95 Time",
  "version": "1.0.0",
  "protocol": 1,
  "icon": "clock",
  "menu": [
    { "key": "overview", "label": "Übersicht", "icon": "clock" },
    { "key": "sources", "label": "Zeitquellen", "icon": "signal" },
    { "key": "clients", "label": "Clients", "icon": "list" },
    { "key": "client-setup", "label": "Clients einrichten", "icon": "info" },
    { "key": "settings", "label": "Einstellungen", "icon": "cog" }
  ],
  "capabilities": ["events", "backup"],
  "events": ["time.synced", "time.unsynced", "time.source_unreachable", "time.source_reachable",
             "time.offset_high", "time.offset_ok", "time.port_in_use", "time.serving", "time.ip_conflict"]
}
```

The network setup (own IP address) is a wizard on the `overview` page while `server.state` is `unconfigured`, like
`server` in PK95 File, and later a section of `settings`.

### Events

Sent once per state change, never per check. Buffered and retried for up to one hour like the other apps.

| type | severity | when | `data` |
|---|---|---|---|
| `time.synced` | info | a remote source is selected again after `time.unsynced` (not at the first sync after start) | `reference`, `stratum`, `offset_ms`, `down_minutes` |
| `time.unsynced` | critical | no remote source selected for `unsync_grace_minutes` (default 10); the server keeps answering from the local fallback (`local`) or not at all (`unsynced`) | `state`, `last_sync_at` |
| `time.source_unreachable` | warning | a configured source has had no answer for `source_unreachable_minutes` (default 30; a pool or preset counts as unreachable when none of its servers answers) | `source_id`, `source`, `last_rx_at` |
| `time.source_reachable` | info | first answer after `time.source_unreachable` | `source_id`, `source`, `down_minutes` |
| `time.offset_high` | warning | \|offset\| of the host clock above `offset_warn_ms` (default 100) in 3 checks in a row | `offset_ms`, `threshold_ms`, `reference` |
| `time.offset_ok` | info | back below 80 % of the threshold after `time.offset_high` | `offset_ms` |
| `time.port_in_use` | critical | chronyd cannot bind 123/udp on a server address, or another process also holds that address's 123/udp (checked at every start and every 60 s) | `ip`, `family`, `holder` (process name if visible, else `""`) |
| `time.serving` | info | the server answers on all its addresses again after `time.port_in_use` or a missing IP | `ipv4`, `ipv6` |
| `time.ip_conflict` | critical | `ip_mode: managed` and another host answers ARP/NDP for the server address | `ip`, `mac` |

Example:

```json
{
  "type": "time.port_in_use",
  "severity": "critical",
  "title": "Zeitserver: Port 123 auf 192.0.2.123 belegt",
  "body": "Ein anderer Dienst hält Port 123/udp. PK95 Time gleicht die Uhr weiter ab, beantwortet aber keine Anfragen, bis der Port frei ist.",
  "data": { "ip": "192.0.2.123", "family": "ipv4", "holder": "" },
  "occurred_at": "2026-12-08T10:41:00Z"
}
```

## Status and dashboard

### `GET /api/status`

```json
{
  "version": "1.0.0",
  "core_mode": true,
  "started_at": 1765188000000,
  "chronyd": { "state": "running", "pid": 41, "since": 1765188001000, "restarts": 0, "last_exit": "",
               "version": "4.6.1", "clock_control": false },
  "server": {
    "state": "serving",
    "message": "",
    "ip_mode": "managed",
    "interface": "eth0",
    "ipv4": { "address": "192.0.2.123", "present": true, "listening": true, "error": "" },
    "ipv6": { "address": "2001:db8:5:1::123", "present": true, "listening": true, "error": "" }
  },
  "sync": {
    "state": "synced",
    "synchronized": true,
    "reference": "ptbtime1.ptb.de",
    "reference_ip": "198.51.100.17",
    "reference_id": "C6336411",
    "stratum": 2,
    "offset_ms": 0.412,
    "last_offset_ms": 0.038,
    "rms_offset_ms": 0.121,
    "frequency_ppm": -12.304,
    "residual_freq_ppm": 0.002,
    "skew_ppm": 0.041,
    "root_delay_ms": 18.2,
    "root_dispersion_ms": 0.9,
    "update_interval_s": 1031.4,
    "leap": "normal",
    "last_sync_at": 1765191540000,
    "since": 1765188065000
  },
  "now": "2026-12-08T11:00:00.123Z",
  "warnings": []
}
```

- `chronyd.state`: `starting` | `running` | `restarting` (backoff 5 s … 5 min) | `stopped` | `backup`.
  `clock_control` is always `false`: chronyd runs with `-x`, as in PK95 AD (an unprivileged LXC cannot set the clock;
  the Proxmox host does). chronyd still tracks the host clock's offset and frequency and serves corrected time.
- `server.state`:
  - `unconfigured`: no server address yet. chronyd runs as a client only (`port 0`), so `sync` is already valid.
  - `serving`: chronyd answers on every configured address.
  - `port_in_use`: 123/udp on at least one address is held by another process (`ipv4.error`/`ipv6.error` say which).
    The app keeps running and syncing, retries every 60 s and sends `time.port_in_use` once.
    This also covers a second NTP server on the same address: chronyd binds with `SO_REUSEPORT`, so a bind would
    succeed and the kernel would split the requests between the two servers. The app therefore reads
    `/proc/net/udp` and `/proc/net/udp6` before every chronyd start and every 60 s; a socket on `<address>:123` that
    does not belong to its own chronyd marks the address as held. A held address is left out of chrony's
    `bindaddress` (`listening: false`), its `error` is „Auf 192.0.2.10 beantwortet schon ein anderer Dienst Port 123
    (z. B. der Zeitdienst von PK95 AD). PK95 Time braucht eine eigene Adresse.“, and the app serves on it again by
    itself once the other socket is gone.
  - `ip_missing`: `ip_mode: existing` and the address is not on any interface, or `managed` and adding it failed.
  - `ip_conflict`: `managed` and another host answers for the address; the address is not used.
  - `disabled`: `server.enabled` is `false` (client only).
- `server.ipv4` is always an object; before setup its `address` is `""` and `present`/`listening` are `false`.
  `server.ipv6` is `null` when no IPv6 address is configured.
- `sync.state`: `starting` (first 5 min after start, no event) | `synced` (a remote source is selected) |
  `local` (no remote source; answering from the local fallback `local stratum 10 orphan`) | `unsynced` (no source,
  no fallback).
- `sync.offset_ms`: the host clock's offset to true time as chronyd estimates it ("System time" of
  `chronyc tracking`, positive = the clock is ahead). With `-x` it does not shrink by itself; it shows how well the
  Proxmox host keeps its clock. `rms_offset_ms` is the jitter shown in the UI.
- `sync.leap`: `normal` | `insert` | `delete` | `unsynchronised`.
- `now`: the app's clock (ISO 8601 UTC, ms), so Core can show the skew to its own clock as for PK95 AD.
- `warnings[]`: objects `{"level": "critical", "code": "port_in_use", "message": "German text"}`, critical ones
  first. `level`: `critical` | `warning`. `code`: `port_in_use`, `ip_missing`, `ip_conflict` (critical, from
  `server.state`), `chronyd` (critical: `chronyd.state` is `restarting` or `stopped`; the message carries the last
  exit), `unsynced` (critical), `local`, `offset_high`, `source_unreachable`, `few_sources` (fewer reachable sources
  than `min_sources`), `mixed_smear` (a leap-smearing source such as Google next to non-smearing ones).

### `GET /api/dashboard`

The figures for Core's overview page in one cheap call (from the last poll, at most 10 s old).

```json
{
  "sync": { "state": "synced", "reference": "ptbtime1.ptb.de", "stratum": 2, "offset_ms": 0.412,
            "rms_offset_ms": 0.121, "last_sync_at": 1765191540000 },
  "server": { "state": "serving", "ipv4": "192.0.2.123", "ipv6": "2001:db8:5:1::123" },
  "sources": { "total": 3, "reachable": 3, "selected": 1 },
  "clients": { "active_24h": 27, "requests_24h": 41230, "dropped_24h": 12 },
  "warnings": []
}
```

`server.ipv4` and `server.ipv6` are `""` while not set. `warnings` as in `/api/status`.

## Network (own server address)

Port 123 on the host may already be held (another chronyd on `0.0.0.0:123`), so PK95 Time serves NTP only on its own
address, as PK95 File does for SMB. chrony gets `bindaddress <ipv4>` and `bindaddress <ipv6>`; the API stays on
`PK95TIME_LISTEN`.

### `GET /api/network`

```json
{
  "ip_mode": "managed",
  "ipv4": "192.0.2.123",
  "ipv6": "2001:db8:5:1::123",
  "dns_name": "zeit.muster.internal",
  "defaults": {
    "interface": "eth0",
    "subnet4": "192.0.2.0/24",
    "prefixes6": ["2001:db8:5:1::/64"],
    "host_ips": ["192.0.2.20", "2001:db8:5:1::10", "192.0.2.10"],
    "ipv4": "192.0.2.123",
    "ipv4_source": "env",
    "existing_ipv4": "192.0.2.20"
  }
}
```

- Before setup `ipv4`, `ipv6` and `dns_name` are `""` and `ip_mode` is `managed`.
- `dns_name` is set only here (`PUT /api/network`); `/api/client-setup` shows it. The app never creates DNS records
  (Core offers a button for PK95 DNS).
- `defaults.ipv4`: `PK95TIME_DEFAULT_IP` if the operator set it (Core setting), otherwise the first of the next
  10 addresses after the LXC's `eth0` address that is not in `host_ips` and passes `arping -D`; `""` if none.
  `ipv4_source`: `env` | `probe` | `""`. There is no IPv6 suggestion (the user picks one inside `prefixes6`).
- `host_ips`: addresses the LXC already has. `managed` must not use them; `existing` must use one of them. The LXC's
  main address (the one on the default route) comes last: other services in the LXC (e.g. PK95 AD) usually already
  answer NTP there.
- `existing_ipv4` (since 1.0.2): the suggestion for `ip_mode: existing`: the first IPv4 address in `host_ips` that is
  not the main address and on which no other process holds 123/udp; `""` if there is none. Use this instead of
  `host_ips[0]`.
- `prefixes6`: on-link IPv6 prefixes of the interface (global and ULA; no link-local, no temporary addresses).

### `GET /api/network/check?ip=192.0.2.123&mode=managed`

`200 {"ip": "192.0.2.123", "ok": false, "port_in_use": false, "message": "Die Adresse 192.0.2.123 ist im Netz bereits vergeben (MAC bc:24:11:…)."}`.

- `managed`, IPv4: valid, inside `subnet4`, not network/broadcast, not in `host_ips`, no answer to `arping -D` (2 s).
- `managed`, IPv6: inside one of `prefixes6`, not in `host_ips`, not the subnet-router anycast address, no answer to
  a neighbour solicitation (2 s). The kernel's own DAD runs again when the address is added (`dadfailed` →
  `ip_conflict`).
- `existing`: the address is configured on an interface of the LXC.
- In every mode the check also tries whether 123/udp on that address is free. If not: `ok` stays as above,
  `port_in_use: true`, `message` „Port 123 auf 192.0.2.123 ist belegt.“ – the address can be saved, the
  server then starts in `port_in_use`.
- Since 1.0.2: if another process already has a socket on `<address>:123` (read from `/proc/net/udp`/`udp6`, not
  a test bind – see `port_in_use` above), the address is refused: `ok: false`, `port_in_use: true`, `message`
  „Auf 192.0.2.10 beantwortet schon ein anderer Dienst Port 123 (z. B. der Zeitdienst von PK95 AD). PK95 Time
  braucht eine eigene Adresse.“

### `PUT /api/network`

```json
{ "ip_mode": "managed", "ipv4": "192.0.2.123", "ipv6": "", "dns_name": "zeit.muster.internal" }
```

→ `200` the network object. `PUT` takes a partial object; missing keys stay unchanged (the merged object must still
be valid, so `ipv4` is required before setup). When `ip_mode`, `ipv4` or `ipv6` change, the app rewrites the chrony
configuration and restarts chronyd (a few seconds without NTP answers; measurements survive through chrony's dump
directory). A change of `dns_name` alone is only stored: no restart. In `managed` mode an old address is removed and the
new one added (`ip addr replace`, gratuitous ARP / unsolicited neighbour advertisement).

| field | rule |
|---|---|
| `ip_mode` | `managed` (default: the app adds the address(es) to `defaults.interface` and removes them on a clean stop) \| `existing` (the operator configured them in Proxmox, e.g. `net1`; the app only binds) |
| `ipv4` | required; as in `network/check` |
| `ipv6` | optional (`""` = IPv4 only); as in `network/check` |

Since 1.0.2 a new `ipv4`/`ipv6` on which another process already answers 123/udp (see `network/check`) is refused
with `422`, `fields.ipv4` / `fields.ipv6` = the message above. The address already saved is not re-checked here, so
a held current address does not block other changes (e.g. `dns_name`); the status shows it as `port_in_use`.
| `dns_name` | optional FQDN (lowercase, labels `a-z0-9-`); only shown in `client-setup`. The app does not create DNS records. |

`DELETE /api/network` → `204`: removes a `managed` address and goes back to `unconfigured` (client only).

## Sources

### Source object

```json
{
  "id": 2,
  "kind": "preset",
  "preset": "ptb",
  "address": "",
  "name": "PTB (amtliche Zeit Deutschlands)",
  "nts": false,
  "iburst": true,
  "prefer": true,
  "max_sources": 0,
  "min_poll": 6,
  "max_poll": 10,
  "enabled": true,
  "state": "ok",
  "servers": [
    { "name": "ptbtime1.ptb.de", "address": "198.51.100.17", "state": "selected", "stratum": 1,
      "poll_s": 1024, "reach": 255, "last_rx_s": 33, "offset_ms": 0.218, "error_ms": 3.1,
      "samples": 12, "std_dev_ms": 0.094, "freq_ppm": 0.003, "skew_ppm": 0.021, "nts": null }
  ],
  "created_at": 1765188000000,
  "updated_at": 1765188000000
}
```

- `kind`: `pool` (one name, several servers; `max_sources` 1–16, default 4) | `server` (one host or IP) |
  `preset` (a named set of servers from `GET /api/sources/presets`; `address` is `""`).
- `state`: `ok` (at least one server reachable) | `unreachable` | `pending` (no answer yet) | `disabled` |
  `nts_failed` (NTS key exchange failed, the source is not used).
- `servers[]`: live data from `chronyc -c -N sources`, `sourcestats` and `authdata`, one row per resolved server.
  `state`: `selected` | `candidate` | `outlier` | `falseticker` | `unusable` | `unreachable`. `reach` is the 8-bit
  reach register (255 = the last 8 polls answered). `offset_ms` is the adjusted last sample, positive = the source
  is ahead; `error_ms` its error margin. `last_rx_s` is `null` while the server has never answered. `nts`: `null` without NTS, otherwise
  `{"ok": true, "cookies": 8, "ke_failures": 0}`.

### Routes

- `GET /api/sources` → `{"items": [source, …], "min_sources": 1}`
- `POST /api/sources` → `201` source
  ```json
  { "kind": "pool", "address": "de.pool.ntp.org", "iburst": true, "max_sources": 4 }
  ```
- `GET /api/sources/{id}` → source
- `PUT /api/sources/{id}` → source. `kind` and `preset` cannot change (`422`).
- `DELETE /api/sources/{id}` → `204`. `409 {"error": "Die letzte Zeitquelle kann nicht gelöscht werden."}` for the
  last enabled source.
- `POST /api/sources/test` → probes a host without adding it (`chronyd -Q`, at most 10 s), body
  `{"address": "time.cloudflare.com", "nts": true}` →
  `200 {"ok": true, "address": "203.0.113.40", "stratum": 3, "offset_ms": 1.2, "delay_ms": 14.8, "nts": true, "message": ""}`
  or `{"ok": false, "message": "Keine Antwort von time.example.com (Zeitüberschreitung)."}`. One test per 5 s (`429`).
  `address` follows the rules of a `server` source (hostname or IP; no loopback, unspecified, multicast or zoned
  address) and is checked first: an invalid address answers `422` before the rate limit.

Source changes are written to chrony's `sourcedir` and take effect with `chronyc reload sources` (no restart, no gap).

| field | rule |
|---|---|
| `kind` | `pool` \| `server` \| `preset` |
| `address` | `pool`/`server`: hostname (FQDN, IDN as punycode) or IP address; not one of the server's own addresses; unique. `preset`: empty |
| `preset` | `preset` only: a known preset id; each preset at most once |
| `name` | optional label, at most 60 chars; default the address or the preset's name |
| `nts` | bool, default `false`; for `preset` only if the preset says `nts: true` |
| `iburst` | bool, default `true` |
| `prefer` | bool, default `false` |
| `max_sources` | `pool` only, 1–16, default 4 |
| `min_poll` / `max_poll` | 4–17 (log2 seconds), `min_poll` ≤ `max_poll`, defaults 6 / 10 |
| `enabled` | bool, default `true`; `false` on the last enabled source → `422` on `enabled` |
| count | at most 20 sources (`422` on `kind`) |

### `GET /api/sources/presets`

Static per app version.

```json
[
  { "id": "ptb", "name": "PTB (amtliche Zeit Deutschlands)", "pool": false,
    "servers": ["ptbtime1.ptb.de", "ptbtime2.ptb.de", "ptbtime3.ptb.de"],
    "nts": false, "smear": false, "help": "Gesetzliche Zeit für Deutschland, Stratum 1." },
  { "id": "cloudflare", "name": "Cloudflare", "pool": false, "servers": ["time.cloudflare.com"],
    "nts": true, "smear": false, "help": "Anycast, unterstützt NTS." },
  { "id": "google", "name": "Google", "pool": false,
    "servers": ["time1.google.com", "time2.google.com", "time3.google.com", "time4.google.com"],
    "nts": false, "smear": true, "help": "Verschmiert Schaltsekunden. Nicht mit anderen Quellen mischen." },
  { "id": "pool-de", "name": "NTP-Pool Deutschland", "pool": true, "servers": ["de.pool.ntp.org"],
    "nts": false, "smear": false, "help": "Freiwillige Server, wechseln laufend." }
]
```

Whether the PTB servers answer NTS is verified before 1.0 (then `nts: true`). On first start the app creates the
sources `pool-de` and `ptb`; `min_sources` is 1. Up to 1.0.0 the `ptb` preset was called „PTB Braunschweig“; at
the first start of 1.0.1 a `ptb` source that still has exactly that name gets the new one (once; names the user
chose stay).

## Server (NTP for the clients)

### `GET /api/server` / `PUT /api/server`

`PUT` takes a partial object; missing keys stay unchanged.

```json
{
  "enabled": true,
  "allow": ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"],
  "deny": [],
  "ratelimit": { "enabled": true, "interval": 3, "burst": 8, "leak": 2 },
  "local": { "enabled": true, "stratum": 10, "orphan": true },
  "nts": { "enabled": false }
}
```

| field | rule |
|---|---|
| `enabled` | bool; `false` = client only (`port 0`), `server.state: disabled` |
| `allow` / `deny` | each 0–50 CIDRs (IPv4 or IPv6); a bare address counts as /32 or /128; no duplicates. `deny` wins over `allow`. Empty `allow` while `enabled` → `422` |
| `ratelimit.enabled` | bool (chrony `ratelimit`) |
| `ratelimit.interval` | -4–12 (log2 s, minimum average interval between answers per client) |
| `ratelimit.burst` | 1–255 |
| `ratelimit.leak` | 0–4 (log2 of 1/n answers still sent to a rate-limited client) |
| `local.enabled` | bool: answer from the local clock when no source is reachable |
| `local.stratum` | 1–15, default 10 |
| `local.orphan` | bool (chrony `orphan`) |
| `nts.enabled` | reserved; `true` answers `422` in 1.0 („NTS für Clients folgt in einer späteren Version.“) |

`allow`/`deny` take effect at runtime (`chronyc allow`/`deny`); `ratelimit`, `local` and `enabled` restart chronyd.
The answer is the full server object plus `"restarted": true|false`.

## Clients

From `chronyc -c clients` (polled every 60 s; counters are kept in the database across chronyd restarts).

### `GET /api/clients?hours=24&search=`

```json
{
  "items": [
    { "address": "192.0.2.51", "name": "pc-01.muster.internal", "family": "ipv4",
      "requests": 1440, "dropped": 0, "interval_s": 64, "requests_total": 98211, "dropped_total": 3,
      "first_seen_at": 1764500000000, "last_seen_at": 1765191590000, "last_seen_s": 10 }
  ],
  "total": 27,
  "hours": 24
}
```

- `hours`: 1–720, the window for `requests`/`dropped` and for which clients are listed (seen in that window).
- `dropped`: requests not answered because of the rate limit (chrony "Drop").
- `interval_s`: average interval between the client's requests (chrony "Int", 2^n s).
- `name`: reverse DNS, only with `resolve_client_names`, cached for 1 h; otherwise `""`.
- `search`: substring of `address` or `name`, ignoring case. `total` is the number of clients after the filter.

`DELETE /api/clients` → `204`: clears the stored counters.

## Statistics

### `GET /api/stats?range=24h`

`range`: `24h` (5-minute points) | `7d` (hourly) | `30d` (hourly) | `90d` (daily).

```json
{
  "range": "24h",
  "offset": [ { "at": 1765105200000, "offset_ms": 0.398, "rms_offset_ms": 0.12, "frequency_ppm": -12.3,
                "stratum": 2, "state": "synced" } ],
  "requests": [ { "at": 1765105200000, "requests": 1712, "dropped": 0, "clients": 25 } ]
}
```

`offset` is sampled every minute from `chronyc tracking` and averaged per point; `state` is the worst state in the
interval. `requests` is the sum per point (`clients`: distinct clients). Kept for `stats_days`.

## Client setup

### `GET /api/client-setup`

What Core needs to render the per-system instructions (Windows `w32tm`, GPO, Linux chrony/timesyncd, macOS,
Proxmox, FRITZ!Box, DHCP option 42). The texts themselves live in Core.

```json
{
  "ready": true,
  "message": "",
  "ipv4": "192.0.2.123",
  "ipv6": "2001:db8:5:1::123",
  "dns_name": "zeit.muster.internal",
  "port": 123,
  "nts": false,
  "allow": ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"],
  "stratum": 2,
  "synchronized": true
}
```

`ready` is `false` (with a German `message`) unless `server.state` is `serving`.

## Settings

### `GET /api/settings` / `PUT /api/settings`

`PUT` takes a partial object.

```json
{
  "min_sources": 1,
  "offset_warn_ms": 100,
  "unsync_grace_minutes": 10,
  "source_unreachable_minutes": 30,
  "stats_days": 90,
  "resolve_client_names": false
}
```

| field | rule |
|---|---|
| `min_sources` | 1–5 (chrony `minsources`) |
| `offset_warn_ms` | 1–60000 |
| `unsync_grace_minutes` | 1–1440 |
| `source_unreachable_minutes` | 5–1440 |
| `stats_days` | 7–365 |
| `resolve_client_names` | bool |

## Needed from PK95 Core (proposed)

- Catalog `catalog/time.yaml`:

```yaml
id: time
name: PK95 Time
summary: Zeitserver (NTP, chrony) für das LAN mit eigenen Zeitquellen, Client-Übersicht und Anleitungen für Windows, Linux, macOS und Router. Braucht eine eigene IP-Adresse im LAN.
image: ghcr.io/philippkuhlmann/pk95-time
tag: latest
port: 8123
icon: clock
module: time
health: /core/health
network_mode: host
cap_add: [NET_ADMIN, NET_RAW]   # own address on eth0, arping / NDP (DAD); no SYS_TIME (chronyd -x)
volumes:
  - name: data
    target: /var/lib/pk95time    # SQLite, chrony.conf, sources.d, driftfile, dump directory
env:
  PK95TIME_LISTEN: 0.0.0.0:8123
  PK95TIME_DATA_DIR: /var/lib/pk95time
  PK95TIME_DEFAULT_IP: "{setting:time_default_ip|}"
```

- Module `time` with the pages from the manifest; the network wizard on `overview` while `server.state` is
  `unconfigured` (pre-filled from `GET /api/network` → `defaults`, validated with `GET /api/network/check`).
- Optional: create the A/AAAA record for `dns_name` in PK95 DNS or PK95 AD after `PUT /api/network`.
