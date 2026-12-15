package config

import (
	"testing"
)

func TestFromEnv(t *testing.T) {
	t.Setenv("PK95_CORE_MODE", "1")
	t.Setenv("PK95TIME_DEFAULT_IP", " 192.0.2.123 ")
	t.Setenv("PK95TIME_DATA_DIR", "")
	e := FromEnv()
	if !e.CoreMode || e.DefaultIP != "192.0.2.123" || e.DataDir != "/var/lib/pk95time" || e.Listen != "0.0.0.0:8123" ||
		e.RunDir != "/run/pk95time" || e.Chronyd != "chronyd" {
		t.Fatalf("env = %+v", e)
	}
	t.Setenv("PK95_CORE_MODE", "true")
	if FromEnv().CoreMode {
		t.Fatal("only \"1\" enables Core mode")
	}
}

func TestFromEnvUI(t *testing.T) {
	t.Setenv("PK95_UI_USER", "")
	t.Setenv("PK95_UI_PASSWORD", "")
	t.Setenv("PK95_UI_PASSWORD_HASH", "")
	if e := FromEnv(); e.UIEnabled() || e.UIUser != "admin" {
		t.Fatalf("without a password the interface is off and the user is admin: %+v", e)
	}
	t.Setenv("PK95_UI_PASSWORD", "beispiel")
	if !FromEnv().UIEnabled() {
		t.Fatal("PK95_UI_PASSWORD turns the interface on")
	}
	t.Setenv("PK95_UI_PASSWORD", "")
	t.Setenv("PK95_UI_PASSWORD_HASH", " $2a$10$abc ")
	t.Setenv("PK95_UI_USER", " zeit ")
	if e := FromEnv(); !e.UIEnabled() || e.UIPasswordHash != "$2a$10$abc" || e.UIUser != "zeit" {
		t.Fatalf("hash and user: %+v", e)
	}
}

func TestSettingsValidate(t *testing.T) {
	if errs := DefaultSettings().Validate(); len(errs) != 0 {
		t.Fatalf("defaults: %v", errs)
	}
	s := Settings{MinSources: 6, OffsetWarnMS: 0, UnsyncGraceMinutes: 1, SourceUnreachableMinutes: 4, StatsDays: 366}
	errs := s.Validate()
	for _, k := range []string{"min_sources", "offset_warn_ms", "source_unreachable_minutes", "stats_days"} {
		if errs[k] == "" {
			t.Errorf("%s not rejected", k)
		}
	}
	if errs["unsync_grace_minutes"] != "" || errs["min_sources"] != "Erlaubt: 1 bis 5." {
		t.Errorf("errs = %v", errs)
	}
}

func TestServer(t *testing.T) {
	d := DefaultServer()
	if errs := d.Validate(); len(errs) != 0 {
		t.Fatalf("defaults: %v", errs)
	}
	d.Allow[0] = "changed"
	if DefaultAllow[0] != "10.0.0.0/8" {
		t.Fatal("DefaultServer shares DefaultAllow")
	}

	s := Server{Enabled: true, Allow: []string{"192.0.2.0/24", "192.0.2.7/24", "bogus", "192.0.2.0/24"},
		Deny: []string{"::ffff:192.0.2.1"}, RateLimit: RateLimit{Interval: 13, Burst: 0, Leak: 5},
		Local: Local{Stratum: 0}, NTS: NTS{Enabled: true}}
	errs := s.Validate()
	for _, k := range []string{"allow.1", "allow.2", "allow.3", "deny.0", "ratelimit.interval", "ratelimit.burst",
		"ratelimit.leak", "local.stratum", "nts.enabled"} {
		if errs[k] == "" {
			t.Errorf("%s not rejected: %v", k, errs)
		}
	}
	if errs["allow.0"] != "" {
		t.Errorf("allow.0 rejected")
	}

	off := DefaultServer()
	off.Enabled, off.Allow = false, nil
	if errs := off.Validate(); len(errs) != 0 {
		t.Fatalf("disabled without allow: %v", errs)
	}
	off.Enabled = true
	if errs := off.Validate(); errs["allow"] == "" {
		t.Fatal("enabled without allow accepted")
	}

	many := DefaultServer()
	many.Deny = make([]string, 51)
	if errs := many.Validate(); errs["deny"] == "" {
		t.Fatal("51 entries accepted")
	}

	n := Server{Allow: []string{" 192.0.2.7/24", "2001:DB8::1"}}
	n.Normalize()
	if n.Allow[0] != "192.0.2.0/24" || n.Allow[1] != "2001:db8::1/128" || n.Deny == nil {
		t.Fatalf("normalize = %+v", n)
	}
}

func TestParsePrefix(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.7":        "192.0.2.7/32",
		"192.0.2.7/24":     "192.0.2.0/24",
		"2001:db8::1/48":   "2001:db8::/48",
		" 198.51.100.0/24": "198.51.100.0/24",
	} {
		p, err := ParsePrefix(in)
		if err != nil || p.String() != want {
			t.Errorf("%q = %v %v", in, p, err)
		}
	}
	for _, bad := range []string{"", "x", "192.0.2.0/33", "fe80::1%eth0", "::ffff:192.0.2.1", "::ffff:192.0.2.0/120"} {
		if _, err := ParsePrefix(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidHostname(t *testing.T) {
	for _, ok := range []string{"zeit.muster.internal", "ntp.example.com", "a-1.b2.example.com"} {
		if !ValidHostname(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "zeit", "Zeit.example.com", "-a.example.com", "a-.example.com", "a..example.com",
		"a_b.example.com", "zeit.example.com."} {
		if ValidHostname(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPresets(t *testing.T) {
	ptb, ok := PresetByID("ptb")
	if !ok || ptb.NTS || len(ptb.Servers) != 3 || ptb.Name != "PTB (amtliche Zeit Deutschlands)" {
		t.Fatalf("ptb = %+v", ptb)
	}
	if p, _ := PresetByID("cloudflare"); !p.NTS {
		t.Fatal("cloudflare without NTS")
	}
	if p, _ := PresetByID("google"); !p.Smear || p.NTS {
		t.Fatal("google flags")
	}
	if p, _ := PresetByID("pool-de"); !p.Pool {
		t.Fatal("pool-de not a pool")
	}
	if _, ok := PresetByID("nope"); ok {
		t.Fatal("unknown preset")
	}
	if !(Network{IPv4: "192.0.2.123"}).Configured() || DefaultNetwork().Configured() || DefaultNetwork().IPMode != "managed" {
		t.Fatal("network")
	}
}

func TestFromEnvDemo(t *testing.T) {
	t.Setenv("PK95_CORE_MODE", "")
	t.Setenv("PK95_UI_PASSWORD", "")
	t.Setenv("PK95_UI_PASSWORD_HASH", "")
	for v, want := range map[string]bool{"1": true, "true": true, " YES ": true, "on": true, "": false, "0": false, "nein": false} {
		t.Setenv("PK95_DEMO", v)
		if e := FromEnv(); e.Demo != want || e.UIEnabled() != want {
			t.Errorf("PK95_DEMO=%q: demo %v, interface %v", v, e.Demo, e.UIEnabled())
		}
	}
	t.Setenv("PK95_DEMO", "1")
	t.Setenv("PK95_CORE_MODE", "1")
	if FromEnv().Demo {
		t.Fatal("under Core PK95_DEMO has no effect")
	}
}

func TestFromEnvTrustedProxies(t *testing.T) {
	t.Setenv("PK95_CORE_MODE", "")
	t.Setenv("PK95_TRUSTED_PROXIES", "")
	if p := FromEnv().TrustedProxies; p != "" {
		t.Fatalf("default: %q", p)
	}
	t.Setenv("PK95_TRUSTED_PROXIES", "192.0.2.10")
	if p := FromEnv().TrustedProxies; p != "192.0.2.10" {
		t.Fatalf("set: %q", p)
	}
	t.Setenv("PK95_CORE_MODE", "1")
	if p := FromEnv().TrustedProxies; p != "" {
		t.Fatalf("under Core it has no effect: %q", p)
	}
}
