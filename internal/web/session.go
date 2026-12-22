package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"golang.org/x/crypto/bcrypt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	sessionCookie = "pk95time_session"
	loginCookie   = "pk95time_login" // CSRF token of the login form (double submit)

	sessionIdle = 12 * time.Hour      // signed out after this long without a request
	sessionMax  = 7 * 24 * time.Hour  // signed out after this long in any case
	rememberFor = 30 * 24 * time.Hour // "Angemeldet bleiben": this long, also across restarts
	maxSessions = 200                 // the oldest goes first

	confirmFor   = 15 * time.Minute // adding or removing a passkey needs the password this recently
	challengeFor = 5 * time.Minute  // a passkey challenge is good for one try within this time
	maxPending   = 1000             // login challenges waiting for an answer, the oldest goes first

	loginWindow   = 15 * time.Minute // failed logins counted per address in this window
	loginFailures = 5                // then the address waits until the window has passed
)

type session struct {
	user      string
	csrf      string
	created   time.Time
	seen      time.Time
	remember  bool      // "Angemeldet bleiben": 30 days, saved in the data volume
	confirmed time.Time // last password entry (login or /account/confirm); a passkey login does not count

	register *challenge // passkey registration in progress
}

// challenge is a WebAuthn ceremony waiting for its answer; it is used at most once.
type challenge struct {
	data    webauthn.SessionData
	expires time.Time
}

// Sessions holds the signed-in sessions in memory, the failed logins per client address and the
// passkey login challenges. Sessions with "Angemeldet bleiben" are also saved to a file (Persist),
// all others end with a restart.
type Sessions struct {
	now func() time.Time

	mu       sync.Mutex
	sessions map[[32]byte]*session // by SHA-256 of the cookie value
	failures map[string][]time.Time
	pending  map[[32]byte]*challenge // passkey logins, by SHA-256 of their cookie value
	file     string                  // remembered sessions, "" = memory only
	// credential: bcrypt of the user and password the remembered sessions belong to
	credential string
	cost       int // bcrypt cost of credential; 0 = bcrypt.DefaultCost (tests set less)
}

// NewSessions returns an empty store; now defaults to time.Now.
func NewSessions(now func() time.Time) *Sessions {
	if now == nil {
		now = time.Now
	}
	return &Sessions{now: now, sessions: map[[32]byte]*session{}, failures: map[string][]time.Time{},
		pending: map[[32]byte]*challenge{}}
}

// savedSession is a remembered session on disk: the hash of the cookie, never the cookie itself.
type savedSession struct {
	Key     string    `json:"key"`
	User    string    `json:"user"`
	CSRF    string    `json:"csrf"`
	Created time.Time `json:"created"`
}

// sessionFile is ui-sessions.json. Credential is a bcrypt hash of the user and password the
// sessions were made with (see Credential): after a change of either they are not loaded.
type sessionFile struct {
	Credential string         `json:"credential"`
	Sessions   []savedSession `json:"sessions"`
}

// Credential is what remembered sessions are bound to: the user and the configured password
// (its bcrypt hash if PK95_UI_PASSWORD_HASH is set, as that one wins).
func Credential(user, password, passwordHash string) string {
	secret := "password:" + password
	if passwordHash != "" {
		secret = "hash:" + passwordHash
	}
	return user + "\x00" + secret
}

// credentialKey shortens the credential for bcrypt, which reads at most 72 bytes.
func credentialKey(credential string) []byte {
	sum := sha256.Sum256([]byte("pk95time-sessions\x00" + credential))
	return []byte(hex.EncodeToString(sum[:]))
}

// Persist loads the remembered sessions from path (a missing file is no error) and keeps the
// file current from now on. Sessions made with another credential are dropped, so a new password
// ends them; so are those of a file without one (before 1.7.0).
func (s *Sessions) Persist(path, credential string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.file = path
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var file sessionFile
	if err == nil && json.Unmarshal(b, &file) != nil {
		file = sessionFile{} // the old format, a plain list: no credential, dropped
	}
	key := credentialKey(credential)
	same := file.Credential != "" && bcrypt.CompareHashAndPassword([]byte(file.Credential), key) == nil
	if same {
		s.credential = file.Credential
	} else {
		cost := s.cost
		if cost == 0 {
			cost = bcrypt.DefaultCost
		}
		h, err := bcrypt.GenerateFromPassword(key, cost)
		if err != nil {
			return err
		}
		s.credential = string(h)
	}
	if !same {
		if len(file.Sessions) > 0 || err == nil {
			s.saveLocked() // the dropped sessions leave the file, with the new credential
		}
		return nil
	}
	now := s.now()
	for _, v := range file.Sessions {
		raw, err := hex.DecodeString(v.Key)
		if err != nil || len(raw) != 32 || v.CSRF == "" {
			continue
		}
		ss := &session{user: v.User, csrf: v.CSRF, created: v.Created, seen: now, remember: true}
		if !expired(ss, now) {
			s.sessions[[32]byte(raw)] = ss
		}
	}
	return nil
}

// saveLocked writes the remembered sessions (0600, replaced atomically).
func (s *Sessions) saveLocked() {
	if s.file == "" {
		return
	}
	saved := []savedSession{}
	for k, v := range s.sessions {
		if v.remember {
			saved = append(saved, savedSession{Key: hex.EncodeToString(k[:]), User: v.user, CSRF: v.csrf, Created: v.created})
		}
	}
	b, _ := json.Marshal(sessionFile{Credential: s.credential, Sessions: saved})
	if err := writeFile(s.file, b); err != nil {
		slog.Error("web: saving the sessions", "error", err)
	}
}

// writeFile replaces path with data, readable only by this process's user.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand panics instead)
	return base64.RawURLEncoding.EncodeToString(b)
}

// equal compares in constant time (over SHA-256, so the length does not leak); "" never matches.
func equal(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1 && a != ""
}

// create starts a session and returns the cookie value. confirmed: signed in with the password.
func (s *Sessions) create(user string, remember, confirmed bool) (string, *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	if len(s.sessions) >= maxSessions {
		var oldest [32]byte
		var first time.Time
		for k, v := range s.sessions {
			if first.IsZero() || v.created.Before(first) {
				oldest, first = k, v.created
			}
		}
		delete(s.sessions, oldest)
	}
	token := randomToken()
	ss := &session{user: user, csrf: randomToken(), created: now, seen: now, remember: remember}
	if confirmed {
		ss.confirmed = now
	}
	s.sessions[sha256.Sum256([]byte(token))] = ss
	s.saveLocked()
	return token, ss
}

// cookieAge is the session cookie's Max-Age: 30 days with "Angemeldet bleiben", otherwise none
// (the cookie ends with the browser).
func (ss *session) cookieAge() int {
	if ss.remember {
		return int(rememberFor / time.Second)
	}
	return 0
}

func (s *Sessions) pruneLocked(now time.Time) {
	removed := false
	for k, v := range s.sessions {
		if expired(v, now) {
			delete(s.sessions, k)
			removed = removed || v.remember
		}
	}
	if removed {
		s.saveLocked()
	}
}

func expired(ss *session, now time.Time) bool {
	if ss.remember {
		return now.Sub(ss.created) > rememberFor
	}
	return now.Sub(ss.seen) > sessionIdle || now.Sub(ss.created) > sessionMax
}

// lookup returns the session of the request's cookie (and marks it as used), nil without one.
func (s *Sessions) lookup(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	key := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[key]
	if ss == nil {
		return nil
	}
	now := s.now()
	if expired(ss, now) {
		delete(s.sessions, key)
		return nil
	}
	ss.seen = now
	cp := *ss
	cp.register = nil
	return &cp
}

// update changes the request's session in place; false without a valid session.
func (s *Sessions) update(r *http.Request, f func(ss *session, now time.Time)) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[sha256.Sum256([]byte(c.Value))]
	now := s.now()
	if ss == nil || expired(ss, now) {
		return false
	}
	f(ss, now)
	return true
}

// confirm notes that the session's user just entered the password.
func (s *Sessions) confirm(r *http.Request) {
	s.update(r, func(ss *session, now time.Time) { ss.confirmed = now })
}

// setRegistration keeps the challenge of a passkey registration in the session.
func (s *Sessions) setRegistration(r *http.Request, data webauthn.SessionData) {
	s.update(r, func(ss *session, now time.Time) { ss.register = &challenge{data: data, expires: now.Add(challengeFor)} })
}

// takeRegistration returns the session's registration challenge once; nil if none or expired.
func (s *Sessions) takeRegistration(r *http.Request) *webauthn.SessionData {
	var data *webauthn.SessionData
	s.update(r, func(ss *session, now time.Time) {
		if ss.register != nil && now.Before(ss.register.expires) {
			data = &ss.register.data
		}
		ss.register = nil
	})
	return data
}

// putLogin keeps a passkey login challenge and returns the value of its cookie.
func (s *Sessions) putLogin(data webauthn.SessionData) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, v := range s.pending {
		if !now.Before(v.expires) {
			delete(s.pending, k)
		}
	}
	for len(s.pending) >= maxPending {
		var oldest [32]byte
		var first time.Time
		for k, v := range s.pending {
			if first.IsZero() || v.expires.Before(first) {
				oldest, first = k, v.expires
			}
		}
		delete(s.pending, oldest)
	}
	token := randomToken()
	s.pending[sha256.Sum256([]byte(token))] = &challenge{data: data, expires: now.Add(challengeFor)}
	return token
}

// takeLogin returns the request's passkey login challenge once; nil if none or expired.
func (s *Sessions) takeLogin(r *http.Request) *webauthn.SessionData {
	c, err := r.Cookie(passkeyCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	key := sha256.Sum256([]byte(c.Value))
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := s.pending[key]
	delete(s.pending, key)
	if ch == nil || !s.now().Before(ch.expires) {
		return nil
	}
	return &ch.data
}

// end removes the request's session.
func (s *Sessions) end(r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		key := sha256.Sum256([]byte(c.Value))
		if ss := s.sessions[key]; ss != nil {
			delete(s.sessions, key)
			if ss.remember {
				s.saveLocked()
			}
		}
		s.mu.Unlock()
	}
}

// Authorize implements api.SessionAuth: a valid session, and for a state-changing request
// the session's CSRF token in X-CSRF-Token.
func (s *Sessions) Authorize(r *http.Request) (signedIn, csrfOK bool) {
	ss := s.lookup(r)
	if ss == nil {
		return false, false
	}
	return true, equal(r.Header.Get("X-CSRF-Token"), ss.csrf)
}

// parseProxies reads PK95_TRUSTED_PROXIES: IP addresses or CIDRs, separated by commas.
// Invalid entries are logged and ignored.
func parseProxies(raw string) []netip.Prefix {
	var out []netip.Prefix
	for _, f := range strings.Split(raw, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			a, aerr := netip.ParseAddr(f)
			if aerr != nil || a.Zone() != "" {
				slog.Warn("PK95_TRUSTED_PROXIES: neither an IP address nor a CIDR, ignored", "entry", f)
				continue
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		out = append(out, p.Masked())
	}
	return out
}

func (h *Handler) trustedProxy(a netip.Addr) bool {
	for _, p := range h.proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// clientAddr is the visitor's address for the login limit: the peer address without port.
// X-Forwarded-For can be forged, so it counts only when the peer is one of the proxies in
// PK95_TRUSTED_PROXIES: then the rightmost entry that is not such a proxy itself is the visitor
// (what stands further left came from the visitor). A missing or invalid header leaves the peer.
func (h *Handler) clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	if !h.trustedProxy(peer.WithZone("")) {
		return peer.String()
	}
	visitor := peer
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return peer.String()
		}
		visitor = hop.Unmap().WithZone("")
		if !h.trustedProxy(visitor) {
			break
		}
	}
	return visitor.String()
}

// attempt counts a login attempt of the address before the credentials are checked, so attempts
// sent at the same time cannot all pass. It returns how long the address still has to wait
// (0: the attempt is counted) and, for a correct password or passkey, the function that takes
// the attempt back.
func (s *Sessions) attempt(addr string) (time.Duration, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	recent := s.recentLocked(addr, now)
	if len(recent) >= loginFailures {
		return recent[len(recent)-loginFailures].Add(loginWindow).Sub(now), nil
	}
	s.failures[addr] = append(recent, now)
	s.trimLocked(now)
	return 0, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		list := s.failures[addr]
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Equal(now) {
				s.failures[addr] = append(list[:i:i], list[i+1:]...)
				break
			}
		}
		if len(s.failures[addr]) == 0 {
			delete(s.failures, addr)
		}
	}
}

// trimLocked forgets addresses whose window has passed once there are many.
func (s *Sessions) trimLocked(now time.Time) {
	if len(s.failures) > 10000 {
		for a := range s.failures {
			s.recentLocked(a, now)
		}
	}
}

// succeeded forgets the address's failed logins.
func (s *Sessions) succeeded(addr string) {
	s.mu.Lock()
	delete(s.failures, addr)
	s.mu.Unlock()
}

// recentLocked returns the failures of the address inside the window and drops older ones.
func (s *Sessions) recentLocked(addr string, now time.Time) []time.Time {
	var recent []time.Time
	for _, t := range s.failures[addr] {
		if now.Sub(t) < loginWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(s.failures, addr)
	} else {
		s.failures[addr] = recent
	}
	return recent
}

// secure: the browser reached us over HTTPS (directly or through a proxy that says so).
func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secure(r)})
}
