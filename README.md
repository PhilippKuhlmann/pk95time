# PK95 Time

Zeitserver für das Heimnetz und kleine Büros: PK95 Time betreibt [chrony](https://chrony-project.org/) als NTP-Server,
holt die Zeit von öffentlichen Quellen (PTB, NTP-Pool, Cloudflare mit NTS …) und gibt sie an Rechner, Server, NAS und
Router im LAN weiter.

Teil von PK95 – läuft eigenständig oder unter [PK95 Core](https://github.com/PhilippKuhlmann/pk95core). Mehr auf [pk95.de](https://pk95.de/produkte/time/). Online ausprobieren: [Demo](https://time.demo.pk95.de/) mit Beispieldaten, sie setzt sich jede volle Stunde zurück.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/overview-dark.png">
  <img alt="PK95 Time: Übersicht mit Synchronisation, Abweichung der Host-Uhr und Zeitserver" src="docs/screenshots/overview-light.png">
</picture>

## Funktionen

- **Zeitquellen:** Vorlagen für die PTB (amtliche Zeit Deutschlands), den NTP-Pool Deutschland, Cloudflare (mit NTS)
  und Google, dazu eigene Server und Pools. Jede Quelle lässt sich vor dem Anlegen testen (Erreichbarkeit, Stratum,
  Abweichung, Laufzeit, NTS); Änderungen gelten ohne Neustart.
- **Eigene Server-Adresse:** Der NTP-Server bekommt eine eigene IPv4-Adresse (optional auch IPv6) im LAN. PK95 Time
  legt sie selbst an und prüft vorher, ob ein anderes Gerät sie schon nutzt – oder nimmt eine Adresse, die in Proxmox
  schon am LXC eingerichtet ist.
- **Verträgt sich mit PK95 AD:** Antwortet auf einer Adresse schon ein anderer Zeitdienst (etwa der von PK95 AD),
  lehnt PK95 Time sie ab, statt sich die Anfragen mit ihm zu teilen.
- **Zugriff:** erlaubte und gesperrte Netze (Vorgabe: private IPv4-Netze, ULA und Link-Local), Ratenlimit und eine
  lokale Rückfallebene, wenn keine Quelle erreichbar ist.
- **Clients:** welche Geräte die Zeit abfragen, wie oft, und welche Anfragen das Ratenlimit abgewiesen hat; Namen
  auf Wunsch per Reverse-DNS.
- **Statistik:** Abweichung der Uhr und Anfragen über 24 Stunden, 7, 30 und 90 Tage.
- **Anleitungen:** wie Windows, Linux, macOS und Router die Zeit von PK95 Time holen, mit der eigenen Adresse und
  dem DNS-Namen; unter PK95 Core legt ein Klick den Eintrag in PK95 DNS an.
- **Eigene Oberfläche (optional):** ohne Core dieselben Seiten im PK95-Design, mit Anmeldung wie in Core (Passwort,
  „Angemeldet bleiben“, Passkeys), sobald ein Passwort gesetzt ist (siehe [Eigenständig mit Oberfläche](#eigenständig-mit-oberfläche)).
- **Meldungen:** an PK95 Core, wenn die Uhr nicht mehr synchron ist, eine Quelle ausfällt, die Abweichung zu groß
  wird oder Port 123 belegt ist.

## Screenshots

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/sources-dark.png">
  <img alt="PK95 Time: Zeitquellen mit Zustand, Stratum und Abweichung je Server" src="docs/screenshots/sources-light.png">
</picture>

*Zeitquellen: je Server Zustand, Stratum, Erreichbarkeit und Abweichung; Quellen lassen sich testen und abschalten.*

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/clients-dark.png">
  <img alt="PK95 Time: Clients mit Anfragen im Zeitverlauf" src="docs/screenshots/clients-light.png">
</picture>

*Clients: welche Geräte wie oft fragen, mit abgewiesenen Anfragen und Verlauf.*

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/client-setup-dark.png">
  <img alt="PK95 Time: Clients einrichten mit Adresse, DNS-Eintrag und Hinweisen" src="docs/screenshots/client-setup-light.png">
</picture>

*Clients einrichten: Adresse und DNS-Name des Zeitservers, DNS-Eintrag in PK95 DNS und Anleitungen je System.*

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

Weitere Proxmox-Hosts, auf denen PK95 Time nicht läuft, dürfen PK95 Time ganz normal nutzen. Container auf dem Host
brauchen nichts: Sie haben die Uhr des Hosts.

## Installation über PK95 Core (empfohlen)

1. PK95 Core installieren: ein Befehl auf dem Proxmox-Host, siehe
   [PK95 Core → Installation](https://github.com/PhilippKuhlmann/pk95core#installation).
2. In Core links auf **Apps** gehen, unter **Verfügbar** bei „PK95 Time“ auf **Installieren** klicken.
3. Unter **PK95 Time → Übersicht** auf **Zeitserver einrichten**: bei **Adresse** „PK95 Time legt die Adresse selbst
   an (empfohlen)“ wählen, die vorgeschlagene IPv4-Adresse mit **Prüfen** testen (sie muss **außerhalb des
   DHCP-Bereichs** des Routers liegen), optional eine IPv6-Adresse, dann **Zeitserver einrichten**. Ist die Adresse in
   Proxmox schon am LXC eingerichtet (etwa auf `net1`), stattdessen „Adresse ist im LXC schon eingerichtet“ wählen.
4. Optional unter **Einstellungen → Netzwerk** einen **DNS-Namen** eintragen (z. B. `zeit.muster.example`) und unter
   **Clients einrichten** den Eintrag in PK95 DNS mit **Jetzt abgleichen** anlegen. Die Geräte richtet man nach den
   Anleitungen auf derselben Seite ein.

Core lädt das Image `ghcr.io/philippkuhlmann/pk95-time`, startet den Container im Core-LXC, spricht über die API mit
ihm und zeigt seine Seiten in der Seitenleiste unter **PK95 Time**. Updates laufen unter **Apps** oder automatisch nach
der Update-Regel. Der Container läuft im Host-Netz (`network_mode: host`) mit `NET_ADMIN` (Adresse anlegen) und
`NET_RAW` (Prüfung auf Adresskonflikte); der Zeitserver antwortet auf 123/udp seiner eigenen Adresse, nicht auf der des
LXC. Ist am LXC die Proxmox-Firewall mit IP-Filter aktiv, muss die neue Adresse dort eingetragen sein (siehe
`lxc-setup.md` von PK95 Core).

## Eigenständig installieren (ohne Core)

Ohne Core richtet man Adresse, Quellen und Zugriff über die API ein ([docs/api.md](docs/api.md)) oder über die
eigene Oberfläche (siehe [Eigenständig mit Oberfläche](#eigenständig-mit-oberfläche)). Meldungen gehen ohne Core
nirgendwohin; den Zustand liefert `GET /api/status`.

Voraussetzungen:

- Linux mit Docker und Docker Compose; die Maschine (oder der LXC) hängt direkt im LAN.
- Host-Netz (`network_mode: host`) mit den Capabilities `NET_ADMIN` und `NET_RAW`. Docker Desktop auf macOS oder
  Windows reicht nicht: Dort ist das Host-Netz nicht das LAN.
- Port 123/udp auf der Server-Adresse frei, Port 8123/tcp für die API (im Beispiel nur auf `127.0.0.1`).
- Eine eigene IPv4-Adresse für den Zeitserver außerhalb des DHCP-Bereichs (oder eine, die schon an der Maschine
  eingerichtet ist und auf der kein anderer Zeitdienst antwortet).
- Der Host stellt seine Uhr selbst (siehe oben); PK95 Time stellt sie nie.

`compose.yaml`:

```yaml
services:
  time:
    image: ghcr.io/philippkuhlmann/pk95-time:1.7.0
    container_name: pk95-time
    restart: unless-stopped
    network_mode: host
    cap_add: [NET_ADMIN, NET_RAW]
    environment:
      PK95TIME_LISTEN: 127.0.0.1:8123
      PK95TIME_TOKEN: ${PK95TIME_TOKEN:?PK95TIME_TOKEN in .env setzen (mindestens 32 Zeichen)}
      TZ: Europe/Berlin
    volumes:
      - ./data:/var/lib/pk95time
```

Erster Start:

```bash
echo "PK95TIME_TOKEN=$(openssl rand -hex 24)" > .env
docker compose up -d
```

Bis eine Server-Adresse eingerichtet ist, gleicht PK95 Time nur die Uhr ab (Quellen: PTB und NTP-Pool Deutschland)
und beantwortet keine Anfragen. Einrichten mit dem Token aus `.env`:

```bash
. ./.env
api() { curl -sS -H "Authorization: Bearer $PK95TIME_TOKEN" -H 'Content-Type: application/json' "$@"; }

api http://127.0.0.1:8123/api/network                                   # Schnittstelle, Netz, Adressvorschlag
api "http://127.0.0.1:8123/api/network/check?ip=192.0.2.123&mode=managed" # frei?
api -X PUT -d '{"ip_mode":"managed","ipv4":"192.0.2.123","dns_name":"zeit.muster.example"}' \
  http://127.0.0.1:8123/api/network
api http://127.0.0.1:8123/api/status                                    # server.state: "serving"
```

- **Daten:** `./data` (SQLite-Datenbank, chrony-Konfiguration, Drift-Datei und Messwerte). Ohne Token mit mindestens
  32 Zeichen antwortet nur `GET /core/health`.
- **Update:** neue Version in `compose.yaml` eintragen, dann `docker compose pull && docker compose up -d`.
- **Sicherung:** `docker compose stop` (chronyd schreibt dabei Drift-Datei und Messwerte), `./data` sichern, dann
  `docker compose start`.

## Eigenständig mit Oberfläche

Mit einem Passwort bringt PK95 Time eine eigene Weboberfläche im PK95-Design mit, auf demselben Port wie die API
(8123). Sie hat dieselben Seiten wie unter Core: Übersicht, Zeitquellen, Clients, Clients einrichten und
Einstellungen. Was nur Core kann (Einträge in PK95 DNS, der Hinweis für PK95 AD), fehlt.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/ui-overview-dark.png">
  <img alt="PK95 Time, eigene Oberfläche: Übersicht mit Synchronisation, Uhr des Hosts und Zeitserver" src="docs/screenshots/ui-overview-light.png">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/ui-sources-dark.png">
  <img alt="PK95 Time, eigene Oberfläche: Zeitquellen mit Zustand, Stratum und Abweichung je Server" src="docs/screenshots/ui-sources-light.png">
</picture>

*Zeitquellen in der eigenen Oberfläche: dieselbe Seite wie unter Core, mit Test, Bearbeiten und Abschalten je Quelle.*

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/ui-clients-dark.png">
  <img alt="PK95 Time, eigene Oberfläche: Clients mit Anfragen im Zeitverlauf" src="docs/screenshots/ui-clients-light.png">
</picture>

*Clients in der eigenen Oberfläche: Anfragen im Zeitverlauf, Abstand und abgewiesene Anfragen je Gerät.*

Ohne `PK95_UI_PASSWORD` und `PK95_UI_PASSWORD_HASH` ist die Oberfläche aus und alles bleibt wie oben beschrieben,
auch unter Core.

```bash
docker run -d --name pk95-time --restart unless-stopped \
  --network host --cap-add NET_ADMIN --cap-add NET_RAW \
  -e PK95_UI_PASSWORD='ein-langes-passwort' \
  -e PK95_UI_URL=https://time.example.com \
  -e TZ=Europe/Berlin \
  -v ./data:/var/lib/pk95time \
  ghcr.io/philippkuhlmann/pk95-time:1.7.0
```

Oder mit Compose, das Passwort als bcrypt-Hash in `.env`:

```yaml
services:
  time:
    image: ghcr.io/philippkuhlmann/pk95-time:1.7.0
    container_name: pk95-time
    restart: unless-stopped
    network_mode: host
    cap_add: [NET_ADMIN, NET_RAW]
    environment:
      PK95_UI_USER: admin
      PK95_UI_PASSWORD_HASH: ${PK95_UI_PASSWORD_HASH:?PK95_UI_PASSWORD_HASH in .env setzen}
      PK95_UI_URL: https://time.example.com   # für Passkeys, sonst weglassen
      TZ: Europe/Berlin
    volumes:
      - ./data:/var/lib/pk95time
```

```bash
# Hash erzeugen (htpasswd aus apache2-utils); die einfachen Anführungszeichen halten Compose von den $ fern
echo "PK95_UI_PASSWORD_HASH='$(htpasswd -nbBC 12 '' 'ein-langes-passwort' | cut -d: -f2)'" > .env
docker compose up -d
```

Dann `http://<Adresse der Maschine>:8123/` öffnen (oder die Adresse des Reverse-Proxys) und anmelden. Ein Token ist
mit Oberfläche nicht nötig; wer die API zusätzlich per Skript nutzt, setzt `PK95TIME_TOKEN` wie oben.

**Passkeys** gehen wie in Core: Auf der Anmeldeseite steht unter „Anmelden“ der Knopf „Mit Passkey anmelden“, im
Benutzermenü unter „Passkeys“ legt man sie an und entfernt sie. Sie brauchen `PK95_UI_URL`, die Adresse, unter der
der Browser die Oberfläche öffnet, mit HTTPS und Hostnamen (etwa `https://time.example.com` hinter einem
Reverse-Proxy). Eine IP-Adresse geht nicht, `http://` nur für `localhost`. Ohne `PK95_UI_URL` gibt es keinen
Passkey-Knopf; Anmelden mit dem Passwort geht immer.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/ui-login-dark.png">
  <img alt="PK95 Time, eigene Oberfläche: Anmeldung" src="docs/screenshots/ui-login-light.png" width="49%">
</picture>
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/ui-account-dark.png">
  <img alt="PK95 Time, eigene Oberfläche: Passkeys anlegen und entfernen" src="docs/screenshots/ui-account-light.png" width="49%">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/ui-settings-dark.png">
  <img alt="PK95 Time, eigene Oberfläche: Einstellungen mit Netzwerk, Zugriff und Ratenlimit" src="docs/screenshots/ui-settings-light.png">
</picture>

- **Anmeldung:** ein Benutzer (`PK95_UI_USER`, Vorgabe `admin`). Ist `PK95_UI_PASSWORD_HASH` gesetzt, gilt nur der
  Hash. Nach fünf Fehlversuchen von einer Adresse ist die Anmeldung 15 Minuten gesperrt. Hinter einem Reverse-Proxy
  dessen Adresse in `PK95_TRUSTED_PROXIES` eintragen, sonst gilt die Sperre für alle Besucher gemeinsam.
- **Sitzung:** Mit „Angemeldet bleiben“ hält sie 30 Tage, auch über Neustarts und Updates (gespeichert im Datenvolume,
  nur ein Hash des Cookies); ein neues Passwort oder ein anderer Benutzer beendet sie. Ohne endet sie mit dem Browser,
  nach 12 Stunden ohne Nutzung oder spätestens nach 7 Tagen, und ein Neustart meldet ab. Das Cookie ist `HttpOnly` und `SameSite=Strict`, hinter einem HTTPS-Proxy
  (`X-Forwarded-Proto: https`) auch `Secure`.
- **Passkeys:** liegen im Datenvolume (`ui-passkeys.json`, nur öffentliche Schlüssel). Anlegen und Entfernen brauchen
  das Passwort aus den letzten 15 Minuten; wer sich mit einem Passkey angemeldet hat, wird danach gefragt. Fehlversuche
  mit Passkeys zählen zur Sperre nach fünf Fehlversuchen.
- **Schutz:** Formulare und alle ändernden API-Aufrufe brauchen das CSRF-Token der Sitzung. Der Browser bekommt nie
  das API-Token; die Seiten lesen die API mit der Sitzung.
- **Netz:** Die Oberfläche ist für das LAN gedacht. Von außen nur über einen Reverse-Proxy mit HTTPS erreichbar machen.
- **Zeiten:** in der Zeitzone aus `TZ` (Vorgabe UTC).

## Demo

Zum Ausprobieren ohne Proxmox, ohne chrony und ohne Einrichtung:

```bash
docker run --rm -p 8123:8123 -e PK95_DEMO=1 ghcr.io/philippkuhlmann/pk95-time:1.7.0
```

Dann <http://localhost:8123> öffnen und mit Benutzer `demo`, Passwort `pk95-demo-2026` anmelden.

- **Nichts ist echt:** Die App startet kein chronyd, richtet keine Adresse ein, fragt keinen Zeitserver und keinen
  DNS-Server und sendet nichts nach außen. Quellen, Clients und Abweichungen sind Beispieldaten (dieselben wie in der
  Demo von PK95 Core), die Zeiten laufen ab dem Start mit.
- **Nur ansehen:** Alle Seiten, Filter, Suchen und Formulare funktionieren, aber Speichern, Ändern und Löschen lehnt
  die Demo mit „In der Demo nicht möglich.“ ab, auch über die API. Passkeys gibt es nicht. Der Test einer Zeitquelle
  zeigt ein nachgestelltes Ergebnis.
- **Frisch bei jedem Start:** Die Daten liegen in einem temporären Verzeichnis, nie im Datenvolume.
  `PK95_UI_PASSWORD` gilt in der Demo nicht.
- Unter PK95 Core hat `PK95_DEMO` keine Wirkung.

## Konfiguration

| Variable | Vorgabe | Bedeutung |
|---|---|---|
| `PK95TIME_TOKEN` | – | API-Token, eigenständig ohne Oberfläche Pflicht (mindestens 32 Zeichen) |
| `PK95TIME_LISTEN` | `0.0.0.0:8123` | Adresse und Port der API |
| `PK95TIME_DATA_DIR` | `/var/lib/pk95time` | Datenbank, chrony-Konfiguration, Drift-Datei und Messwerte |
| `PK95TIME_RUN_DIR` | `/run/pk95time` | Befehls-Socket von chronyd, temporäre Dateien |
| `PK95TIME_DEFAULT_IP` | – | Vorschlag für die Server-Adresse bei der Einrichtung; leer: die erste freie Adresse nach der eigenen |
| `PK95TIME_CHRONY_USER` | `_chrony` | Benutzer, unter dem chronyd läuft |
| `PK95TIME_CHRONYD`, `PK95TIME_CHRONYC` | `chronyd`, `chronyc` | Programme |
| `PK95_UI_PASSWORD` | – | Passwort der eigenen Oberfläche; gesetzt: Oberfläche an |
| `PK95_UI_PASSWORD_HASH` | – | dasselbe als bcrypt-Hash (`$2a$`, `$2b$`, `$2y$`); geht `PK95_UI_PASSWORD` vor |
| `PK95_UI_USER` | `admin` | Benutzername der Oberfläche |
| `PK95_UI_URL` | – | Adresse der Oberfläche mit HTTPS (`https://time.example.com`); gesetzt: Passkeys an |
| `PK95_TRUSTED_PROXIES` | – | Reverse-Proxys vor der Oberfläche, deren `X-Forwarded-For` als Adresse des Besuchers gilt (Sperre nach Fehlversuchen); IP-Adressen oder CIDRs mit Komma, z. B. `192.0.2.10`. Leer: Der Kopf zählt nicht, hinter einem Proxy sperren Fehlversuche dann alle Besucher |
| `PK95_DEMO` | – | `1`, `true`, `yes` oder `on`: Demo mit Beispieldaten, siehe [Demo](#demo) |
| `TZ` | `UTC` | Zeitzone der Zeiten in der Oberfläche |

Unter PK95 Core setzt Core zusätzlich `PK95_CORE_MODE`, `PK95_CORE_URL` und `PK95_CORE_TOKEN`; dann gilt
`PK95_CORE_TOKEN` statt `PK95TIME_TOKEN`.

## Entwicklung

```bash
go test -race ./...
CGO_ENABLED=0 go build -o pk95time .
```

Go 1.26, reines Go ohne cgo (SQLite über `modernc.org/sqlite`). Die Tests laufen ohne chrony gegen nachgebaute
Ausgaben von `chronyc -c`. Die CI startet zusätzlich die App mit dem echten chronyd (`scripts/smoke.sh`) und das Image
so, wie Core es startet (`scripts/smoke-container.sh`). Aufbau und Entscheidungen: [docs/design.md](docs/design.md),
API: [docs/api.md](docs/api.md). Code und Kommentare auf Englisch, Texte für Nutzer auf Deutsch; Beispielwerte nur aus
`example.com`, `muster.example`, `muster.internal`, `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24` und
`2001:db8::/32`; die Demo übernimmt die Werte der Demo von PK95 Core, dazu gehört das LAN der Muster GmbH
`192.168.10.0/24`. Ein Tag `vX.Y.Z` baut das Image und setzt `latest`.

## Lizenz

PK95 Time ist freie Software unter der [GNU Affero General Public License, Version 3](LICENSE)
(AGPL-3.0-only), Copyright © 2026 Philipp Kuhlmann. Du darfst es nutzen, ändern und weitergeben. Gibst du es weiter
oder bietest du eine geänderte Version über ein Netzwerk an, gehört der Quellcode unter derselben Lizenz dazu.
Mitgelieferte Bibliotheken, Schriften und Daten behalten ihre eigenen Lizenzen.
