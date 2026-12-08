package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/monitor"
	"pk95time/internal/store"
)

const dayMS = int64(24 * 60 * 60 * 1000)

// ---------------------------------------------------------------- status and dashboard

func (a *API) handleStatus(w http.ResponseWriter, _ *http.Request) {
	st := a.d.Monitor.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    a.d.Version,
		"core_mode":  a.d.CoreMode,
		"started_at": a.d.Monitor.Started().UnixMilli(),
		"chronyd":    st.Chronyd,
		"server":     st.Server,
		"sync":       st.Sync,
		"now":        a.d.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"warnings":   st.Warnings,
	})
}

func (a *API) handleDashboard(w http.ResponseWriter, _ *http.Request) {
	st := a.d.Monitor.Status()
	totals, err := a.d.Store.ClientWindowTotals(a.d.Now().UnixMilli(), dayMS)
	if err != nil {
		internalError(w, err)
		return
	}
	sources := map[string]int{"total": 0, "reachable": 0, "selected": 0}
	for _, s := range st.Sources {
		if s.State == "disabled" {
			continue
		}
		sources["total"]++
		if s.State == "ok" {
			sources["reachable"]++
		}
		for _, x := range s.Servers {
			if x.State == "selected" {
				sources["selected"]++
			}
		}
	}
	server := map[string]any{"state": st.Server.State, "ipv4": "", "ipv6": ""}
	if st.Server.IPv4 != nil {
		server["ipv4"] = st.Server.IPv4.Address
	}
	if st.Server.IPv6 != nil {
		server["ipv6"] = st.Server.IPv6.Address
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sync": map[string]any{"state": st.Sync.State, "reference": st.Sync.Reference, "stratum": st.Sync.Stratum,
			"offset_ms": st.Sync.OffsetMS, "rms_offset_ms": st.Sync.RMSOffsetMS, "last_sync_at": st.Sync.LastSyncAt},
		"server":   server,
		"sources":  sources,
		"clients":  totals,
		"warnings": st.Warnings,
	})
}

// ---------------------------------------------------------------- network

func (a *API) networkView(r *http.Request) map[string]any {
	n := a.d.Monitor.Network()
	return map[string]any{"ip_mode": n.IPMode, "ipv4": n.IPv4, "ipv6": n.IPv6, "dns_name": n.DNSName,
		"defaults": a.d.Monitor.Defaults(r.Context())}
}

func (a *API) handleNetwork(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.networkView(r))
}

func (a *API) handleNetworkUpdate(w http.ResponseWriter, r *http.Request) {
	n := a.d.Monitor.Network()
	if !decode(w, r, &n) {
		return
	}
	n.IPv4, n.IPv6 = strings.TrimSpace(n.IPv4), strings.TrimSpace(n.IPv6)
	n.DNSName = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n.DNSName)), ".")
	if errs := a.d.Monitor.ValidateNetwork(n); len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	if err := a.d.Monitor.SetNetwork(r.Context(), n); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.networkView(r))
}

func (a *API) handleNetworkDelete(w http.ResponseWriter, r *http.Request) {
	if err := a.d.Monitor.ClearNetwork(r.Context()); err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleNetworkCheck(w http.ResponseWriter, r *http.Request) {
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = "managed"
	}
	errs := map[string]string{}
	if ip == "" {
		errs["ip"] = "Pflichtfeld."
	}
	if mode != "managed" && mode != "existing" {
		errs["mode"] = "Ungültige Auswahl."
	}
	if len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	writeJSON(w, http.StatusOK, a.d.Monitor.CheckAddress(r.Context(), ip, mode))
}

// ---------------------------------------------------------------- sources

type sourceView struct {
	store.Source
	State   string               `json:"state"`
	Servers []monitor.ServerLive `json:"servers"`
}

func (a *API) sourceViews(list []store.Source) []sourceView {
	live := map[int64]monitor.SourceLive{}
	for _, s := range a.d.Monitor.Status().Sources {
		live[s.ID] = s
	}
	out := make([]sourceView, 0, len(list))
	for _, s := range list {
		v := sourceView{Source: s, State: "pending", Servers: []monitor.ServerLive{}}
		if !s.Enabled {
			v.State = "disabled"
		}
		if l, ok := live[s.ID]; ok {
			v.State, v.Servers = l.State, l.Servers
		}
		out = append(out, v)
	}
	return out
}

func (a *API) handleSources(w http.ResponseWriter, _ *http.Request) {
	list, err := a.d.Store.ListSources()
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": a.sourceViews(list),
		"min_sources": a.d.Monitor.Settings().MinSources})
}

func (a *API) handleSource(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	s, err := a.d.Store.GetSource(id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Nicht gefunden.")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.sourceViews([]store.Source{s})[0])
}

func (a *API) handlePresets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, config.Presets)
}

// sourceInput holds the writable fields; nil means "not sent".
type sourceInput struct {
	Kind       *string `json:"kind"`
	Preset     *string `json:"preset"`
	Address    *string `json:"address"`
	Name       *string `json:"name"`
	NTS        *bool   `json:"nts"`
	IBurst     *bool   `json:"iburst"`
	Prefer     *bool   `json:"prefer"`
	MaxSources *int    `json:"max_sources"`
	MinPoll    *int    `json:"min_poll"`
	MaxPoll    *int    `json:"max_poll"`
	Enabled    *bool   `json:"enabled"`
}

func (in sourceInput) apply(s *store.Source) {
	set := func(dst *string, v *string) {
		if v != nil {
			*dst = strings.TrimSpace(*v)
		}
	}
	setB := func(dst *bool, v *bool) {
		if v != nil {
			*dst = *v
		}
	}
	setI := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	set(&s.Address, in.Address)
	set(&s.Name, in.Name)
	setB(&s.NTS, in.NTS)
	setB(&s.IBurst, in.IBurst)
	setB(&s.Prefer, in.Prefer)
	setI(&s.MaxSources, in.MaxSources)
	setI(&s.MinPoll, in.MinPoll)
	setI(&s.MaxPoll, in.MaxPoll)
	setB(&s.Enabled, in.Enabled)
}

func isPoolKind(s store.Source) bool {
	if s.Kind == "pool" {
		return true
	}
	p, ok := config.PresetByID(s.Preset)
	return s.Kind == "preset" && ok && p.Pool
}

// validateSource checks s against the rules of docs/api.md; others are the other sources.
func (a *API) validateSource(s *store.Source, others []store.Source) map[string]string {
	errs := map[string]string{}
	switch s.Kind {
	case "pool", "server":
		s.Preset = ""
		s.Address = strings.TrimSuffix(strings.ToLower(s.Address), ".")
		if s.Address == "" {
			errs["address"] = "Pflichtfeld."
		} else if ip, err := netip.ParseAddr(s.Address); err == nil {
			if ip.Zone() != "" || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
				errs["address"] = "Diese Adresse ist nicht erlaubt."
			} else if s.Kind == "pool" {
				errs["address"] = "Ein Pool braucht einen Namen, keine IP-Adresse."
			}
			for _, own := range a.d.Monitor.OwnAddrs() {
				if own == ip.Unmap() {
					errs["address"] = "Das ist die Adresse dieses Zeitservers."
				}
			}
			s.Address = ip.Unmap().String()
		} else if !config.ValidHostname(s.Address) {
			errs["address"] = "Kein gültiger Name oder keine gültige IP-Adresse."
		}
	case "preset":
		s.Address = ""
		p, ok := config.PresetByID(s.Preset)
		if !ok {
			errs["preset"] = "Unbekannte Vorlage."
			break
		}
		if s.NTS && !p.NTS {
			errs["nts"] = "Diese Server unterstützen kein NTS."
		}
		for _, o := range others {
			if o.Kind == "preset" && o.Preset == s.Preset {
				errs["preset"] = "Diese Vorlage ist schon eingetragen."
			}
		}
	default:
		errs["kind"] = "Ungültige Auswahl."
		return errs
	}
	if len([]rune(s.Name)) > 60 {
		errs["name"] = "Höchstens 60 Zeichen."
	}
	if isPoolKind(*s) {
		if s.MaxSources == 0 {
			s.MaxSources = 4
		}
		if s.MaxSources < 1 || s.MaxSources > 16 {
			errs["max_sources"] = "Erlaubt: 1 bis 16."
		}
	} else {
		s.MaxSources = 0
	}
	if s.MinPoll < 4 || s.MinPoll > 17 {
		errs["min_poll"] = "Erlaubt: 4 bis 17."
	}
	if s.MaxPoll < 4 || s.MaxPoll > 17 {
		errs["max_poll"] = "Erlaubt: 4 bis 17."
	} else if s.MinPoll > s.MaxPoll {
		errs["max_poll"] = "Darf nicht kleiner als das Minimum sein."
	}
	if _, bad := errs["address"]; !bad && s.Kind != "preset" {
		taken := chrony.SourceNames(others)
		if _, dup := taken[s.Address]; dup {
			errs["address"] = "Diese Adresse ist schon als Zeitquelle eingetragen."
		}
	} else if _, bad := errs["preset"]; !bad && s.Kind == "preset" {
		taken := chrony.SourceNames(others)
		for name := range chrony.SourceNames([]store.Source{{ID: -1, Kind: "preset", Preset: s.Preset, Enabled: true}}) {
			if _, dup := taken[name]; dup {
				errs["preset"] = fmt.Sprintf("%s ist schon als Zeitquelle eingetragen.", name)
			}
		}
	}
	if s.Enabled {
		return errs
	}
	enabled := 0
	for _, o := range others {
		if o.Enabled {
			enabled++
		}
	}
	if enabled == 0 {
		errs["enabled"] = "Mindestens eine Zeitquelle muss eingeschaltet bleiben."
	}
	return errs
}

func (a *API) handleSourceCreate(w http.ResponseWriter, r *http.Request) {
	var in sourceInput
	if !decode(w, r, &in) {
		return
	}
	a.srcMu.Lock()
	defer a.srcMu.Unlock()
	all, err := a.d.Store.ListSources()
	if err != nil {
		internalError(w, err)
		return
	}
	s := store.Source{IBurst: true, MinPoll: 6, MaxPoll: 10, Enabled: true}
	if in.Kind != nil {
		s.Kind = *in.Kind
	}
	if in.Preset != nil {
		s.Preset = *in.Preset
	}
	in.apply(&s)
	errs := a.validateSource(&s, all)
	if len(all) >= 20 {
		errs["kind"] = "Höchstens 20 Zeitquellen."
	}
	if len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	if s.Name == "" {
		s.Name = defaultName(s)
	}
	now := a.d.Now().UnixMilli()
	s.CreatedAt, s.UpdatedAt = now, now
	s, err = a.d.Store.CreateSource(s)
	if err != nil {
		internalError(w, err)
		return
	}
	if err := a.d.Monitor.ReloadSources(r.Context()); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, a.sourceViews([]store.Source{s})[0])
}

func defaultName(s store.Source) string {
	if p, ok := config.PresetByID(s.Preset); ok && s.Kind == "preset" {
		return p.Name
	}
	return s.Address
}

func (a *API) handleSourceUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in sourceInput
	if !decode(w, r, &in) {
		return
	}
	a.srcMu.Lock()
	defer a.srcMu.Unlock()
	all, err := a.d.Store.ListSources()
	if err != nil {
		internalError(w, err)
		return
	}
	var s store.Source
	var others []store.Source
	found := false
	for _, x := range all {
		if x.ID == id {
			s, found = x, true
		} else {
			others = append(others, x)
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "Nicht gefunden.")
		return
	}
	errs := map[string]string{}
	if in.Kind != nil && *in.Kind != s.Kind {
		errs["kind"] = "Die Art einer Zeitquelle lässt sich nicht ändern."
	}
	if in.Preset != nil && *in.Preset != s.Preset {
		errs["preset"] = "Die Vorlage lässt sich nicht ändern."
	}
	if len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	in.apply(&s)
	if errs := a.validateSource(&s, others); len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	if s.Name == "" {
		s.Name = defaultName(s)
	}
	s.UpdatedAt = max(a.d.Now().UnixMilli(), s.UpdatedAt+1)
	if err := a.d.Store.UpdateSource(s); err != nil {
		internalError(w, err)
		return
	}
	if err := a.d.Monitor.ReloadSources(r.Context()); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.sourceViews([]store.Source{s})[0])
}

func (a *API) handleSourceDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a.srcMu.Lock()
	defer a.srcMu.Unlock()
	all, err := a.d.Store.ListSources()
	if err != nil {
		internalError(w, err)
		return
	}
	found, enabledOthers := false, 0
	var target store.Source
	for _, x := range all {
		if x.ID == id {
			found, target = true, x
		} else if x.Enabled {
			enabledOthers++
		}
	}
	if !found {
		writeError(w, http.StatusNotFound, "Nicht gefunden.")
		return
	}
	if target.Enabled && enabledOthers == 0 {
		writeError(w, http.StatusConflict, "Die letzte Zeitquelle kann nicht gelöscht werden.")
		return
	}
	if err := a.d.Store.DeleteSource(id); err != nil {
		internalError(w, err)
		return
	}
	if err := a.d.Monitor.ReloadSources(r.Context()); err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleSourceTest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Address string `json:"address"`
		NTS     bool   `json:"nts"`
	}
	if !decode(w, r, &in) {
		return
	}
	addr := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(in.Address)), ".")
	if ip, err := netip.ParseAddr(addr); err == nil {
		// Same rules as a server source (validateSource).
		if ip.Zone() != "" || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
			writeFields(w, map[string]string{"address": "Diese Adresse ist nicht erlaubt."})
			return
		}
		addr = ip.Unmap().String()
	} else if !config.ValidHostname(addr) {
		writeFields(w, map[string]string{"address": "Kein gültiger Name oder keine gültige IP-Adresse."})
		return
	}
	if !a.limited(w, "source-test", 5*time.Second) {
		return
	}
	writeJSON(w, http.StatusOK, a.d.Prober.Probe(r.Context(), addr, in.NTS))
}

// ---------------------------------------------------------------- server

func (a *API) handleServer(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.d.Monitor.Server())
}

func (a *API) handleServerUpdate(w http.ResponseWriter, r *http.Request) {
	s := a.d.Monitor.Server()
	if !decode(w, r, &s) {
		return
	}
	if errs := s.Validate(); len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	s.Normalize()
	restarted, err := a.d.Monitor.SetServer(r.Context(), s)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		config.Server
		Restarted bool `json:"restarted"`
	}{a.d.Monitor.Server(), restarted})
}

// ---------------------------------------------------------------- clients

func (a *API) handleClients(w http.ResponseWriter, r *http.Request) {
	hours := 24
	if v := r.URL.Query().Get("hours"); v != "" {
		h, err := strconv.Atoi(v)
		if err != nil || h < 1 || h > 720 {
			writeFields(w, map[string]string{"hours": "Erlaubt: 1 bis 720."})
			return
		}
		hours = h
	}
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	list, err := a.d.Store.ListClients(a.d.Now().UnixMilli(), int64(hours)*60*60*1000)
	if err != nil {
		internalError(w, err)
		return
	}
	items := make([]store.Client, 0, len(list))
	for _, c := range list {
		c.Name = a.d.Monitor.ClientName(c.Address)
		if search != "" && !store.ContainsFold(c.Address, search) && !store.ContainsFold(c.Name, search) {
			continue
		}
		items = append(items, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": len(items), "hours": hours})
}

func (a *API) handleClientsClear(w http.ResponseWriter, _ *http.Request) {
	if err := a.d.Store.ClearClients(); err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------- statistics

func (a *API) handleStats(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("range")
	if name == "" {
		name = "24h"
	}
	rg, ok := store.Ranges[name]
	if !ok {
		writeFields(w, map[string]string{"range": "Erlaubt: 24h, 7d, 30d, 90d."})
		return
	}
	offset, reqs, err := a.d.Store.Stats(a.d.Now().UnixMilli(), rg)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"range": rg.Name, "offset": offset, "requests": reqs})
}

// ---------------------------------------------------------------- client setup

func (a *API) handleClientSetup(w http.ResponseWriter, _ *http.Request) {
	st := a.d.Monitor.Status()
	n := a.d.Monitor.Network()
	srv := a.d.Monitor.Server()
	ready := st.Server.State == "serving"
	msg := ""
	if !ready {
		msg = st.Server.Message
		if msg == "" {
			msg = "Der Zeitserver beantwortet noch keine Anfragen."
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ready": ready, "message": msg, "ipv4": n.IPv4, "ipv6": n.IPv6, "dns_name": n.DNSName, "port": 123,
		"nts": false, "allow": srv.Allow, "stratum": st.Sync.Stratum, "synchronized": st.Sync.Synchronized,
	})
}

// ---------------------------------------------------------------- settings

func (a *API) handleSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.d.Monitor.Settings())
}

func (a *API) handleSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	s := a.d.Monitor.Settings()
	if !decode(w, r, &s) {
		return
	}
	if errs := s.Validate(); len(errs) > 0 {
		writeFields(w, errs)
		return
	}
	if err := a.d.Monitor.SetSettings(s); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.d.Monitor.Settings())
}
