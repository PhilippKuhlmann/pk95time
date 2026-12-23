package web

import (
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The pages follow Core's Time pages (app/Modules/Time, resources/views/modules/time): same
// titles, sections, columns, texts and order, laid out with the PK95 Design blocks. What only
// Core can do (PK95 DNS records, the PK95 AD hint, the skew to Core's clock) is left out.

// rangeView: a switcher (pk-segments) that sets one query parameter and reloads the page part.
type rangeView struct {
	Label, Param string
	Items        []rangeItem
}

type rangeItem struct {
	Value, Label string
	On           bool
}

func makeRange(label, param string, opts []option, active string) rangeView {
	v := rangeView{Label: label, Param: param}
	for _, o := range opts {
		v.Items = append(v.Items, rangeItem{Value: o.Value, Label: o.Label, On: o.Value == active})
	}
	return v
}

// warningsView: the warnings as notes; Here is the current page (no button to itself).
type warningsView struct {
	Items []warning
	Here  string
	Pages map[string]string
}

func warnings(ws []warning, only []string, here string) warningsView {
	v := warningsView{Here: here, Pages: warningPages}
	for _, w := range ws {
		if only == nil || slices.Contains(only, w.Code) {
			v.Items = append(v.Items, w)
		}
	}
	return v
}

// wizardView: the network wizard (partials/network-wizard of Core).
type wizardView struct {
	Network  network
	Mode     string // managed or existing
	Submit   string // label of the button
	Cancel   bool   // with "Abbrechen"
	IPModes  []option
	Families []wizardFamily
}

type wizardFamily struct {
	Key, Title, Placeholder, HelpExisting, HelpManaged string
}

func makeWizard(n network, submit string, cancel bool) wizardView {
	mode := "managed"
	if n.IPMode == "existing" {
		mode = "existing"
	}
	d := n.Defaults
	help4 := "Keine freie Adresse gefunden. Trage eine Adresse außerhalb des DHCP-Bereichs ein."
	switch d.IPv4Source {
	case "env":
		help4 = "Vorschlag aus der Einstellung PK95TIME_DEFAULT_IP."
	case "probe":
		help4 = "Vorschlag: die erste freie Adresse nach der des LXC. Sie muss außerhalb des DHCP-Bereichs des Routers liegen."
	}
	if d.Subnet4 != "" {
		help4 += " Netz " + d.Subnet4
		if d.Interface != "" {
			help4 += " auf " + d.Interface
		}
		help4 += "."
	}
	help6 := "Die Schnittstelle hat kein IPv6-Präfix. Leer lassen für nur IPv4."
	if len(d.Prefixes6) > 0 {
		help6 = "Eine freie Adresse in " + strings.Join(d.Prefixes6, ", ") + ". Leer lassen für nur IPv4."
	}
	return wizardView{Network: n, Mode: mode, Submit: submit, Cancel: cancel, IPModes: ipModes, Families: []wizardFamily{
		{"ipv4", "IPv4-Adresse des Zeitservers", "192.0.2.123", "Eine Adresse, die in Proxmox schon am LXC eingerichtet ist (etwa auf net1).", help4},
		{"ipv6", "IPv6-Adresse (optional)", "2001:db8:5:1::123", "Leer lassen für nur IPv4.", help6},
	}}
}

// ---------------------------------------------------------------- Übersicht

// tile: a key figure on top of the overview (pk-tile); Tone only when the figure is good or bad.
type tile struct {
	Key, Href, Icon, Value, Label, Tone string
}

// addrView: a server address with its state as a word (the colour is never alone).
type addrView struct {
	Family, Address, State, Tone, Error string
}

type overviewView struct {
	LoadError    string
	Status       *status
	Warnings     warningsView
	Unconfigured bool
	NetworkError string
	Wizard       wizardView
	Tiles        []tile
	Addresses    []addrView
	Range        rangeView
	HasOffsets   bool
	Chart        chartData
	StatsError   string
	NowMs        int64
}

func rangeOf(r *http.Request) string {
	if rg := r.URL.Query().Get("bereich"); validOption(ranges, rg) {
		return rg
	}
	return "24h"
}

// toneOf: the design colour of a state (green, yellow, red, blue, "" for gray).
func toneOf(kind, state string) string {
	l, ok := stateMaps[kind][state]
	if !ok {
		return ""
	}
	return map[string]string{"green": "green", "blue": "blue", "amber": "yellow", "rose": "red"}[l.Tone]
}

func hasWarning(ws []warning, code string) bool {
	return slices.ContainsFunc(ws, func(w warning) bool { return w.Code == code })
}

func (h *Handler) overview(r *http.Request) (string, string, any) {
	var v overviewView
	rg := rangeOf(r)
	var st status
	if v.LoadError = h.get(r, "/api/status", nil, &st); v.LoadError != "" {
		return "overview", "Übersicht", v
	}
	v.Status = &st
	v.Warnings = warnings(st.Warnings, nil, "overview")
	v.Unconfigured = st.Server.State == "unconfigured"
	v.NowMs = h.c.Now().UnixMilli()
	if t, err := time.Parse(time.RFC3339Nano, st.Now); err == nil {
		v.NowMs = t.UnixMilli()
	}
	if v.Unconfigured {
		var n network
		if v.NetworkError = h.get(r, "/api/network", nil, &n); v.NetworkError == "" {
			v.Wizard = makeWizard(n, "Zeitserver einrichten", false)
		}
	}

	// key figures: each leads to its page
	sync := badge("sync", st.Sync.State)
	v.Tiles = append(v.Tiles, tile{Key: "sync", Href: "/sources", Icon: "signal", Value: sync.Label, Label: "Synchronisation",
		Tone: toneOf("sync", st.Sync.State)})
	offset := tile{Key: "offset", Href: "#verlauf", Icon: "clock", Value: signedMs(st.Sync.OffsetMS), Label: "Abweichung der Uhr"}
	if hasWarning(st.Warnings, "offset_high") {
		offset.Tone = "yellow"
	}
	v.Tiles = append(v.Tiles, offset)
	var list sourceList
	if h.get(r, "/api/sources", nil, &list) == "" {
		on, ok := 0, 0
		for _, s := range list.Items {
			if s.Enabled {
				on++
				if s.State == "ok" {
					ok++
				}
			}
		}
		t := tile{Key: "sources", Href: "/sources", Icon: "check", Value: strconv.Itoa(ok) + " von " + strconv.Itoa(on), Label: "Zeitquellen erreichbar"}
		switch {
		case on > 0 && ok == on:
			t.Tone = "green"
		case ok > 0:
			t.Tone = "yellow"
		case on > 0:
			t.Tone = "red"
		}
		v.Tiles = append(v.Tiles, t)
	}
	server := badge("server", st.Server.State)
	v.Tiles = append(v.Tiles, tile{Key: "server", Href: "/settings", Icon: "server", Value: server.Label, Label: "Zeitserver",
		Tone: toneOf("server", st.Server.State)})
	var clients clientList
	if h.get(r, "/api/clients", url.Values{"hours": {"24"}}, &clients) == "" {
		v.Tiles = append(v.Tiles, tile{Key: "clients", Href: "/clients", Icon: "list", Value: strconv.Itoa(clients.Total), Label: "Clients in 24 Stunden"})
	}

	for _, a := range []struct {
		family string
		addr   *serverAddr
	}{{"ipv4", st.Server.IPv4}, {"ipv6", st.Server.IPv6}} {
		if a.addr == nil || a.addr.Address == "" {
			continue
		}
		av := addrView{Family: a.family, Address: a.addr.Address, State: "nicht vorhanden", Tone: "red", Error: a.addr.Error}
		switch {
		case a.addr.Listening:
			av.State, av.Tone = "antwortet", "green"
		case a.addr.Present:
			av.State = "antwortet nicht"
		}
		v.Addresses = append(v.Addresses, av)
	}

	v.Range = makeRange("Zeitraum", "bereich", ranges, rg)
	var s stats
	if v.StatsError = h.get(r, "/api/stats", url.Values{"range": {rg}}, &s); v.StatsError == "" && len(s.Offset) > 0 {
		v.HasOffsets = true
		v.Chart = makeOffsetChart(s.Offset, rg)
	}
	return "overview", "Übersicht", v
}

// ---------------------------------------------------------------- Zeitquellen

// sourceWarnings: the warnings of /api/status shown on the sources page.
var sourceWarnings = []string{"mixed_smear", "few_sources", "source_unreachable", "unsynced", "local"}

type sourceRow struct {
	Source  source
	Label   string
	Sub     string
	State   stateLabel
	Smear   bool
	Servers []serverRow
}

// serverRow: a server of a source; the *Sort values are what the table sorts by (data-value).
type serverRow struct {
	S                                liveServer
	State                            stateLabel
	Reached, ReachPct                int
	OffsetSort, LastRxSort, PollSort string
}

type sourcesView struct {
	LoadError  string
	Warnings   warningsView
	Rows       []sourceRow
	MinSources int
	Presets    []preset
	Polls      []option
}

// sourceLabel: its name, else the address or the preset's name (Sources::label).
func sourceLabel(s source, presets map[string]preset) string {
	if n := strings.TrimSpace(s.Name); n != "" {
		return n
	}
	if s.Kind == "preset" {
		if p, ok := presets[s.Preset]; ok {
			return p.Name
		}
		return s.Preset
	}
	return s.Address
}

// sortNum: a number for data-value in thousandths, "" without one (sorts first). Whole numbers,
// because the table sorts text with numeric collation, which reads "0.5" as less than "0.45".
func sortNum(v *float64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(int64(math.Round(*v*1000)), 10)
}

func (h *Handler) sources(r *http.Request) (string, string, any) {
	v := sourcesView{Polls: polls}
	var list sourceList
	if v.LoadError = h.get(r, "/api/sources", nil, &list); v.LoadError != "" {
		return "sources", "Zeitquellen", v
	}
	if v.LoadError = h.get(r, "/api/sources/presets", nil, &v.Presets); v.LoadError != "" {
		return "sources", "Zeitquellen", v
	}
	var st status
	if h.get(r, "/api/status", nil, &st) == "" {
		v.Warnings = warnings(st.Warnings, sourceWarnings, "sources")
	}
	presets := map[string]preset{}
	for _, p := range v.Presets {
		presets[p.ID] = p
	}
	v.MinSources = max(1, list.MinSources)
	for _, s := range list.Items {
		row := sourceRow{Source: s, Label: sourceLabel(s, presets), State: badge("source", s.State)}
		switch s.Kind {
		case "preset":
			row.Sub = "Vorlage"
			if p, ok := presets[s.Preset]; ok {
				row.Sub += ": " + strings.Join(p.Servers, ", ")
				row.Smear = p.Smear
			}
		case "pool":
			n := s.MaxSources
			if n == 0 {
				n = 4
			}
			row.Sub = "Pool " + s.Address + " · bis zu " + strconv.Itoa(n) + " Server"
		default:
			row.Sub = "Server " + s.Address
		}
		for _, x := range s.Servers {
			reached := 0
			for _, b := range reachBits(x.Reach) {
				if b {
					reached++
				}
			}
			sr := serverRow{S: x, State: badge("live", x.State), Reached: reached, ReachPct: reached * 100 / 8,
				LastRxSort: sortNum(x.LastRxS), PollSort: sortNum(x.PollS)}
			if x.LastRxS != nil && x.OffsetMS != nil {
				abs := math.Abs(*x.OffsetMS)
				sr.OffsetSort = sortNum(&abs)
			}
			row.Servers = append(row.Servers, sr)
		}
		v.Rows = append(v.Rows, row)
	}
	return "sources", "Zeitquellen", v
}

// ---------------------------------------------------------------- Clients

type clientRow struct {
	C            client
	AddressSort  string
	IntervalSort string
}

type clientsView struct {
	LoadError  string
	Search     string
	Range      rangeView
	Window     rangeView
	Items      []client
	Rows       []clientRow
	Total      int
	Requests   int64
	Dropped    int64
	HasChart   bool
	Chart      chartData
	StatsError string
}

func (h *Handler) clients(r *http.Request) (string, string, any) {
	q := r.URL.Query()
	v := clientsView{Search: strings.TrimSpace(q.Get("suche"))}
	rg, hours := rangeOf(r), "24"
	if validOption(windows, q.Get("stunden")) {
		hours = q.Get("stunden")
	}
	v.Range = makeRange("Zeitraum", "bereich", ranges, rg)
	v.Window = makeRange("Zeitraum der Liste", "stunden", windows, hours)
	query := url.Values{"hours": {hours}}
	if v.Search != "" {
		query.Set("search", v.Search)
	}
	var list clientList
	if v.LoadError = h.get(r, "/api/clients", query, &list); v.LoadError != "" {
		return "clients", "Clients", v
	}
	v.Items, v.Total = list.Items, list.Total
	for _, c := range list.Items {
		v.Requests += c.Requests
		v.Dropped += c.Dropped
		v.Rows = append(v.Rows, clientRow{C: c, AddressSort: c.Address, IntervalSort: sortNum(c.IntervalS)})
	}
	var s stats
	if v.StatsError = h.get(r, "/api/stats", url.Values{"range": {rg}}, &s); v.StatsError == "" && len(s.Requests) > 0 {
		v.HasChart = true
		v.Chart = makeRequestsChart(s.Requests, rg)
	}
	return "clients", "Clients", v
}

// ---------------------------------------------------------------- Clients einrichten

type clientSetupView struct {
	LoadError string
	Setup     *clientSetup
	Addr      string // the DNS name, else the IPv4 address
	Allow     string
	Cmd       map[string]string // the commands of the instructions, with Addr filled in
}

func (h *Handler) clientSetup(r *http.Request) (string, string, any) {
	var v clientSetupView
	var s clientSetup
	if v.LoadError = h.get(r, "/api/client-setup", nil, &s); v.LoadError != "" {
		return "client-setup", "Clients einrichten", v
	}
	v.Setup = &s
	v.Addr = s.IPv4
	if s.DNSName != "" {
		v.Addr = s.DNSName
	}
	v.Allow = "—"
	if len(s.Allow) > 0 {
		v.Allow = strings.Join(s.Allow, ", ")
	}
	a := v.Addr
	v.Cmd = map[string]string{
		"windows":         `w32tm /config /manualpeerlist:"` + a + `,0x8" /syncfromflags:manual /reliable:no /update` + "\nw32tm /resync",
		"windows-pdc":     `w32tm /config /manualpeerlist:"` + a + `,0x8" /syncfromflags:manual /reliable:yes /update` + "\nw32tm /resync /rediscover",
		"chrony":          "server " + a + " iburst",
		"timesyncd":       "sudo mkdir -p /etc/systemd/timesyncd.conf.d\nprintf '[Time]\\nNTP=" + a + "\\nFallbackNTP=de.pool.ntp.org\\n' | sudo tee /etc/systemd/timesyncd.conf.d/pk95.conf",
		"macos":           "sudo systemsetup -setnetworktimeserver " + a + "\nsudo systemsetup -setusingnetworktime on",
		"dnsmasq":         "dhcp-option=42," + s.IPv4,
		"windows-caption": "Prüfen (Quelle muss " + a + " sein):",
	}
	return "client-setup", "Clients einrichten", v
}

// ---------------------------------------------------------------- Einstellungen

type settingDef struct {
	Key, Title, Help string
	Min, Max         int
}

// app settings: key → label, help, min, max (Settings::SETTINGS)
var settingDefs = []settingDef{
	{"min_sources", "Mindestens erreichbare Quellen", "chrony stellt erst, wenn so viele Quellen übereinstimmen (minsources), 1 bis 5.", 1, 5},
	{"offset_warn_ms", "Warnung ab Abweichung (ms)", "Millisekunden, 1 bis 60000. Gilt für die Uhr des Proxmox-Hosts.", 1, 60000},
	{"unsync_grace_minutes", "„Nicht synchron“ melden nach (Minuten)", "Minuten ohne Zeitquelle, 1 bis 1440", 1, 1440},
	{"source_unreachable_minutes", "„Quelle nicht erreichbar“ melden nach (Minuten)", "Minuten ohne Antwort, 5 bis 1440", 5, 1440},
	{"stats_days", "Statistik aufbewahren (Tage)", "Tage, 7 bis 365", 7, 365},
}

// serverForm: /api/server as the settings forms show it.
type serverForm struct {
	Enabled, RateEnabled, LocalEnabled, Orphan  bool
	Allow, Deny, Interval, Burst, Leak, Stratum string
}

type apiServer struct {
	Enabled   bool     `json:"enabled"`
	Allow     []string `json:"allow"`
	Deny      []string `json:"deny"`
	RateLimit struct {
		Enabled  bool `json:"enabled"`
		Interval int  `json:"interval"`
		Burst    int  `json:"burst"`
		Leak     int  `json:"leak"`
	} `json:"ratelimit"`
	Local struct {
		Enabled bool `json:"enabled"`
		Stratum int  `json:"stratum"`
		Orphan  bool `json:"orphan"`
	} `json:"local"`
}

type settingsView struct {
	LoadError     string
	Network       network
	Configured    bool
	StateCode     string
	ServerState   stateLabel
	RemoveText    string
	Wizard        wizardView
	Form          serverForm
	SettingDefs   []settingDef
	SettingValues map[string]string
	ResolveNames  bool
}

func (h *Handler) settings(r *http.Request) (string, string, any) {
	v := settingsView{SettingDefs: settingDefs, SettingValues: map[string]string{}}
	var srv apiServer
	if v.LoadError = h.get(r, "/api/server", nil, &srv); v.LoadError != "" {
		return "settings", "Einstellungen", v
	}
	var set map[string]any
	if v.LoadError = h.get(r, "/api/settings", nil, &set); v.LoadError != "" {
		return "settings", "Einstellungen", v
	}
	if v.LoadError = h.get(r, "/api/network", nil, &v.Network); v.LoadError != "" {
		return "settings", "Einstellungen", v
	}
	itoa := strconv.Itoa
	v.Form = serverForm{Enabled: srv.Enabled, Allow: strings.Join(srv.Allow, "\n"), Deny: strings.Join(srv.Deny, "\n"),
		RateEnabled: srv.RateLimit.Enabled, Interval: itoa(srv.RateLimit.Interval), Burst: itoa(srv.RateLimit.Burst), Leak: itoa(srv.RateLimit.Leak),
		LocalEnabled: srv.Local.Enabled, Stratum: itoa(srv.Local.Stratum), Orphan: srv.Local.Orphan}
	for _, d := range settingDefs {
		if f, ok := toFloat(set[d.Key]); ok {
			v.SettingValues[d.Key] = strconv.FormatFloat(f, 'f', -1, 64)
		}
	}
	v.ResolveNames, _ = set["resolve_client_names"].(bool)
	var st status
	if h.get(r, "/api/status", nil, &st) == "" && st.Server.State != "" {
		v.StateCode = st.Server.State
		v.ServerState = badge("server", st.Server.State)
	}
	v.Configured = v.Network.IPv4 != ""
	v.RemoveText = "PK95 Time beantwortet dann keine Anfragen mehr"
	if v.Network.IPMode == "managed" {
		v.RemoveText += " und nimmt " + v.Network.IPv4 + " wieder von der Schnittstelle"
	}
	v.RemoveText += ". Die Uhr wird weiter abgeglichen."
	v.Wizard = makeWizard(v.Network, "Adresse speichern", true)
	return "settings", "Einstellungen", v
}
