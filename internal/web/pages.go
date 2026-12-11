package web

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The pages follow Core's Time pages (app/Modules/Time, resources/views/modules/time): same
// titles, sections, columns, texts and order. What only Core can do (PK95 DNS records, the
// PK95 AD hint, the skew to Core's clock) is left out.

// segment is one option of a switcher rendered as a link (the server marks the active one).
type segment struct {
	Label, Href string
	On          bool
}

func segments(opts []option, active string, href func(v string) string) []segment {
	out := make([]segment, len(opts))
	for i, o := range opts {
		out[i] = segment{Label: o.Label, Href: href(o.Value), On: o.Value == active}
	}
	return out
}

// warningsView: the warnings partial; Here is the current page (no link to itself).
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
	Network network
	Submit  string // label of the button
	Cancel  bool   // with "Abbrechen"
	IPModes []option
}

// ---------------------------------------------------------------- Übersicht

type overviewView struct {
	LoadError    string
	Status       *status
	Warnings     warningsView
	Unconfigured bool
	NetworkError string
	Wizard       wizardView
	Ranges       []segment
	HasOffsets   bool
	Chart        offsetChart
	StatsError   string
	NowMs        int64
}

func rangeOf(r *http.Request) string {
	if rg := r.URL.Query().Get("bereich"); validOption(ranges, rg) {
		return rg
	}
	return "24h"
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
			v.Wizard = wizardView{Network: n, Submit: "Zeitserver einrichten", IPModes: ipModes}
		}
	}
	v.Ranges = segments(ranges, rg, func(x string) string { return "/?bereich=" + x })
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

type serverRow struct {
	S     liveServer
	State stateLabel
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
			row.Servers = append(row.Servers, serverRow{S: x, State: badge("live", x.State)})
		}
		v.Rows = append(v.Rows, row)
	}
	return "sources", "Zeitquellen", v
}

// ---------------------------------------------------------------- Clients

type clientsView struct {
	LoadError  string
	Search     string
	Ranges     []segment
	Windows    []segment
	Items      []client
	Total      int
	Requests   int64
	Dropped    int64
	HasChart   bool
	Chart      requestsChart
	StatsError string
}

func (h *Handler) clients(r *http.Request) (string, string, any) {
	q := r.URL.Query()
	v := clientsView{Search: strings.TrimSpace(q.Get("suche"))}
	rg, hours := rangeOf(r), "24"
	if validOption(windows, q.Get("stunden")) {
		hours = q.Get("stunden")
	}
	link := func(hs, x string) string {
		u := url.Values{"stunden": {hs}, "bereich": {x}}
		if v.Search != "" {
			u.Set("suche", v.Search)
		}
		return "/clients?" + u.Encode()
	}
	v.Ranges = segments(ranges, rg, func(x string) string { return link(hours, x) })
	v.Windows = segments(windows, hours, func(hs string) string { return link(hs, rg) })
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
	v.Allow = "–"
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
	{"offset_warn_ms", "Warnung ab Abweichung", "Millisekunden, 1 bis 60000. Gilt für die Uhr des Proxmox-Hosts.", 1, 60000},
	{"unsync_grace_minutes", "„Nicht synchron“ melden nach", "Minuten ohne Zeitquelle, 1 bis 1440", 1, 1440},
	{"source_unreachable_minutes", "„Quelle nicht erreichbar“ melden nach", "Minuten ohne Antwort, 5 bis 1440", 5, 1440},
	{"stats_days", "Statistik aufbewahren", "Tage, 7 bis 365", 7, 365},
}

type settingsView struct {
	LoadError   string
	Network     network
	Configured  bool
	StateCode   string
	ServerState stateLabel
	RemoveText  string
	Wizard      wizardView
	Server      map[string]any
	Settings    map[string]any
	SettingDefs []settingDef
}

func (h *Handler) settings(r *http.Request) (string, string, any) {
	v := settingsView{SettingDefs: settingDefs}
	if v.LoadError = h.get(r, "/api/server", nil, &v.Server); v.LoadError != "" {
		return "settings", "Einstellungen", v
	}
	if v.LoadError = h.get(r, "/api/settings", nil, &v.Settings); v.LoadError != "" {
		return "settings", "Einstellungen", v
	}
	if v.LoadError = h.get(r, "/api/network", nil, &v.Network); v.LoadError != "" {
		return "settings", "Einstellungen", v
	}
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
	v.Wizard = wizardView{Network: v.Network, Submit: "Adresse speichern", Cancel: true, IPModes: ipModes}
	return "settings", "Einstellungen", v
}
