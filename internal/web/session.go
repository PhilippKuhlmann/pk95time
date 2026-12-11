package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "pk95time_session"
	loginCookie   = "pk95time_login" // CSRF token of the login form (double submit)

	sessionIdle = 12 * time.Hour     // signed out after this long without a request
	sessionMax  = 7 * 24 * time.Hour // signed out after this long in any case
	maxSessions = 200                // the oldest goes first

	loginWindow   = 15 * time.Minute // failed logins counted per address in this window
	loginFailures = 5                // then the address waits until the window has passed
)

type session struct {
	user    string
	csrf    string
	created time.Time
	seen    time.Time
}

// Sessions holds the signed-in sessions in memory (a restart signs everybody out) and the
// failed logins per client address.
type Sessions struct {
	now func() time.Time

	mu       sync.Mutex
	sessions map[[32]byte]*session // by SHA-256 of the cookie value
	failures map[string][]time.Time
}

// NewSessions returns an empty store; now defaults to time.Now.
func NewSessions(now func() time.Time) *Sessions {
	if now == nil {
		now = time.Now
	}
	return &Sessions{now: now, sessions: map[[32]byte]*session{}, failures: map[string][]time.Time{}}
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

// create starts a session and returns the cookie value.
func (s *Sessions) create(user string) (string, *session) {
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
	ss := &session{user: user, csrf: randomToken(), created: now, seen: now}
	s.sessions[sha256.Sum256([]byte(token))] = ss
	return token, ss
}

func (s *Sessions) pruneLocked(now time.Time) {
	for k, v := range s.sessions {
		if expired(v, now) {
			delete(s.sessions, k)
		}
	}
}

func expired(ss *session, now time.Time) bool {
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
	return &cp
}

// end removes the request's session.
func (s *Sessions) end(r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		delete(s.sessions, sha256.Sum256([]byte(c.Value)))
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

// clientAddr is the peer address without port; a proxy in front counts as one client
// (X-Forwarded-For can be forged and is not trusted).
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// locked reports how long the address still has to wait before the next login, 0 if it may try.
func (s *Sessions) locked(addr string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	recent := s.recentLocked(addr, now)
	if len(recent) < loginFailures {
		return 0
	}
	return recent[len(recent)-loginFailures].Add(loginWindow).Sub(now)
}

// failed counts a failed login of the address.
func (s *Sessions) failed(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.failures[addr] = append(s.recentLocked(addr, now), now)
	if len(s.failures) > 10000 { // forget addresses whose window has passed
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
