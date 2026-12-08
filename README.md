# PK95 Time

Interner Zeitserver für das Heimnetz: Die App betreibt [chrony](https://chrony-project.org/) als NTP-Server, holt die
Zeit von öffentlichen Quellen (PTB, NTP-Pool, Cloudflare mit NTS …) und gibt sie an die Geräte im LAN weiter. Sie
läuft als App unter [PK95 Core](https://github.com/PhilippKuhlmann/pk95core) (Modul „Zeit“) oder eigenständig, dann
nur mit API.

- Image: `ghcr.io/philippkuhlmann/pk95-time` (amd64 und arm64)
- API: Port 8123, Beschreibung in [docs/api.md](docs/api.md), Aufbau in [docs/design.md](docs/design.md)
- Netzwerk: `network_mode: host` mit `NET_ADMIN` und `NET_RAW`; der NTP-Server bekommt eine eigene Adresse im LAN
  (Port 123/udp)

## Funktionsumfang

- **Zeitquellen:** Vorlagen für PTB (amtliche Zeit Deutschlands), NTP-Pool Deutschland, Cloudflare (NTS) und Google (verschmierte
  Schaltsekunden), dazu eigene Server und Pools. Je Quelle NTS, `iburst`, `prefer` und Abfrageintervall. Eine Quelle
  lässt sich vor dem Anlegen testen (Erreichbarkeit, Stratum, Abweichung, Laufzeit, NTS). Änderungen gelten ohne
  Neustart von chronyd.
- **Server-Adresse:** eigene IPv4-Adresse (und optional IPv6) für den NTP-Server, entweder von der App angelegt
  („verwaltet“, mit Prüfung auf Adresskonflikte per ARP bzw. Neighbor Discovery) oder schon im LXC vorhanden. Bis die
  Adresse eingerichtet ist, läuft chronyd nur als Client.
- **Zugriff:** erlaubte und gesperrte Netze (Vorgabe: private IPv4-Netze, ULA und Link-Local), Ratenbegrenzung,
  lokaler Stratum als Rückfall, wenn keine Quelle erreichbar ist.
- **Clients:** Liste der Geräte, die die Zeit abfragen, mit Anfragen, verworfenen Anfragen und Intervall; Namen
  optional per Reverse-DNS.
- **Statistik:** Abweichung, Frequenz und Anfragen für 24 Stunden, 7, 30 und 90 Tage.
- **Clients einrichten:** Server-Adresse, DNS-Name und Bereitschaft für die Anleitung im Core-Modul.
- **Ereignisse an PK95 Core:** synchron / nicht synchron, Quelle nicht erreichbar / wieder erreichbar, Abweichung
  hoch / wieder normal, Port 123 belegt, Server aktiv, Adresskonflikt.

## Die Uhr gehört dem Proxmox-Host

Ein LXC teilt die Uhr mit dem Proxmox-Host und darf sie nicht stellen. chronyd läuft deshalb mit `-x`: Es misst die
Uhr gegen die Quellen, stellt sie aber nie, und gibt sie an die Clients weiter.

**Der Proxmox-Host holt seine Zeit direkt von externen Quellen, nie von PK95 Time.** Sonst entsteht eine Schleife:
PK95 Time gibt die Uhr des Hosts weiter, und der Host würde sich nach seiner eigenen Uhr richten. Auf dem Host
läuft dafür chrony (Vorgabe bei Proxmox VE) mit öffentlichen Servern, zum Beispiel in `/etc/chrony/chrony.conf`:

```
pool de.pool.ntp.org iburst
server ptbtime1.ptb.de iburst
```

Die Server-Adresse von PK95 Time muss **außerhalb des DHCP-Bereichs** des Routers liegen. Ist am LXC die Proxmox-Firewall
mit IP-Filter aktiv, muss die Adresse dort eingetragen sein (siehe `lxc-setup.md` von PK95 Core).

## Unter PK95 Core

PK95 Core startet den Container aus seinem Katalog (App `time`) und bedient ihn über das Modul „Zeit“. Core setzt
`PK95_CORE_MODE`, `PK95_CORE_URL` und `PK95_CORE_TOKEN`; mehr ist nicht zu tun. Die Server-Adresse wird im Modul
eingerichtet; der DNS-Name (z. B. `zeit.muster.internal`) wird dort nur angezeigt und in PK95 DNS angelegt.

## Eigenständig

```bash
echo "PK95TIME_TOKEN=$(openssl rand -hex 24)" > .env
docker compose up -d
```

Es gibt keine eigene Oberfläche; Adresse und Quellen werden über die API eingerichtet (`Authorization: Bearer <Token>`),
siehe [docs/api.md](docs/api.md). Ohne Token mit mindestens 32 Zeichen antwortet nur `/core/health`.

| Variable | Vorgabe | Bedeutung |
|---|---|---|
| `PK95TIME_LISTEN` | `0.0.0.0:8123` | Adresse der API |
| `PK95TIME_DATA_DIR` | `/var/lib/pk95time` | Datenbank, Drift-Datei und Messwerte von chrony |
| `PK95TIME_RUN_DIR` | `/run/pk95time` | Befehls-Socket von chronyd, temporäre Dateien |
| `PK95TIME_TOKEN` | – | API-Token (nur eigenständig, mindestens 32 Zeichen) |
| `PK95TIME_DEFAULT_IP` | – | Vorschlag für die Server-Adresse bei der Einrichtung |
| `PK95TIME_CHRONY_USER` | `_chrony` | Benutzer, unter dem chronyd läuft |
| `PK95TIME_CHRONYD`, `PK95TIME_CHRONYC` | `chronyd`, `chronyc` | Programme |

## Entwicklung

```bash
go test -race ./...
```

Go 1.26, reines Go ohne cgo (SQLite über `modernc.org/sqlite`). Die Tests laufen ohne chrony gegen nachgebaute
Ausgaben von `chronyc -c` (`internal/chrony/testdata`). Die CI startet zusätzlich die App mit dem echten chronyd
(`scripts/smoke.sh`). Code und Kommentare auf Englisch, Texte für Nutzer auf Deutsch. Beispielwerte nur aus
`example.com`, `muster.internal`, `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24` und `2001:db8::/32`.
Releases: Tag `vX.Y.Z` baut das Image und setzt `latest`.
