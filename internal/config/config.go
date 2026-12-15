// Package config holds the environment and the stored configuration: settings, the NTP server
// part and the network address (docs/api.md → Settings, Server, Network).
package config

import (
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strings"
)

// Env is the process environment.
type Env struct {
	Listen    string
	DataDir   string
	RunDir    string
	DefaultIP string
	CoreMode  bool
	CoreURL   string
	CoreToken string
	Token     string // standalone API token
	Chronyd   string
	Chronyc   string

	// The standalone web interface (internal/web): on only with a password.
	UIUser         string // PK95_UI_USER, default admin
	UIPassword     string // PK95_UI_PASSWORD
	UIPasswordHash string // PK95_UI_PASSWORD_HASH (bcrypt), wins over UIPassword
	UIURL          string // PK95_UI_URL, the interface's HTTPS address (passkeys)
	TrustedProxies string // PK95_TRUSTED_PROXIES, see web.Config; ignored in Core mode

	// Demo (PK95_DEMO=1, internal/demo): every backend is a fake, the data live in a temporary
	// directory. Ignored in Core mode.
	Demo bool
}

// UIEnabled reports whether the web interface runs: with a password or in the demo.
func (e Env) UIEnabled() bool { return e.Demo || e.UIPassword != "" || e.UIPasswordHash != "" }

// FromEnv reads the environment.
func FromEnv() Env {
	e := Env{
		Listen:    getenv("PK95TIME_LISTEN", "0.0.0.0:8123"),
		DataDir:   getenv("PK95TIME_DATA_DIR", "/var/lib/pk95time"),
		RunDir:    getenv("PK95TIME_RUN_DIR", "/run/pk95time"),
		DefaultIP: strings.TrimSpace(os.Getenv("PK95TIME_DEFAULT_IP")),
		CoreMode:  os.Getenv("PK95_CORE_MODE") == "1",
		CoreURL:   os.Getenv("PK95_CORE_URL"),
		CoreToken: os.Getenv("PK95_CORE_TOKEN"),
		Token:     os.Getenv("PK95TIME_TOKEN"),
		Chronyd:   getenv("PK95TIME_CHRONYD", "chronyd"),
		Chronyc:   getenv("PK95TIME_CHRONYC", "chronyc"),

		UIUser:         strings.TrimSpace(getenv("PK95_UI_USER", "admin")),
		UIPassword:     os.Getenv("PK95_UI_PASSWORD"),
		UIPasswordHash: strings.TrimSpace(os.Getenv("PK95_UI_PASSWORD_HASH")),
		UIURL:          strings.TrimSpace(os.Getenv("PK95_UI_URL")),
		Demo:           Flag(os.Getenv("PK95_DEMO")) && os.Getenv("PK95_CORE_MODE") != "1",
		TrustedProxies: os.Getenv("PK95_TRUSTED_PROXIES"),
	}
	if e.CoreMode {
		e.TrustedProxies = ""
	}
	return e
}

// Flag reads a switch: 1, true, yes or on.
func Flag(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ---------------------------------------------------------------- settings

// Settings are the app settings (GET/PUT /api/settings).
type Settings struct {
	MinSources               int  `json:"min_sources"`
	OffsetWarnMS             int  `json:"offset_warn_ms"`
	UnsyncGraceMinutes       int  `json:"unsync_grace_minutes"`
	SourceUnreachableMinutes int  `json:"source_unreachable_minutes"`
	StatsDays                int  `json:"stats_days"`
	ResolveClientNames       bool `json:"resolve_client_names"`
}

// DefaultSettings returns the defaults.
func DefaultSettings() Settings {
	return Settings{MinSources: 1, OffsetWarnMS: 100, UnsyncGraceMinutes: 10, SourceUnreachableMinutes: 30,
		StatsDays: 90}
}

// Validate checks the settings; errors are keyed by JSON path.
func (s Settings) Validate() map[string]string {
	errs := map[string]string{}
	rng(errs, "min_sources", s.MinSources, 1, 5)
	rng(errs, "offset_warn_ms", s.OffsetWarnMS, 1, 60000)
	rng(errs, "unsync_grace_minutes", s.UnsyncGraceMinutes, 1, 1440)
	rng(errs, "source_unreachable_minutes", s.SourceUnreachableMinutes, 5, 1440)
	rng(errs, "stats_days", s.StatsDays, 7, 365)
	return errs
}

func rng(errs map[string]string, key string, v, lo, hi int) {
	if v < lo || v > hi {
		errs[key] = fmt.Sprintf("Erlaubt: %d bis %d.", lo, hi)
	}
}

// ---------------------------------------------------------------- server

// RateLimit is chrony's ratelimit directive.
type RateLimit struct {
	Enabled  bool `json:"enabled"`
	Interval int  `json:"interval"`
	Burst    int  `json:"burst"`
	Leak     int  `json:"leak"`
}

// Local is chrony's local directive (answer from the own clock without sources).
type Local struct {
	Enabled bool `json:"enabled"`
	Stratum int  `json:"stratum"`
	Orphan  bool `json:"orphan"`
}

// NTS is reserved for an NTS server (not in 1.0).
type NTS struct {
	Enabled bool `json:"enabled"`
}

// Server is the NTP server part (GET/PUT /api/server).
type Server struct {
	Enabled   bool      `json:"enabled"`
	Allow     []string  `json:"allow"`
	Deny      []string  `json:"deny"`
	RateLimit RateLimit `json:"ratelimit"`
	Local     Local     `json:"local"`
	NTS       NTS       `json:"nts"`
}

// DefaultAllow are the private IPv4 networks, ULA and link-local IPv6.
var DefaultAllow = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"}

// DefaultServer returns the defaults.
func DefaultServer() Server {
	return Server{
		Enabled:   true,
		Allow:     append([]string(nil), DefaultAllow...),
		Deny:      []string{},
		RateLimit: RateLimit{Enabled: true, Interval: 3, Burst: 8, Leak: 2},
		Local:     Local{Enabled: true, Stratum: 10, Orphan: true},
	}
}

// Normalize fixes nil slices and canonicalises the CIDRs (call after Validate).
func (s *Server) Normalize() {
	if s.Allow == nil {
		s.Allow = []string{}
	}
	if s.Deny == nil {
		s.Deny = []string{}
	}
	for i, v := range s.Allow {
		if p, err := ParsePrefix(v); err == nil {
			s.Allow[i] = p.String()
		}
	}
	for i, v := range s.Deny {
		if p, err := ParsePrefix(v); err == nil {
			s.Deny[i] = p.String()
		}
	}
}

// Validate checks the server part.
func (s Server) Validate() map[string]string {
	errs := map[string]string{}
	checkCIDRs(errs, "allow", s.Allow)
	checkCIDRs(errs, "deny", s.Deny)
	if s.Enabled && len(s.Allow) == 0 {
		if _, ok := errs["allow"]; !ok {
			errs["allow"] = "Mindestens ein Netz angeben, sonst bekommt kein Client die Zeit."
		}
	}
	rng(errs, "ratelimit.interval", s.RateLimit.Interval, -4, 12)
	rng(errs, "ratelimit.burst", s.RateLimit.Burst, 1, 255)
	rng(errs, "ratelimit.leak", s.RateLimit.Leak, 0, 4)
	rng(errs, "local.stratum", s.Local.Stratum, 1, 15)
	if s.NTS.Enabled {
		errs["nts.enabled"] = "NTS für Clients folgt in einer späteren Version."
	}
	return errs
}

// ParsePrefix parses a CIDR or a bare address (as /32 or /128) and masks it.
func ParsePrefix(v string) (netip.Prefix, error) {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, "/") {
		a, err := netip.ParseAddr(v)
		if err != nil || a.Zone() != "" || a.Is4In6() {
			return netip.Prefix{}, fmt.Errorf("invalid address")
		}
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(v)
	if err != nil {
		return netip.Prefix{}, err
	}
	if p.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("mapped address")
	}
	return p.Masked(), nil
}

func checkCIDRs(errs map[string]string, key string, list []string) {
	if len(list) > 50 {
		errs[key] = "Höchstens 50 Einträge."
		return
	}
	seen := map[netip.Prefix]bool{}
	for i, v := range list {
		k := fmt.Sprintf("%s.%d", key, i)
		p, err := ParsePrefix(v)
		if err != nil {
			errs[k] = "Ungültiges Netz (z. B. 192.168.0.0/16 oder fd00::/8)."
			continue
		}
		if seen[p] {
			errs[k] = "Doppelt."
		}
		seen[p] = true
	}
}

// ---------------------------------------------------------------- network

// Network is the server's own address (GET/PUT /api/network, without the defaults).
type Network struct {
	IPMode  string `json:"ip_mode"` // managed | existing
	IPv4    string `json:"ipv4"`
	IPv6    string `json:"ipv6"`
	DNSName string `json:"dns_name"`
}

// Configured reports whether a server address is set.
func (n Network) Configured() bool { return n.IPv4 != "" }

// DefaultNetwork is the state before setup.
func DefaultNetwork() Network { return Network{IPMode: "managed"} }

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidHostname checks an FQDN (lowercase labels a-z0-9-, at least two labels).
func ValidHostname(h string) bool {
	if len(h) == 0 || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !labelRE.MatchString(l) {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- presets

// Preset is a named set of public time servers (GET /api/sources/presets).
type Preset struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Pool    bool     `json:"pool"`
	Servers []string `json:"servers"`
	NTS     bool     `json:"nts"`
	Smear   bool     `json:"smear"`
	Help    string   `json:"help"`
}

// PTBName is the name of the PTB preset. Before 1.0.1 it was OldPTBName; sources that still carry
// the old default are renamed once at start (monitor).
const (
	PTBName    = "PTB (amtliche Zeit Deutschlands)"
	OldPTBName = "PTB Braunschweig"
)

// Presets is static per app version.
var Presets = []Preset{
	{ID: "ptb", Name: PTBName, Servers: []string{"ptbtime1.ptb.de", "ptbtime2.ptb.de", "ptbtime3.ptb.de"},
		Help: "Gesetzliche Zeit für Deutschland, Stratum 1."},
	{ID: "cloudflare", Name: "Cloudflare", Servers: []string{"time.cloudflare.com"}, NTS: true,
		Help: "Anycast, unterstützt NTS."},
	{ID: "google", Name: "Google",
		Servers: []string{"time1.google.com", "time2.google.com", "time3.google.com", "time4.google.com"},
		Smear:   true, Help: "Verschmiert Schaltsekunden. Nicht mit anderen Quellen mischen."},
	{ID: "pool-de", Name: "NTP-Pool Deutschland", Pool: true, Servers: []string{"de.pool.ntp.org"},
		Help: "Freiwillige Server, wechseln laufend."},
}

// PresetByID returns a preset.
func PresetByID(id string) (Preset, bool) {
	for _, p := range Presets {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}
