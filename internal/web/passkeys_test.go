package web

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"golang.org/x/crypto/bcrypt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
)

const (
	testUIURL  = "https://time.example.com"
	testOrigin = "https://time.example.com"
	testRPID   = "time.example.com"
)

var b64 = base64.RawURLEncoding

// clock is a settable time for sessions, challenges and the 15-minute rule.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// authenticator is a virtual passkey (ES256, "none" attestation), as a browser would hand it over.
type authenticator struct {
	key    *ecdsa.PrivateKey
	id     []byte
	handle []byte // learnt at registration
	count  uint32
	origin string
	aaguid []byte
}

func newAuthenticator(t *testing.T) *authenticator {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	icloud := []byte{0xfb, 0xfc, 0x30, 0x07, 0x15, 0x4e, 0x4e, 0xcc, 0x8c, 0x0b, 0x6e, 0x02, 0x05, 0x57, 0xd7, 0xbd}
	return &authenticator{key: key, id: id, origin: testOrigin, aaguid: icloud}
}

type optionsJSON struct {
	Options struct {
		Challenge string `json:"challenge"`
		RPID      string `json:"rpId"`
		RP        struct {
			ID string `json:"id"`
		} `json:"rp"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		ExcludeCredentials []struct {
			ID string `json:"id"`
		} `json:"excludeCredentials"`
	} `json:"options"`
}

func parseOptions(t *testing.T, body string) optionsJSON {
	t.Helper()
	var o optionsJSON
	if err := json.Unmarshal([]byte(body), &o); err != nil || o.Options.Challenge == "" {
		t.Fatalf("no options: %v %s", err, body)
	}
	return o
}

func (a *authenticator) clientData(typ, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": a.origin, "crossOrigin": false})
	return b
}

// create answers registration options: the credential the browser would POST.
func (a *authenticator) create(t *testing.T, body string) json.RawMessage {
	t.Helper()
	o := parseOptions(t, body)
	if o.Options.RP.ID != testRPID {
		t.Fatalf("rp id %q", o.Options.RP.ID)
	}
	handle, err := b64.DecodeString(o.Options.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.handle = handle
	x, y := a.key.PublicKey.X.FillBytes(make([]byte, 32)), a.key.PublicKey.Y.FillBytes(make([]byte, 32))
	cose, _ := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	rp := sha256.Sum256([]byte(testRPID))
	auth := append(rp[:], 0x45) // UP, UV, AT
	auth = binary.BigEndian.AppendUint32(auth, a.count)
	auth = append(auth, a.aaguid...)
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(a.id)))
	auth = append(append(auth, a.id...), cose...)
	att, _ := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth})
	cred, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(a.id), "rawId": b64.EncodeToString(a.id), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(a.clientData("webauthn.create", o.Options.Challenge)),
			"attestationObject": b64.EncodeToString(att),
			"transports":        []string{"internal", "hybrid"},
		},
	})
	return cred
}

// get answers login options: the signed assertion the browser would POST.
func (a *authenticator) get(t *testing.T, body string) json.RawMessage {
	t.Helper()
	o := parseOptions(t, body)
	if o.Options.RPID != testRPID {
		t.Fatalf("rp id %q", o.Options.RPID)
	}
	a.count++
	rp := sha256.Sum256([]byte(testRPID))
	auth := append(rp[:], 0x05) // UP, UV
	auth = binary.BigEndian.AppendUint32(auth, a.count)
	cd := a.clientData("webauthn.get", o.Options.Challenge)
	cdHash := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, auth...), cdHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	cred, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(a.id), "rawId": b64.EncodeToString(a.id), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cd),
			"authenticatorData": b64.EncodeToString(auth),
			"signature":         b64.EncodeToString(sig),
			"userHandle":        b64.EncodeToString(a.handle),
		},
	})
	return cred
}

// passkeyServer: the interface with PK95_UI_URL, a data directory and a settable clock.
func passkeyServer(t *testing.T, uiURL string) (base, dir string, clk *clock) {
	t.Helper()
	dir = t.TempDir()
	clk = &clock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	srv := newServer(t, Config{User: "admin", Password: "geheim", URL: uiURL, DataDir: dir, Now: clk.Now,
		Sessions: NewSessions(clk.Now)})
	return srv.URL, dir, clk
}

func jsonBody(v any) *bytes.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

// signedIn: a browser after the password login, with the page's CSRF token.
func signedIn(t *testing.T, base string, remember bool) (*http.Client, string) {
	t.Helper()
	c := browser(t)
	_, page, _ := fetch(t, c, "GET", base+"/login", nil, nil)
	form := url.Values{"csrf_token": {match(t, csrfField, page)}, "username": {"admin"}, "password": {"geheim"}}
	if remember {
		form.Set("remember", "1")
	}
	code, _, _ := fetch(t, c, "POST", base+"/login", strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if code != http.StatusSeeOther {
		t.Fatalf("login: %d", code)
	}
	_, page, _ = fetch(t, c, "GET", base+"/account", nil, nil)
	return c, match(t, csrfMeta, page)
}

func call(t *testing.T, c *http.Client, method, u, csrf string, body any) (int, string) {
	t.Helper()
	h := map[string]string{"Accept": "application/json", "X-CSRF-Token": csrf}
	r := bytes.NewReader(nil)
	if body != nil {
		r = jsonBody(body)
		h["Content-Type"] = "application/json"
	}
	code, out, _ := fetch(t, c, method, u, r, h)
	return code, out
}

func errorOf(body string) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Error
}

// register adds the authenticator's passkey with a session whose password is confirmed.
func register(t *testing.T, c *http.Client, base, csrf string, a *authenticator, name string) passkeyEntry {
	t.Helper()
	code, opts := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil)
	if code != http.StatusOK {
		t.Fatalf("options: %d %s", code, opts)
	}
	code, out := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": name, "credential": a.create(t, opts)})
	if code != http.StatusCreated {
		t.Fatalf("register: %d %s", code, out)
	}
	var e passkeyEntry
	_ = json.Unmarshal([]byte(out), &e)
	return e
}

// passkeyLogin: the login page, options, the authenticator's answer; returns status, body, headers.
func passkeyLogin(t *testing.T, c *http.Client, base string, a *authenticator, remember bool) (int, string, http.Header) {
	t.Helper()
	_, page, _ := fetch(t, c, "GET", base+"/login", nil, nil)
	csrf := match(t, csrfField, page)
	code, opts, _ := fetch(t, c, "GET", base+"/login/passkey/options", nil, map[string]string{"Accept": "application/json"})
	if code != http.StatusOK {
		t.Fatalf("login options: %d %s", code, opts)
	}
	return fetch(t, c, "POST", base+"/login/passkey", jsonBody(map[string]any{"credential": a.get(t, opts), "remember": remember}),
		map[string]string{"Content-Type": "application/json", "X-CSRF-Token": csrf})
}

func TestRelyingParty(t *testing.T) {
	for raw, want := range map[string][2]string{
		"https://time.example.com":       {"time.example.com", "https://time.example.com"},
		"https://Time.Example.com/":      {"time.example.com", "https://time.example.com"},
		"https://time.example.com:443":   {"time.example.com", "https://time.example.com"},
		"https://time.example.com:8443":  {"time.example.com", "https://time.example.com:8443"},
		"http://localhost:8123":          {"localhost", "http://localhost:8123"},
		"http://time.example.com":        {},
		"https://192.0.2.10":             {},
		"https://[2001:db8::1]":          {},
		"https://time.example.com/time":  {},
		"time.example.com":               {},
		"ftp://time.example.com":         {},
		"https://user@time.example.com/": {},
	} {
		id, origin, err := relyingParty(raw)
		if want[0] == "" {
			if err == nil {
				t.Errorf("%s: accepted as %s %s", raw, id, origin)
			}
			continue
		}
		if err != nil || id != want[0] || origin != want[1] {
			t.Errorf("%s: %q %q %v, want %v", raw, id, origin, err, want)
		}
	}
}

// Without PK95_UI_URL (or with an unusable one) every passkey path answers 404 with a reason;
// the login page and /account still render, the password login works.
func TestPasskeysOffWithoutURL(t *testing.T) {
	for _, u := range []string{"", "http://time.example.com", "https://192.0.2.10"} {
		base, dir, _ := passkeyServer(t, u)
		c := browser(t)
		_, page, _ := fetch(t, c, "GET", base+"/login", nil, nil)
		for _, want := range []string{`autocomplete="username"`, `name="remember" value="1"`, "Angemeldet bleiben",
			`x-data="pk95PasskeyLogin"`, "Mit Passkey anmelden", ">oder<"} {
			if !strings.Contains(page, want) {
				t.Errorf("%q: login page without %s", u, want)
			}
		}
		code, body, _ := fetch(t, c, "GET", base+"/login/passkey/options", nil, nil)
		if code != http.StatusNotFound || errorOf(body) != msgNoPasskeys {
			t.Errorf("%q: options %d %s", u, code, body)
		}
		code, body, _ = fetch(t, c, "POST", base+"/login/passkey", jsonBody(map[string]any{}),
			map[string]string{"Content-Type": "application/json", "X-CSRF-Token": match(t, csrfField, page)})
		if code != http.StatusNotFound || errorOf(body) != msgNoPasskeys {
			t.Errorf("%q: login %d %s", u, code, body)
		}
		c, csrf := signedIn(t, base, false)
		_, page, _ = fetch(t, c, "GET", base+"/account", nil, nil)
		for _, want := range []string{"<title>Passkeys", `x-data="pk95Passkeys"`, "Passkey hinzufügen",
			"Zur Sicherheit: aktuelles Passwort", `href="/account"`} {
			if !strings.Contains(page, want) {
				t.Errorf("%q: /account without %s", u, want)
			}
		}
		for _, r := range [][2]string{{"GET", "/account/passkeys"}, {"GET", "/account/passkeys/options"},
			{"POST", "/account/passkeys"}, {"DELETE", "/account/passkeys/abc"}} {
			code, body := call(t, c, r[0], base+r[1], csrf, map[string]any{})
			if code != http.StatusNotFound || errorOf(body) != msgNoPasskeys {
				t.Errorf("%q: %s %s → %d %s", u, r[0], r[1], code, body)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, passkeyFile)); err == nil {
			t.Errorf("%q: passkey file written although passkeys are off", u)
		}
	}
}

// The passkey is offered only below the form (Core 1.38.3), never as a suggestion in the user
// name field: no "webauthn" in its autocomplete, with or without PK95_UI_URL.
func TestNoPasskeySuggestionInUsername(t *testing.T) {
	field := regexp.MustCompile(`<input[^>]*id="username"[^>]*>`)
	for _, u := range []string{"", testUIURL} {
		base, _, _ := passkeyServer(t, u)
		_, page, _ := fetch(t, browser(t), "GET", base+"/login", nil, nil)
		input := field.FindString(page)
		if input == "" || strings.Contains(input, "webauthn") || !strings.Contains(input, `autocomplete="username"`) {
			t.Errorf("%q: user name field %q", u, input)
		}
		if strings.Contains(page, "webauthn") {
			t.Errorf("%q: login page still mentions webauthn", u)
		}
	}
}

// The whole round: add with a confirmed password, sign in with the passkey, the counter,
// single use of the challenge, the 423 rule after a passkey login, removing.
func TestPasskeyRoundTrip(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	base, dir, _ := passkeyServer(t, testUIURL)
	c, csrf := signedIn(t, base, false)
	code, body := call(t, c, "GET", base+"/account/passkeys", csrf, nil)
	if code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("empty list: %d %s", code, body)
	}
	a := newAuthenticator(t)
	e := register(t, c, base, csrf, a, "  MacBook  ")
	if e.Name != "MacBook" || e.ID != b64.EncodeToString(a.id) || e.Authenticator != "iCloud-Schlüsselbund" ||
		e.CreatedAt == 0 || e.LastUsedAt != 0 {
		t.Fatalf("entry %+v", e)
	}
	// the existing passkey is excluded from the next registration
	_, opts := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil)
	if o := parseOptions(t, opts); len(o.Options.ExcludeCredentials) != 1 || o.Options.ExcludeCredentials[0].ID != e.ID {
		t.Errorf("excludeCredentials: %s", opts)
	}
	fi, err := os.Stat(filepath.Join(dir, passkeyFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("passkey file: %v %v", err, fi)
	}

	// sign in with the passkey, "Angemeldet bleiben"
	b := browser(t)
	code, body, hdr := passkeyLogin(t, b, base, a, true)
	if code != http.StatusOK || strings.TrimSpace(body) != `{"redirect":"/"}` {
		t.Fatalf("passkey login: %d %s", code, body)
	}
	if sc := strings.Join(hdr.Values("Set-Cookie"), "\n"); !regexp.MustCompile(sessionCookie + `=[^;]+;.*Max-Age=2592000`).MatchString(sc) {
		t.Errorf("remembered session cookie: %s", sc)
	}
	if code, _, _ := fetch(t, b, "GET", base+"/", nil, nil); code != http.StatusOK {
		t.Errorf("overview after passkey login: %d", code)
	}
	_, list := call(t, c, "GET", base+"/account/passkeys", csrf, nil)
	var entries []passkeyEntry
	_ = json.Unmarshal([]byte(list), &entries)
	if len(entries) != 1 || entries[0].LastUsedAt == 0 {
		t.Errorf("after login: %s", list)
	}

	// the challenge counts once: the same answer with the same cookies again → 422
	x := browser(t)
	_, page, _ := fetch(t, x, "GET", base+"/login", nil, nil)
	loginCSRF := match(t, csrfField, page)
	_, opts, _ = fetch(t, x, "GET", base+"/login/passkey/options", nil, nil)
	u, _ := url.Parse(base + "/login")
	var cookies []string
	for _, ck := range x.Jar.Cookies(u) {
		cookies = append(cookies, ck.Name+"="+ck.Value)
	}
	answer := a.get(t, opts)
	send := func() (int, string) {
		code, body, _ := fetch(t, &http.Client{}, "POST", base+"/login/passkey", jsonBody(map[string]any{"credential": answer}),
			map[string]string{"Content-Type": "application/json", "X-CSRF-Token": loginCSRF, "Cookie": strings.Join(cookies, "; ")})
		return code, body
	}
	if code, body := send(); code != http.StatusOK {
		t.Fatalf("first use: %d %s", code, body)
	}
	if code, body := send(); code != http.StatusUnprocessableEntity || errorOf(body) != msgLoginExpired {
		t.Errorf("second use: %d %s", code, body)
	}

	// a counter going backwards (a cloned key) is refused
	a.count = 0
	if code, body, _ := passkeyLogin(t, browser(t), base, a, false); code != http.StatusUnprocessableEntity {
		t.Errorf("counter backwards: %d %s", code, body)
	}
	a.count = 100

	// a passkey session has no confirmed password: removing needs it first (423)
	_, page, _ = fetch(t, b, "GET", base+"/account", nil, nil)
	bcsrf := match(t, csrfMeta, page)
	if code, body := call(t, b, "DELETE", base+"/account/passkeys/"+e.ID, bcsrf, nil); code != http.StatusLocked || errorOf(body) != msgConfirm {
		t.Fatalf("delete unconfirmed: %d %s", code, body)
	}
	if code, _ := call(t, b, "GET", base+"/account/passkeys/options", bcsrf, nil); code != http.StatusLocked {
		t.Errorf("options unconfirmed: %d", code)
	}
	if code, body := call(t, b, "POST", base+"/account/confirm", bcsrf, map[string]string{"password": "falsch"}); code != http.StatusUnprocessableEntity || errorOf(body) != msgWrongPassword {
		t.Errorf("wrong password: %d %s", code, body)
	}
	if code, body := call(t, b, "POST", base+"/account/confirm", bcsrf, map[string]string{"password": "geheim"}); code != http.StatusNoContent {
		t.Fatalf("confirm: %d %s", code, body)
	}
	if code, body := call(t, b, "DELETE", base+"/account/passkeys/"+e.ID, bcsrf, nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", code, body)
	}
	if code, _ := call(t, b, "DELETE", base+"/account/passkeys/"+e.ID, bcsrf, nil); code != http.StatusNotFound {
		t.Errorf("delete twice: %d", code)
	}
	// gone: the passkey no longer signs in
	if code, _, _ := passkeyLogin(t, browser(t), base, a, false); code != http.StatusUnprocessableEntity {
		t.Errorf("login with removed passkey: %d", code)
	}

	// nothing secret in the log (challenges, credential ids, the user handle), no attestation on disk
	challenge := parseOptions(t, opts).Options.Challenge
	for _, secret := range []string{challenge, e.ID, b64.EncodeToString(a.handle), base64.StdEncoding.EncodeToString(a.handle)} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("log contains %q:\n%s", secret, logs.String())
		}
	}
	raw, _ := os.ReadFile(filepath.Join(dir, passkeyFile))
	if strings.Contains(string(raw), "clientDataJSON") || strings.Contains(string(raw), challenge) {
		t.Errorf("passkey file keeps attestation data: %s", raw)
	}
}

// 422: bad names, broken or foreign credentials, expired challenges; unknown passkeys count
// against the login limit.
func TestPasskeyRejects(t *testing.T) {
	base, _, clk := passkeyServer(t, testUIURL)
	c, csrf := signedIn(t, base, false)
	a := newAuthenticator(t)
	for _, name := range []string{"", "   ", strings.Repeat("ä", 61)} {
		_, opts := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil)
		code, body := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": name, "credential": a.create(t, opts)})
		if code != http.StatusUnprocessableEntity || errorOf(body) != msgName {
			t.Errorf("name %q: %d %s", name, code, body)
		}
	}
	_, opts := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil)
	if code, body := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": "x", "credential": map[string]string{"id": "kaputt"}}); code != http.StatusUnprocessableEntity || errorOf(body) != msgRegInvalid {
		t.Errorf("broken credential: %d %s", code, body)
	}
	// the broken try used up the challenge
	if code, body := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": "x", "credential": a.create(t, opts)}); code != http.StatusUnprocessableEntity || errorOf(body) != msgRegExpired {
		t.Errorf("reused registration challenge: %d %s", code, body)
	}
	// another origin
	evil := newAuthenticator(t)
	evil.origin = "https://evil.example.com"
	_, opts = call(t, c, "GET", base+"/account/passkeys/options", csrf, nil)
	if code, _ := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": "x", "credential": evil.create(t, opts)}); code != http.StatusUnprocessableEntity {
		t.Errorf("foreign origin: %d", code)
	}
	// a registration challenge expires after five minutes
	_, opts = call(t, c, "GET", base+"/account/passkeys/options", csrf, nil)
	clk.add(6 * time.Minute)
	if code, body := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": "x", "credential": a.create(t, opts)}); code != http.StatusUnprocessableEntity || errorOf(body) != msgRegExpired {
		t.Errorf("expired registration: %d %s", code, body)
	}
	_, list := call(t, c, "GET", base+"/account/passkeys", csrf, nil)
	if strings.TrimSpace(list) != "[]" {
		t.Errorf("something was stored: %s", list)
	}

	// a login challenge expires after five minutes too
	register(t, c, base, csrf, a, "MacBook")
	b := browser(t)
	_, page, _ := fetch(t, b, "GET", base+"/login", nil, nil)
	_, opts, _ = fetch(t, b, "GET", base+"/login/passkey/options", nil, nil)
	clk.add(6 * time.Minute)
	code, body, _ := fetch(t, b, "POST", base+"/login/passkey", jsonBody(map[string]any{"credential": a.get(t, opts)}),
		map[string]string{"Content-Type": "application/json", "X-CSRF-Token": match(t, csrfField, page)})
	if code != http.StatusUnprocessableEntity || errorOf(body) != msgLoginExpired {
		t.Errorf("expired login challenge: %d %s", code, body)
	}

	// unknown passkeys: 422, and with the expired try above the fifth failure locks (429)
	stranger := newAuthenticator(t)
	stranger.handle = []byte("someone-else")
	for i := 0; i < 4; i++ {
		if code, body, _ := passkeyLogin(t, browser(t), base, stranger, false); code != http.StatusUnprocessableEntity || errorOf(body) != msgPasskeyLogin {
			t.Fatalf("unknown passkey %d: %d %s", i, code, body)
		}
	}
	if code, body, _ := passkeyLogin(t, browser(t), base, a, false); code != http.StatusTooManyRequests {
		t.Errorf("after five failures: %d %s", code, body)
	}
}

// The 423 rule: the password counts for 15 minutes; CSRF and the session guard every path.
func TestPasskeyConfirmAndCSRF(t *testing.T) {
	base, _, clk := passkeyServer(t, testUIURL)
	c, csrf := signedIn(t, base, false)
	if code, _ := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil); code != http.StatusOK {
		t.Fatalf("fresh password login: %d", code)
	}
	clk.add(16 * time.Minute)
	if code, body := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil); code != http.StatusLocked || errorOf(body) != msgConfirm {
		t.Errorf("after 16 minutes: %d %s", code, body)
	}
	if code, _ := call(t, c, "POST", base+"/account/passkeys", csrf, map[string]any{"name": "x"}); code != http.StatusLocked {
		t.Errorf("POST after 16 minutes: %d", code)
	}
	if code, _ := call(t, c, "POST", base+"/account/confirm", csrf, map[string]string{"password": "geheim"}); code != http.StatusNoContent {
		t.Fatalf("confirm: %d", code)
	}
	if code, _ := call(t, c, "GET", base+"/account/passkeys/options", csrf, nil); code != http.StatusOK {
		t.Errorf("after confirm: %d", code)
	}

	// CSRF
	for _, bad := range []string{"", "falsch"} {
		if code, body := call(t, c, "POST", base+"/account/confirm", bad, map[string]string{"password": "geheim"}); code != http.StatusForbidden || errorOf(body) == "" {
			t.Errorf("confirm with token %q: %d %s", bad, code, body)
		}
		if code, _ := call(t, c, "DELETE", base+"/account/passkeys/abc", bad, nil); code != http.StatusForbidden {
			t.Errorf("delete with token %q: %d", bad, code)
		}
	}
	b := browser(t)
	fetch(t, b, "GET", base+"/login", nil, nil)
	fetch(t, b, "GET", base+"/login/passkey/options", nil, nil)
	if code, _, _ := fetch(t, b, "POST", base+"/login/passkey", jsonBody(map[string]any{}), map[string]string{"Content-Type": "application/json"}); code != http.StatusForbidden {
		t.Errorf("passkey login without CSRF: %d", code)
	}
	// without a session: 401 on every /account path, the page goes to the login
	anon := browser(t)
	for _, p := range []string{"/account/passkeys", "/account/passkeys/options", "/account/confirm"} {
		if code, body := call(t, anon, "GET", base+p, "", nil); code != http.StatusUnauthorized || errorOf(body) == "" {
			t.Errorf("%s without session: %d %s", p, code, body)
		}
	}
	if code, _, hdr := fetch(t, anon, "GET", base+"/account", nil, nil); code != http.StatusSeeOther || hdr.Get("Location") != "/login" {
		t.Errorf("/account without session: %d %s", code, hdr.Get("Location"))
	}
}

// "Angemeldet bleiben" with the password: a 30-day cookie, otherwise one that ends with the browser.
func TestRememberPasswordLogin(t *testing.T) {
	base, _, _ := passkeyServer(t, "")
	for _, remember := range []bool{true, false} {
		c := browser(t)
		_, page, _ := fetch(t, c, "GET", base+"/login", nil, nil)
		form := url.Values{"csrf_token": {match(t, csrfField, page)}, "username": {"admin"}, "password": {"geheim"}}
		if remember {
			form.Set("remember", "1")
		}
		_, _, hdr := fetch(t, c, "POST", base+"/login", strings.NewReader(form.Encode()),
			map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
		var cookie string
		for _, sc := range hdr.Values("Set-Cookie") {
			if strings.HasPrefix(sc, sessionCookie+"=") {
				cookie = sc
			}
		}
		if remember != strings.Contains(cookie, "Max-Age=2592000") || (!remember && strings.Contains(cookie, "Max-Age")) {
			t.Errorf("remember=%v: %s", remember, cookie)
		}
		if !strings.Contains(cookie, "HttpOnly") || !strings.Contains(cookie, "SameSite=Strict") {
			t.Errorf("cookie flags: %s", cookie)
		}
	}
	// a wrong password keeps the box ticked
	c := browser(t)
	_, page, _ := fetch(t, c, "GET", base+"/login", nil, nil)
	form := url.Values{"csrf_token": {match(t, csrfField, page)}, "username": {"admin"}, "password": {"x"}, "remember": {"1"}}
	_, page, _ = fetch(t, c, "POST", base+"/login", strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if !strings.Contains(page, `value="1" checked`) {
		t.Error("remember box not kept after a wrong password")
	}
}

// Remembered sessions outlast a restart for 30 days; others do not; the file has no cookie values.
func TestRememberedSessionsPersist(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ui-sessions.json")
	clk := &clock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	s1 := NewSessions(clk.Now)
	s1.cost = bcrypt.MinCost
	if err := s1.Persist(file, Credential("admin", "geheim", "")); err != nil {
		t.Fatal(err)
	}
	kept, _ := s1.create("admin", true, true)
	gone, _ := s1.create("admin", false, true)
	ended, _ := s1.create("admin", true, true)
	req := func(token string) *http.Request {
		r, _ := http.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		return r
	}
	s1.end(req(ended))
	raw, _ := os.ReadFile(file)
	fi, _ := os.Stat(file)
	if strings.Contains(string(raw), kept) || fi.Mode().Perm() != 0o600 {
		t.Errorf("session file: %o %s", fi.Mode().Perm(), raw)
	}

	clk.add(20 * 24 * time.Hour) // longer than idle and the 7 days of a normal session
	s2 := NewSessions(clk.Now)
	s2.cost = bcrypt.MinCost
	if err := s2.Persist(file, Credential("admin", "geheim", "")); err != nil {
		t.Fatal(err)
	}
	if ss := s2.lookup(req(kept)); ss == nil || ss.user != "admin" || !ss.confirmed.IsZero() {
		t.Errorf("remembered session after restart: %+v", ss)
	}
	if s2.lookup(req(gone)) != nil || s2.lookup(req(ended)) != nil {
		t.Error("a normal or ended session survived the restart")
	}
	clk.add(11 * 24 * time.Hour)
	if s2.lookup(req(kept)) != nil {
		t.Error("remembered session older than 30 days")
	}
}

// Remembered sessions end when the password or the user changes; the file holds neither.
func TestRememberedSessionsNewPassword(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ui-sessions.json")
	hash, _ := bcrypt.GenerateFromPassword([]byte("geheim"), bcrypt.MinCost)
	req := func(token string) *http.Request {
		r, _ := http.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		return r
	}
	start := func(cred string) *Sessions {
		s := NewSessions(nil)
		s.cost = bcrypt.MinCost
		if err := s.Persist(file, cred); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, c := range []struct {
		name, before, after string
		kept                bool
	}{
		{"same password", Credential("admin", "geheim", ""), Credential("admin", "geheim", ""), true},
		{"new password", Credential("admin", "geheim", ""), Credential("admin", "neu-geheim", ""), false},
		{"new user", Credential("admin", "geheim", ""), Credential("chef", "geheim", ""), false},
		{"same hash", Credential("admin", "", string(hash)), Credential("admin", "", string(hash)), true},
		{"hash instead of the password", Credential("admin", "geheim", ""), Credential("admin", "", string(hash)), false},
	} {
		os.Remove(file)
		token, _ := start(c.before).create("admin", true, true)
		raw, _ := os.ReadFile(file)
		if strings.Contains(string(raw), "geheim") || strings.Contains(string(raw), string(hash)) {
			t.Fatalf("%s: the file has the password: %s", c.name, raw)
		}
		s := start(c.after)
		if got := s.lookup(req(token)) != nil; got != c.kept {
			t.Errorf("%s: session kept %v", c.name, got)
		}
		if again := start(c.after); (again.lookup(req(token)) != nil) != c.kept {
			t.Errorf("%s: after the next restart", c.name)
		}
	}

	// a file from before 1.7.0 (a plain list, no credential) is not loaded
	old := `[{"key":"` + strings.Repeat("ab", 32) + `","user":"admin","csrf":"x","created":"` +
		time.Now().UTC().Format(time.RFC3339) + `"}]`
	if err := os.WriteFile(file, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := start(Credential("admin", "geheim", ""))
	if len(s.sessions) != 0 {
		t.Errorf("sessions of the old file loaded: %d", len(s.sessions))
	}
	if raw, _ := os.ReadFile(file); strings.Contains(string(raw), strings.Repeat("ab", 32)) {
		t.Errorf("the old sessions are still in the file: %s", raw)
	}
}
