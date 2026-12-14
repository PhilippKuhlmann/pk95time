// Package demo runs PK95 Time with PK95_DEMO=1 (ui-kit/README.md → "Demo mode" of PK95 Core
// 1.39.0): every backend is a fake, nothing leaves the process. chronyc, the chronyd process,
// the network addresses, the source test and reverse DNS answer from the sample data of Core's
// app/Demo/Apps/TimeDemo.php, so the app looks the same standalone and in Core. The data live in
// a temporary directory and are created anew at every start.
//
// The values are taken from TimeDemo as they are: the LAN of the Muster GmbH (192.168.10.0/24,
// muster.internal) and documentation ranges (ui-kit/README.md → "Demo mode" → Sample data).
package demo

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/monitor"
	"pk95time/internal/store"
)

// Login of the demo (shown on the login page).
const (
	User     = "demo"
	Password = "pk95-demo-2026"
)

// Locked is the answer to what the demo does not allow.
const Locked = "In der Demo nicht möglich."

const (
	ipv4    = "192.168.10.13"
	ipv6    = "2001:db8:4711:10::123"
	dnsName = "zeit.muster.internal"
	iface   = "eth0"

	installed = 12*24*time.Hour + 3*time.Hour // the installation's age
	chronyAge = 3*24*time.Hour + 7*time.Hour  // chronyd's uptime at the start
)

// the LXC's own addresses, the main one last
var hostIPs = []string{"192.168.10.5", "2001:db8:4711:10:be24:11ff:fe4a:1c05"}

// addresses that answer ARP / NDP in the demo LAN → MAC
var taken = map[string]string{
	"192.168.10.1": "b0:f2:08:4c:1a:01", "192.168.10.5": "bc:24:11:4a:1c:05", "192.168.10.10": "bc:24:11:7e:20:0a",
	"192.168.10.12": "bc:24:11:5d:93:0c", "192.168.10.20": "00:11:32:7b:4c:20", "192.168.10.40": "00:80:77:3e:91:40",
}

var allow = []string{"192.168.10.0/24", "2001:db8:4711::/48", "fe80::/10"}

// server is one time server behind a source as chronyc reports it.
type server struct {
	name, addr string
	state      string // chronyc's state character
	stratum    int
	reach      int // 8-bit register
	lastRx     int // seconds at the start, -1 never
	offsetMS   float64
}

type sourceSeed struct {
	src     store.Source
	servers []server
	updated time.Duration // ago
}

// The sources of TimeDemo: PTB (preferred), the German pool, the FRITZ!Box as a switched-off spare.
func sources(start time.Time) []sourceSeed {
	at := func(ago time.Duration) int64 { return start.Add(-ago).UnixMilli() }
	mk := func(kind, preset, address, name string, prefer bool, maxSources int, enabled bool, age time.Duration) store.Source {
		return store.Source{Kind: kind, Preset: preset, Address: address, Name: name, IBurst: true, Prefer: prefer,
			MaxSources: maxSources, MinPoll: 6, MaxPoll: 10, Enabled: enabled, CreatedAt: at(age), UpdatedAt: at(age)}
	}
	return []sourceSeed{
		{src: mk("preset", "ptb", "", config.PTBName, true, 0, true, installed), servers: []server{
			{"ptbtime1.ptb.de", "198.51.100.17", "*", 1, 0377, 33, 0.218},
			{"ptbtime2.ptb.de", "198.51.100.18", "+", 1, 0377, 412, 0.304},
			{"ptbtime3.ptb.de", "198.51.100.19", "+", 1, 0373, 870, -0.127},
		}},
		{src: mk("preset", "pool-de", "", "NTP-Pool Deutschland", false, 4, true, installed-time.Minute), servers: []server{
			{"de.pool.ntp.org", "203.0.113.41", "+", 2, 0377, 120, 0.611},
			{"de.pool.ntp.org", "203.0.113.87", "+", 2, 0377, 260, -0.442},
			{"de.pool.ntp.org", "198.51.100.140", "-", 3, 0367, 515, 4.873},
			{"de.pool.ntp.org", "203.0.113.152", "?", 0, 0, -1, 0},
		}},
		{src: mk("server", "", "192.168.10.1", "FRITZ!Box (Reserve)", false, 0, false, installed-2*time.Minute),
			updated: 9 * 24 * time.Hour},
	}
}

// client is one device that asks for the time.
type client struct {
	addr, name string
	pollLog    int           // log2 of its interval in seconds
	seenAgo    time.Duration // last request before the start
	firstDays  int           // first seen this many days before the start
}

// The clients of TimeDemo (the PCs, notebooks and servers of the AD and File demos).
var clients = []client{
	{"192.168.10.10", "srv-dc01.muster.internal", 6, 20 * time.Second, 12},
	{"192.168.10.12", "srv-file01.muster.internal", 6, 45 * time.Second, 12},
	{"192.168.10.20", "nas.muster.internal", 10, 300 * time.Second, 12},
	{"192.168.10.101", "pc-empfang.muster.internal", 10, 600 * time.Second, 11},
	{"192.168.10.102", "pc-buchhaltung1.muster.internal", 10, 840 * time.Second, 11},
	{"192.168.10.103", "pc-buchhaltung2.muster.internal", 10, 1250 * time.Second, 11},
	{"192.168.10.104", "pc-technik1.muster.internal", 10, 95 * time.Second, 10},
	{"192.168.10.121", "nb-schmidt.muster.internal", 10, 3 * time.Hour, 10},
	{"192.168.10.122", "nb-weber.muster.internal", 10, 2 * 24 * time.Hour, 10},
	{"192.168.10.123", "nb-wagner.muster.internal", 10, 1900 * time.Second, 9},
	{"192.168.10.124", "nb-hoffmann.muster.internal", 10, 75 * time.Second, 9},
	{"192.168.10.125", "nb-koch.muster.internal", 10, 5 * 24 * time.Hour, 9},
	{"192.168.10.126", "mac-becker.muster.internal", 11, 2400 * time.Second, 8},
	{"192.168.10.40", "drucker-eg.muster.internal", 12, 4000 * time.Second, 12},
	{"192.168.10.41", "drucker-og.muster.internal", 12, 9000 * time.Second, 12},
	{"192.168.10.60", "", 8, 30 * time.Second, 6},
	{"192.168.10.61", "", 8, 50 * time.Second, 6},
	{"2001:db8:4711:10::51", "nextcloud.muster.internal", 7, 40 * time.Second, 7},
	{"2001:db8:4711:10::52", "vault.muster.internal", 7, 70 * time.Second, 7},
	{"2001:db8:4711:10:5054:ff:fe3c:a160", "", 10, 16 * 24 * time.Hour, 12},
}

func (c client) interval() time.Duration { return time.Duration(1<<c.pollLog) * time.Second }

// span: when the client was first seen and its last request before the start.
func (c client) span(start time.Time) (first, last time.Time) {
	first = start.Add(-time.Duration(c.firstDays) * 24 * time.Hour)
	last = start.Add(-c.seenAgo)
	if last.Before(first) {
		last = first
	}
	return first, last
}

// online: it keeps asking while the demo runs (its last request is less than one interval ago).
func (c client) online() bool { return c.seenAgo < c.interval() }

// desktop: PCs, notebooks and Macs are mostly off at night and at the weekend.
func (c client) desktop() bool {
	return strings.HasPrefix(c.name, "pc-") || strings.HasPrefix(c.name, "nb-") || strings.HasPrefix(c.name, "mac-")
}

func (c client) dropShare() float64 {
	if c.addr == "192.168.10.60" {
		return 0.02
	}
	return 0
}

// Resolve is the demo's reverse DNS.
func Resolve(_ context.Context, addr string) string {
	for _, c := range clients {
		if c.addr == addr {
			return c.name
		}
	}
	return ""
}

// Prober answers "Testen" like TimeDemo: names ending in .invalid do not answer.
type Prober struct{}

// Probe implements api.Prober without sending anything.
func (Prober) Probe(_ context.Context, address string, nts bool) chrony.ProbeResult {
	address = strings.TrimSpace(address)
	if strings.HasSuffix(strings.ToLower(address), ".invalid") {
		return chrony.ProbeResult{OK: false, Message: "Keine Antwort von " + address + " (Zeitüberschreitung)."}
	}
	return chrony.ProbeResult{OK: true, Address: "203.0.113.40", Stratum: 2, OffsetMS: 1.214, DelayMS: 14.8, NTS: nts}
}

// noise is a deterministic value in [-1, 1] for a key, so the history looks alike at each start.
func noise(key string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return float64(h.Sum64()%2001)/1000 - 1
}

var berlin = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Berlin"); err == nil {
		return l
	}
	return time.FixedZone("CET", 3600)
}()

func workHours(t time.Time) bool {
	t = t.In(berlin)
	return t.Weekday() != time.Saturday && t.Weekday() != time.Sunday && t.Hour() >= 7 && t.Hour() < 18
}

// outage: five days and three hours before the start the internet line was down for a while
// and the server ran on its own clock.
func outage(start, t time.Time) bool {
	return math.Abs(t.Sub(start.Add(-5*24*time.Hour-3*time.Hour)).Minutes()) < 20
}

// Seed writes the sample data into an empty store: settings, server, network, sources and the
// history since the installation. Call it before monitor.New.
func Seed(st *store.Store, start time.Time) error {
	settings := config.DefaultSettings()
	settings.ResolveClientNames = true
	srv := config.DefaultServer()
	srv.Allow = append([]string(nil), allow...)
	for k, v := range map[string]any{
		monitor.KeySettings:   settings,
		monitor.KeyServer:     srv,
		monitor.KeyNetwork:    config.Network{IPMode: "managed", IPv4: ipv4, IPv6: ipv6, DNSName: dnsName},
		monitor.KeySeeded:     true,
		monitor.KeyPTBRenamed: true,
	} {
		if err := st.PutJSON(k, v); err != nil {
			return err
		}
	}
	for _, s := range sources(start) {
		src := s.src
		if s.updated > 0 {
			src.UpdatedAt = start.Add(-s.updated).UnixMilli()
		}
		if _, err := st.CreateSource(src); err != nil {
			return err
		}
	}
	samples, hits, records := history(start)
	return st.Import(samples, hits, records)
}

// history: a clock sample every five minutes since the installation, the requests of every
// client in 5-minute buckets for the last 48 hours and hourly before.
func history(start time.Time) ([]store.Sample, []store.HitBucket, []store.ClientRecord) {
	const step = 5 * time.Minute
	from := start.Add(-installed).Truncate(step)
	var samples []store.Sample
	for t := from; t.Before(start); t = t.Add(step) {
		j := noise("offset " + t.UTC().String())
		s := store.Sample{At: t.UnixMilli(), OffsetMS: store.Round3(0.35 + 0.35*j),
			RMSOffsetMS:  store.Round3(0.1 + math.Abs(0.35*j)/5),
			FrequencyPPM: store.Round3(-12.3 + 0.02*noise("freq "+t.UTC().String())),
			Stratum:      2, StateRank: store.StateRank("synced")}
		if outage(start, t) {
			s.OffsetMS, s.Stratum, s.StateRank = store.Round3(6.8+0.35*j), 10, store.StateRank("local")
		}
		samples = append(samples, s)
	}

	var hits []store.HitBucket
	var records []store.ClientRecord
	recent := start.Add(-48 * time.Hour)
	for _, c := range clients {
		first, last := c.span(start)
		per5 := float64(step) / float64(c.interval())
		hourly := map[int64]*store.HitBucket{}
		var total, dropped int64
		carry := 0.0
		for t := first.Truncate(step); !t.After(last); t = t.Add(step) {
			weight := 1.0
			if c.desktop() && !workHours(t) {
				weight = 0.15
			}
			carry += per5 * weight
			n := int64(carry)
			carry -= float64(n)
			if n == 0 {
				continue
			}
			d := int64(math.Round(float64(n) * c.dropShare()))
			total, dropped = total+n, dropped+d
			if !t.Before(recent) {
				hits = append(hits, store.HitBucket{Bucket: t.UnixMilli(), Address: c.addr, Requests: n, Dropped: d})
			}
			h := t.Truncate(time.Hour).UnixMilli()
			if hourly[h] == nil {
				hourly[h] = &store.HitBucket{Bucket: h, Address: c.addr, Hourly: true}
			}
			hourly[h].Requests += n
			hourly[h].Dropped += d
		}
		for _, h := range hourly {
			hits = append(hits, *h)
		}
		fam := "ipv4"
		if strings.Contains(c.addr, ":") {
			fam = "ipv6"
		}
		records = append(records, store.ClientRecord{Address: c.addr, Family: fam, RequestsTotal: max(total, 1),
			DroppedTotal: dropped, IntervalLog: c.pollLog, FirstSeenAt: first.UnixMilli(), LastSeenAt: last.UnixMilli()})
	}
	return samples, hits, records
}
