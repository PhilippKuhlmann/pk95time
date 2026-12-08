package monitor

import (
	"fmt"
	"math"
	"net/netip"
	"strings"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/events"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
)

// Status is the snapshot behind GET /api/status, /api/dashboard and /api/client-setup.
type Status struct {
	Chronyd  chrony.ProcState `json:"chronyd"`
	Server   ServerStatus     `json:"server"`
	Sync     SyncStatus       `json:"sync"`
	Sources  []SourceLive     `json:"-"`
	Warnings []Warning        `json:"warnings"`
	PolledAt int64            `json:"-"`
}

// ServerStatus is the server object of GET /api/status.
type ServerStatus struct {
	State     string      `json:"state"`
	Message   string      `json:"message"`
	IPMode    string      `json:"ip_mode"`
	Interface string      `json:"interface"`
	IPv4      *AddrStatus `json:"ipv4"`
	IPv6      *AddrStatus `json:"ipv6"`
}

// AddrStatus is one server address.
type AddrStatus struct {
	Address   string `json:"address"`
	Present   bool   `json:"present"`
	Listening bool   `json:"listening"`
	Error     string `json:"error"`

	portProblem bool // port 123 held or not bindable: time.port_in_use
}

// SyncStatus is the sync object of GET /api/status.
type SyncStatus struct {
	State            string  `json:"state"`
	Synchronized     bool    `json:"synchronized"`
	Reference        string  `json:"reference"`
	ReferenceIP      string  `json:"reference_ip"`
	ReferenceID      string  `json:"reference_id"`
	Stratum          int     `json:"stratum"`
	OffsetMS         float64 `json:"offset_ms"`
	LastOffsetMS     float64 `json:"last_offset_ms"`
	RMSOffsetMS      float64 `json:"rms_offset_ms"`
	FrequencyPPM     float64 `json:"frequency_ppm"`
	ResidualFreqPPM  float64 `json:"residual_freq_ppm"`
	SkewPPM          float64 `json:"skew_ppm"`
	RootDelayMS      float64 `json:"root_delay_ms"`
	RootDispersionMS float64 `json:"root_dispersion_ms"`
	UpdateIntervalS  float64 `json:"update_interval_s"`
	Leap             string  `json:"leap"`
	LastSyncAt       int64   `json:"last_sync_at"`
	Since            int64   `json:"since"`
}

// SourceLive is the live part of a source object.
type SourceLive struct {
	ID      int64        `json:"-"`
	State   string       `json:"state"`
	Servers []ServerLive `json:"servers"`
}

// ServerLive is one resolved server of a source.
type ServerLive struct {
	Name     string   `json:"name"`
	Address  string   `json:"address"`
	State    string   `json:"state"`
	Stratum  int      `json:"stratum"`
	PollS    float64  `json:"poll_s"`
	Reach    int      `json:"reach"`
	LastRxS  *int64   `json:"last_rx_s"`
	OffsetMS float64  `json:"offset_ms"`
	ErrorMS  float64  `json:"error_ms"`
	Samples  int      `json:"samples"`
	StdDevMS float64  `json:"std_dev_ms"`
	FreqPPM  float64  `json:"freq_ppm"`
	SkewPPM  float64  `json:"skew_ppm"`
	NTS      *NTSInfo `json:"nts"`
}

// NTSInfo is the NTS state of a server.
type NTSInfo struct {
	OK         bool `json:"ok"`
	Cookies    int  `json:"cookies"`
	KEFailures int  `json:"ke_failures"`
}

// Warning is one entry of warnings[].
type Warning struct {
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (m *Monitor) emptyStatus() Status {
	return Status{
		Chronyd:  chrony.ProcState{State: "starting"},
		Server:   ServerStatus{State: "unconfigured", IPMode: m.network.IPMode, IPv4: &AddrStatus{}},
		Sync:     SyncStatus{State: "starting", Leap: "unsynchronised"},
		Warnings: []Warning{},
	}
}

const ms = 1000.0

// evaluate builds the snapshot and sends the events of state changes.
func (m *Monitor) evaluate(now time.Time, proc chrony.ProcState, bind chrony.BindState, live liveData) Status {
	info, _ := m.o.Net.Info()
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.snap
	st := Status{Chronyd: proc, Warnings: []Warning{}, PolledAt: now.UnixMilli()}
	if st.Chronyd.State == "" {
		st.Chronyd.State = "stopped"
	}
	st.Server = m.serverStatusLocked(info.Interface, bind, live.ok)
	st.Sync = m.syncStatusLocked(now, prev.Sync, live)
	st.Sources = m.sourcesLiveLocked(now, live)

	m.serverEventsLocked(st.Server)
	m.syncEventsLocked(now, st.Sync)
	if live.ok {
		m.sourceEventsLocked(now, st.Sources)
	}
	st.Warnings = m.warningsLocked(st, live)
	return st
}

// ---------------------------------------------------------------- server

func (m *Monitor) serverStatusLocked(iface string, bind chrony.BindState, chronyOK bool) ServerStatus {
	n := m.network
	s := ServerStatus{IPMode: n.IPMode, Interface: iface, IPv4: &AddrStatus{Address: n.IPv4}}
	if n.IPv6 != "" {
		s.IPv6 = &AddrStatus{Address: n.IPv6}
	}
	if !n.Configured() {
		s.State = "unconfigured"
		s.Message = "Noch keine Server-Adresse eingerichtet. PK95 Time gleicht die Uhr ab, beantwortet aber keine Anfragen."
		return s
	}
	if !m.server.Enabled {
		s.State = "disabled"
		s.Message = "Der Zeitserver ist ausgeschaltet. PK95 Time gleicht nur die Uhr ab."
		return s
	}
	worst := 0 // 0 serving, 1 port_in_use, 2 ip_missing, 3 ip_conflict
	states := []string{"serving", "port_in_use", "ip_missing", "ip_conflict"}
	check := func(as *AddrStatus) {
		a, ok := parseAddr(as.Address)
		if !ok {
			return
		}
		as.Address = a.String()
		as.Present = m.o.Net.Present(a)
		_, bindErr := bind.Errors[as.Address]
		served := m.renderedServe && (a.Is4() || m.renderedV6 == as.Address)
		as.Listening = served && chronyOK && !bindErr && m.o.Net.Listening(a)
		level := 0
		if mac, c := m.conflicts[as.Address]; c {
			as.Error = fmt.Sprintf("Ein anderes Gerät%s nutzt die Adresse %s.", macSuffix(mac), as.Address)
			level = 3
		} else if e, ok := m.ensureErr[as.Address]; ok {
			as.Error, level = e, 2
		} else if !as.Present {
			as.Error, level = fmt.Sprintf("Die Adresse %s ist im LXC nicht vorhanden.", as.Address), 2
		} else if m.held[as.Address] {
			as.Error, level, as.portProblem = netcfg.HeldMessage(a), 1, true
		} else if bindErr || m.forceClientOnly {
			as.Error, level, as.portProblem = fmt.Sprintf("Port 123 auf %s ist belegt.", as.Address), 1, true
		}
		worst = max(worst, level)
	}
	check(s.IPv4)
	if s.IPv6 != nil {
		check(s.IPv6)
	}
	s.State = states[worst]
	switch s.State {
	case "port_in_use":
		s.Message = "Ein anderer Dienst hält Port 123. PK95 Time gleicht die Uhr weiter ab und versucht es jede Minute erneut."
	case "ip_missing", "ip_conflict":
		s.Message = firstError(s)
	}
	return s
}

func firstError(s ServerStatus) string {
	if s.IPv4 != nil && s.IPv4.Error != "" {
		return s.IPv4.Error
	}
	if s.IPv6 != nil {
		return s.IPv6.Error
	}
	return ""
}

func macSuffix(mac string) string {
	if mac == "" {
		return ""
	}
	return " (MAC " + mac + ")"
}

func (m *Monitor) serverEventsLocked(s ServerStatus) {
	for _, as := range []*AddrStatus{s.IPv4, s.IPv6} {
		if as == nil || as.Address == "" {
			continue
		}
		a, _ := parseAddr(as.Address)
		fam := "ipv4"
		if a.Is6() {
			fam = "ipv6"
		}
		if as.portProblem && !m.ev.portSent[as.Address] {
			m.ev.portSent[as.Address] = true
			m.o.Events.Send(events.PortInUse, fmt.Sprintf("Zeitserver: Port 123 auf %s belegt", as.Address),
				"Ein anderer Dienst hält Port 123/udp. PK95 Time gleicht die Uhr weiter ab, beantwortet aber keine Anfragen, bis der Port frei ist.",
				map[string]any{"ip": as.Address, "family": fam, "holder": ""})
		}
		mac, conflict := m.conflicts[as.Address]
		if conflict && !m.ev.conflictSent[as.Address] {
			m.ev.conflictSent[as.Address] = true
			m.o.Events.Send(events.IPConflict, fmt.Sprintf("Zeitserver: Adresse %s doppelt vergeben", as.Address),
				fmt.Sprintf("Ein anderes Gerät%s antwortet auf %s. PK95 Time nutzt die Adresse nicht, bis sie wieder frei ist.",
					macSuffix(mac), as.Address),
				map[string]any{"ip": as.Address, "mac": mac})
		}
		if !conflict {
			delete(m.ev.conflictSent, as.Address)
		}
		if as.Error != "" {
			m.ev.problem = true
		}
	}
	if s.State == "serving" && m.ev.problem && s.IPv4 != nil && s.IPv4.Listening &&
		(s.IPv6 == nil || s.IPv6.Listening) {
		m.ev.problem = false
		m.ev.portSent = map[string]bool{}
		m.retryDelay = 0
		data := map[string]any{"ipv4": s.IPv4.Address, "ipv6": ""}
		if s.IPv6 != nil {
			data["ipv6"] = s.IPv6.Address
		}
		m.o.Events.Send(events.Serving, "Zeitserver antwortet wieder",
			"PK95 Time beantwortet wieder Anfragen auf allen Adressen.", data)
	}
}

// ---------------------------------------------------------------- sync

func (m *Monitor) syncStatusLocked(now time.Time, prev SyncStatus, live liveData) SyncStatus {
	s := SyncStatus{Leap: "unsynchronised", LastSyncAt: m.ev.lastSyncAt}
	starting := now.Sub(m.started) < startingWindow
	if !live.ok {
		s.State = "unsynced"
		if starting {
			s.State = "starting"
		}
		s.Since = sinceFor(prev, s.State, now)
		return s
	}
	t := live.tracking
	selected := ""
	for _, r := range live.sources {
		if r.State == "*" {
			selected = r.Name
			if selected == "" {
				selected = r.Address
			}
		}
	}
	s.Synchronized = t.Synchronised()
	switch {
	case s.Synchronized:
		s.State = "synced"
	case t.Local():
		s.State = "local"
	default:
		s.State = "unsynced"
	}
	if s.State != "synced" && starting {
		s.State = "starting"
	}
	s.ReferenceID = t.RefID
	s.ReferenceIP = t.RefAddr
	s.Reference = selected
	if s.Reference == "" {
		s.Reference = t.RefAddr
	}
	if t.Local() {
		s.Reference, s.ReferenceIP = "Lokale Uhr", ""
	}
	s.Stratum = t.Stratum
	s.OffsetMS = store.Round3(-t.Correction * ms)
	s.LastOffsetMS = store.Round3(t.LastOffset * ms)
	s.RMSOffsetMS = store.Round3(t.RMSOffset * ms)
	s.FrequencyPPM = store.Round3(t.Frequency)
	s.ResidualFreqPPM = store.Round3(t.ResidFreq)
	s.SkewPPM = store.Round3(t.Skew)
	s.RootDelayMS = store.Round3(t.RootDelay * ms)
	s.RootDispersionMS = store.Round3(t.RootDispersion * ms)
	s.UpdateIntervalS = math.Round(t.UpdateInterval*10) / 10
	s.Leap = t.LeapState()
	if s.Synchronized {
		if rt := t.RefTimeMS(); rt > 0 {
			m.ev.lastSyncAt = rt
		}
	}
	s.LastSyncAt = m.ev.lastSyncAt
	s.Since = sinceFor(prev, s.State, now)
	return s
}

func sinceFor(prev SyncStatus, state string, now time.Time) int64 {
	if prev.State == state && prev.Since != 0 {
		return prev.Since
	}
	return now.UnixMilli()
}

func (m *Monitor) syncEventsLocked(now time.Time, s SyncStatus) {
	switch s.State {
	case "synced":
		if m.ev.unsyncedSent {
			down := int(now.Sub(m.ev.unsyncedSince).Minutes())
			m.o.Events.Send(events.Synced, "Zeitserver wieder synchron",
				fmt.Sprintf("PK95 Time folgt wieder %s (Stratum %d, Abweichung %s).", s.Reference, s.Stratum, fmtMS(s.OffsetMS)),
				map[string]any{"reference": s.Reference, "stratum": s.Stratum, "offset_ms": s.OffsetMS, "down_minutes": down})
		}
		m.ev.unsyncedSent = false
		m.ev.unsyncedSince = time.Time{}
	case "starting":
	default:
		if m.ev.unsyncedSince.IsZero() {
			m.ev.unsyncedSince = now
		}
		grace := time.Duration(m.settings.UnsyncGraceMinutes) * time.Minute
		if !m.ev.unsyncedSent && now.Sub(m.ev.unsyncedSince) >= grace {
			m.ev.unsyncedSent = true
			body := "Keine Zeitquelle ist erreichbar und es gibt keine Rückfallebene. Clients bekommen keine Zeit."
			if s.State == "local" {
				body = "Keine Zeitquelle ist erreichbar. Der Server antwortet aus der eigenen Uhr (lokales Stratum), die Zeit kann abdriften."
			}
			m.o.Events.Send(events.Unsynced, "Zeitserver nicht synchron", body,
				map[string]any{"state": s.State, "last_sync_at": s.LastSyncAt})
		}
	}
}

// ---------------------------------------------------------------- sources

func (m *Monitor) sourcesLiveLocked(now time.Time, live liveData) []SourceLive {
	names := chrony.SourceNames(m.sources)
	byAddr := map[string]int64{}
	for _, s := range m.sources {
		if s.Kind != "preset" {
			byAddr[strings.ToLower(s.Address)] = s.ID
		}
	}
	stats := map[string]chrony.SourceStatsRow{}
	for _, x := range live.stats {
		stats[x.Address] = x
	}
	auth := map[string]chrony.AuthRow{}
	for _, x := range live.auth {
		auth[x.Address] = x
	}
	servers := map[int64][]ServerLive{}
	for _, r := range live.sources {
		id, ok := names[strings.ToLower(r.Name)]
		if !ok {
			id, ok = byAddr[strings.ToLower(r.Address)]
		}
		if !ok {
			continue
		}
		name := r.Name
		if name == "" {
			name = r.Address
		}
		sl := ServerLive{Name: name, Address: r.Address, State: r.SelectState(), Stratum: r.Stratum,
			PollS: math.Pow(2, float64(r.Poll)), Reach: r.Reach,
			OffsetMS: store.Round3(-r.Offset * ms), ErrorMS: store.Round3(r.Error * ms)}
		if _, err := netip.ParseAddr(r.Address); err != nil {
			sl.Address = "" // not resolved yet
		}
		if r.LastRx < chrony.Never {
			v := r.LastRx
			sl.LastRxS = &v
		}
		if x, ok := stats[r.Address]; ok {
			sl.Samples, sl.StdDevMS = x.Samples, store.Round3(x.StdDev*ms)
			sl.FreqPPM, sl.SkewPPM = store.Round3(x.Freq), store.Round3(x.Skew)
		}
		if a, ok := auth[r.Address]; ok && a.Mode == "NTS" {
			sl.NTS = &NTSInfo{OK: a.Cookies > 0, Cookies: a.Cookies, KEFailures: a.KEAttempts}
		}
		servers[id] = append(servers[id], sl)
	}
	out := make([]SourceLive, 0, len(m.sources))
	for _, s := range m.sources {
		list := servers[s.ID]
		if list == nil {
			list = []ServerLive{}
		}
		sortServers(list)
		out = append(out, SourceLive{ID: s.ID, State: m.sourceStateLocked(now, s, list, live.ok), Servers: list})
	}
	return out
}

func (m *Monitor) sourceStateLocked(now time.Time, s store.Source, list []ServerLive, chronyOK bool) string {
	if !s.Enabled {
		return "disabled"
	}
	reachable, ntsFailed := false, s.NTS && len(list) > 0
	for _, x := range list {
		if x.Reach != 0 {
			reachable = true
		}
		if x.NTS == nil || x.NTS.Cookies > 0 || x.NTS.KEFailures == 0 {
			ntsFailed = false
		}
	}
	if reachable {
		return "ok"
	}
	if ntsFailed {
		return "nts_failed"
	}
	since := m.started
	if t := time.UnixMilli(s.UpdatedAt); t.After(since) {
		since = t
	}
	if !chronyOK || now.Sub(since) < startingWindow {
		return "pending"
	}
	return "unreachable"
}

func (m *Monitor) sourceEventsLocked(now time.Time, list []SourceLive) {
	limit := time.Duration(m.settings.SourceUnreachableMinutes) * time.Minute
	alive := map[int64]bool{}
	for _, sl := range list {
		alive[sl.ID] = true
		src := m.sourceByIDLocked(sl.ID)
		name := sourceLabel(src)
		switch sl.State {
		case "ok":
			if m.ev.srcSent[sl.ID] {
				down := int(now.Sub(m.ev.srcDown[sl.ID]).Minutes())
				m.o.Events.Send(events.SourceReachable, fmt.Sprintf("Zeitquelle %s wieder erreichbar", name),
					fmt.Sprintf("%s antwortet wieder.", name),
					map[string]any{"source_id": sl.ID, "source": name, "down_minutes": down})
			}
			delete(m.ev.srcSent, sl.ID)
			delete(m.ev.srcDown, sl.ID)
			m.ev.srcLastOK[sl.ID] = now.UnixMilli()
		case "disabled":
			delete(m.ev.srcSent, sl.ID)
			delete(m.ev.srcDown, sl.ID)
		default: // pending, unreachable, nts_failed
			if _, ok := m.ev.srcDown[sl.ID]; !ok {
				m.ev.srcDown[sl.ID] = now
			}
			if !m.ev.srcSent[sl.ID] && now.Sub(m.ev.srcDown[sl.ID]) >= limit {
				m.ev.srcSent[sl.ID] = true
				body := fmt.Sprintf("%s antwortet seit %d Minuten nicht.", name, int(now.Sub(m.ev.srcDown[sl.ID]).Minutes()))
				if sl.State == "nts_failed" {
					body = fmt.Sprintf("Der NTS-Schlüsselaustausch mit %s scheitert. Die Quelle wird nicht genutzt.", name)
				}
				m.o.Events.Send(events.SourceUnreachable, fmt.Sprintf("Zeitquelle %s nicht erreichbar", name), body,
					map[string]any{"source_id": sl.ID, "source": name, "last_rx_at": m.ev.srcLastOK[sl.ID]})
			}
		}
	}
	for id := range m.ev.srcDown {
		if !alive[id] {
			delete(m.ev.srcDown, id)
			delete(m.ev.srcSent, id)
			delete(m.ev.srcLastOK, id)
		}
	}
}

func (m *Monitor) sourceByIDLocked(id int64) store.Source {
	for _, s := range m.sources {
		if s.ID == id {
			return s
		}
	}
	return store.Source{ID: id}
}

func sourceLabel(s store.Source) string {
	if s.Name != "" {
		return s.Name
	}
	if s.Address != "" {
		return s.Address
	}
	if p, ok := config.PresetByID(s.Preset); ok {
		return p.Name
	}
	return fmt.Sprintf("Quelle %d", s.ID)
}

// ---------------------------------------------------------------- warnings

func (m *Monitor) warningsLocked(st Status, live liveData) []Warning {
	w := []Warning{}
	add := func(level, code, msg string) { w = append(w, Warning{level, code, msg}) }
	switch st.Server.State {
	case "port_in_use":
		add("critical", "port_in_use", firstError(st.Server)+" Auf dieser Adresse beantwortet PK95 Time keine Anfragen.")
	case "ip_missing":
		add("critical", "ip_missing", st.Server.Message)
	case "ip_conflict":
		add("critical", "ip_conflict", st.Server.Message)
	}
	switch st.Chronyd.State {
	case "restarting", "stopped":
		msg := "chronyd läuft nicht."
		if st.Chronyd.LastExit != "" {
			msg = "chronyd läuft nicht (" + st.Chronyd.LastExit + ")."
		}
		add("critical", "chronyd", msg)
	}
	switch st.Sync.State {
	case "unsynced":
		add("critical", "unsynced", "Keine Zeitquelle ist erreichbar. Der Server ist nicht synchron.")
	case "local":
		add("warning", "local", "Keine Zeitquelle ist erreichbar. Der Server antwortet aus der eigenen Uhr (Stratum "+
			fmt.Sprint(m.server.Local.Stratum)+").")
	}
	if m.ev.offsetSent {
		add("warning", "offset_high", fmt.Sprintf("Die Uhr des Proxmox-Hosts weicht um %s ab.", fmtMS(st.Sync.OffsetMS)))
	}
	reachable := 0
	for _, sl := range st.Sources {
		if sl.State == "unreachable" || sl.State == "nts_failed" {
			if m.ev.srcSent[sl.ID] {
				add("warning", "source_unreachable", fmt.Sprintf("Zeitquelle „%s“ ist nicht erreichbar.",
					sourceLabel(m.sourceByIDLocked(sl.ID))))
			}
		}
		for _, x := range sl.Servers {
			if x.Reach != 0 {
				reachable++
			}
		}
	}
	if live.ok && st.Sync.State != "starting" && reachable < m.settings.MinSources {
		add("warning", "few_sources", fmt.Sprintf("Nur %d Zeitserver erreichbar, verlangt sind mindestens %d.",
			reachable, m.settings.MinSources))
	}
	smear, other := false, false
	for _, s := range m.sources {
		if !s.Enabled {
			continue
		}
		if p, ok := config.PresetByID(s.Preset); ok && s.Kind == "preset" && p.Smear {
			smear = true
		} else {
			other = true
		}
	}
	if smear && other {
		add("warning", "mixed_smear", "Google verschmiert Schaltsekunden. Zusammen mit anderen Quellen weicht die Zeit bei einer Schaltsekunde ab.")
	}
	return w
}
