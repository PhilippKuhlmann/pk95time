package web

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// Passkeys as in PK95 Core 1.38.0 (ui-kit/README.md → "Passkeys"): the login page offers them
// below "Anmelden", /account lists them. Keys, challenges and credentials are never logged.

const (
	passkeyCookie = "pk95time_passkey" // the login challenge waiting for the browser's answer
	passkeyFile   = "ui-passkeys.json"
	maxPasskeys   = 20
	maxNameLen    = 60
)

const (
	msgNoPasskeys    = "Passkeys sind hier nicht eingerichtet: Die App braucht dafür ihre Adresse mit HTTPS (PK95_UI_URL)."
	msgPasskeyLogin  = "Dieser Passkey gilt hier nicht (mehr). Melde dich mit deinem Passwort an und lege ihn neu an."
	msgLoginExpired  = "Die Anmeldung mit Passkey ist abgelaufen. Bitte versuche es noch einmal."
	msgConfirm       = "Bitte bestätige zuerst dein Passwort."
	msgWrongPassword = "Das Passwort ist falsch."
	msgName          = "Bitte gib einen Namen mit 1 bis 60 Zeichen ein."
	msgTooMany       = "Es gibt schon 20 Passkeys. Entferne zuerst einen."
	msgRegExpired    = "Das Anlegen ist abgelaufen. Bitte versuche es noch einmal."
	msgRegInvalid    = "Der Passkey ließ sich nicht anlegen. Bitte versuche es noch einmal."
	msgDuplicate     = "Auf diesem Gerät gibt es schon einen Passkey für dein Konto."
	msgSession       = "Die Sitzung ist abgelaufen. Bitte lade die Seite neu."
	msgDemo          = "In der Demo nicht möglich."
)

// relyingParty derives the relying party from PK95_UI_URL: https with a host name, or http on
// localhost (what browsers allow). The address never comes from the request.
func relyingParty(raw string) (id, origin string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", err
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "":
		return "", "", errors.New("no host")
	case net.ParseIP(host) != nil:
		return "", "", errors.New("an IP address cannot have passkeys, use a host name")
	case u.Scheme == "https":
	case u.Scheme == "http" && (host == "localhost" || strings.HasSuffix(host, ".localhost")):
	default:
		return "", "", errors.New("needs https://")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", "", errors.New("only scheme, host and port, no path")
	}
	origin = u.Scheme + "://" + host
	if p := u.Port(); p != "" && !(u.Scheme == "https" && p == "443") && !(u.Scheme == "http" && p == "80") {
		origin += ":" + p
	}
	return host, origin, nil
}

// ---------------------------------------------------------------- storage

type passkey struct {
	ID         string              `json:"id"` // credential id, base64url
	Name       string              `json:"name"`
	Credential webauthn.Credential `json:"credential"` // public key, sign count, transports, AAGUID, flags
	CreatedAt  int64               `json:"created_at"`
	LastUsedAt int64               `json:"last_used_at"`
}

type passkeyData struct {
	UserHandle []byte    `json:"user_handle"` // stable and random, for the one interface user
	Passkeys   []passkey `json:"passkeys"`
}

// passkeyStore keeps the passkeys in the data volume (0600).
type passkeyStore struct {
	path string
	mu   sync.Mutex
	d    passkeyData
}

func openPasskeys(path string) (*passkeyStore, error) {
	st := &passkeyStore{path: path}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &st.d); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if len(st.d.UserHandle) == 0 {
		st.d.UserHandle = make([]byte, 32)
		_, _ = rand.Read(st.d.UserHandle)
		if err := st.saveLocked(); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (st *passkeyStore) saveLocked() error {
	if st.d.Passkeys == nil {
		st.d.Passkeys = []passkey{}
	}
	b, err := json.MarshalIndent(st.d, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(st.path, b)
}

func (st *passkeyStore) handle() []byte {
	st.mu.Lock()
	defer st.mu.Unlock()
	return bytes.Clone(st.d.UserHandle)
}

func (st *passkeyStore) all() []passkey {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]passkey(nil), st.d.Passkeys...)
}

func (st *passkeyStore) credentials() []webauthn.Credential {
	var creds []webauthn.Credential
	for _, p := range st.all() {
		creds = append(creds, p.Credential)
	}
	return creds
}

// add stores a new passkey; on failure it returns the message for the user.
func (st *passkeyStore) add(p passkey) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.d.Passkeys) >= maxPasskeys {
		return msgTooMany, false
	}
	for _, q := range st.d.Passkeys {
		if q.ID == p.ID {
			return msgDuplicate, false
		}
	}
	st.d.Passkeys = append(st.d.Passkeys, p)
	if err := st.saveLocked(); err != nil {
		st.d.Passkeys = st.d.Passkeys[:len(st.d.Passkeys)-1]
		slog.Error("web: saving the passkeys", "error", err)
		return "Der Passkey ließ sich nicht speichern.", false
	}
	return "", true
}

func (st *passkeyStore) remove(id string) (found bool, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i, p := range st.d.Passkeys {
		if p.ID == id {
			old := st.d.Passkeys
			st.d.Passkeys = append(append([]passkey{}, old[:i]...), old[i+1:]...)
			if err := st.saveLocked(); err != nil {
				st.d.Passkeys = old
				return true, err
			}
			return true, nil
		}
	}
	return false, nil
}

// used records a login: the new signature counter and the time.
func (st *passkeyStore) used(cred *webauthn.Credential, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	id := base64.RawURLEncoding.EncodeToString(cred.ID)
	for i := range st.d.Passkeys {
		if st.d.Passkeys[i].ID == id {
			st.d.Passkeys[i].Credential.Authenticator.SignCount = cred.Authenticator.SignCount
			st.d.Passkeys[i].LastUsedAt = now.Unix()
		}
	}
	if err := st.saveLocked(); err != nil {
		slog.Error("web: saving the passkeys", "error", err)
	}
}

// passkeyUser is the one interface user as go-webauthn sees it.
type passkeyUser struct {
	handle []byte
	name   string
	creds  []webauthn.Credential
}

func (u passkeyUser) WebAuthnID() []byte                         { return u.handle }
func (u passkeyUser) WebAuthnName() string                       { return u.name }
func (u passkeyUser) WebAuthnDisplayName() string                { return u.name }
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (h *Handler) passkeyUser() passkeyUser {
	return passkeyUser{handle: h.keys.handle(), name: h.c.User, creds: h.keys.credentials()}
}

// ---------------------------------------------------------------- setup

// setupPasskeys turns passkeys on when PK95_UI_URL is usable; otherwise every passkey path
// answers 404.
func (h *Handler) setupPasskeys() error {
	if h.c.Demo || strings.TrimSpace(h.c.URL) == "" {
		return nil
	}
	id, origin, err := relyingParty(h.c.URL)
	if err != nil {
		slog.Warn("web: PK95_UI_URL is not usable, passkeys are off", "url", h.c.URL, "reason", err.Error())
		return nil
	}
	if h.c.DataDir == "" {
		return errors.New("web: passkeys need the data directory")
	}
	if h.keys, err = openPasskeys(filepath.Join(h.c.DataDir, passkeyFile)); err != nil {
		return err
	}
	h.wa, err = webauthn.New(&webauthn.Config{
		RPID:                  id,
		RPDisplayName:         "PK95 Time",
		RPOrigins:             []string{origin},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: protocol.ResidentKeyRequired(),
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationPreferred,
		},
		// shown to the browser; signing in with a phone (QR code) takes a moment. The challenge
		// itself stays good for challengeFor.
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Timeout: 2 * time.Minute, TimeoutUVD: 2 * time.Minute},
			Registration: webauthn.TimeoutConfig{Timeout: 2 * time.Minute, TimeoutUVD: 2 * time.Minute},
		},
	})
	if err != nil {
		return err
	}
	slog.Info("web: passkeys on", "rp_id", id, "origin", origin)
	return nil
}

// ---------------------------------------------------------------- JSON helpers

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

type passkeyBody struct {
	Credential json.RawMessage `json:"credential"`
	Remember   bool            `json:"remember"`
	Name       string          `json:"name"`
	Password   string          `json:"password"`
}

func readBody(w http.ResponseWriter, r *http.Request) (passkeyBody, bool) {
	var b passkeyBody
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	data, err := io.ReadAll(r.Body)
	if err == nil {
		err = json.Unmarshal(data, &b)
	}
	if err != nil {
		jsonError(w, http.StatusBadRequest, "Die Anfrage kann nicht gelesen werden.")
		return b, false
	}
	return b, true
}

func lockedMessage(wait time.Duration) string {
	minutes := int(math.Ceil(wait.Minutes()))
	if minutes <= 1 {
		return "Zu viele Fehlversuche. Bitte in einer Minute erneut versuchen."
	}
	return fmt.Sprintf("Zu viele Fehlversuche. Bitte in %d Minuten erneut versuchen.", minutes)
}

// ---------------------------------------------------------------- login

// GET /login/passkey/options
func (h *Handler) passkeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	if h.wa == nil {
		jsonError(w, http.StatusNotFound, msgNoPasskeys)
		return
	}
	assertion, data, err := h.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationPreferred))
	if err != nil {
		slog.Error("web: passkey login options", "error", err)
		jsonError(w, http.StatusInternalServerError, "Interner Fehler.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: passkeyCookie, Value: h.c.Sessions.putLogin(*data), Path: "/login",
		MaxAge: int(challengeFor / time.Second), HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secure(r)})
	writeJSON(w, http.StatusOK, map[string]any{"options": assertion.Response})
}

// POST /login/passkey {credential, remember}
func (h *Handler) passkeyLogin(w http.ResponseWriter, r *http.Request) {
	if h.wa == nil {
		jsonError(w, http.StatusNotFound, msgNoPasskeys)
		return
	}
	if c, err := r.Cookie(loginCookie); err != nil || !equal(r.Header.Get("X-CSRF-Token"), c.Value) {
		jsonError(w, http.StatusForbidden, msgSession)
		return
	}
	data := h.c.Sessions.takeLogin(r) // single use, whatever happens next
	http.SetCookie(w, &http.Cookie{Name: passkeyCookie, Path: "/login", MaxAge: -1, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secure(r)})
	addr := h.clientAddr(r)
	wait, undo := h.c.Sessions.attempt(addr)
	if wait > 0 {
		jsonError(w, http.StatusTooManyRequests, lockedMessage(wait))
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		undo() // nothing was checked
		return
	}
	fail := func(msg string) {
		slog.Warn("web: failed passkey login", "addr", addr)
		jsonError(w, http.StatusUnprocessableEntity, msg)
	}
	if data == nil {
		fail(msgLoginExpired)
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(body.Credential)
	if err != nil {
		fail(msgPasskeyLogin)
		return
	}
	handle := h.keys.handle()
	_, cred, err := h.wa.ValidatePasskeyLogin(func(rawID, userHandle []byte) (webauthn.User, error) {
		if !bytes.Equal(userHandle, handle) {
			return nil, errors.New("unknown user")
		}
		return h.passkeyUser(), nil
	}, *data, parsed)
	if err != nil {
		fail(msgPasskeyLogin)
		return
	}
	if cred.Authenticator.CloneWarning {
		slog.Warn("web: passkey signature counter went backwards, login refused", "addr", addr)
		fail(msgPasskeyLogin)
		return
	}
	h.keys.used(cred, h.c.Now())
	h.c.Sessions.succeeded(addr)
	token, ss := h.c.Sessions.create(h.c.User, body.Remember, false)
	setCookie(w, r, sessionCookie, token, ss.cookieAge())
	setCookie(w, r, loginCookie, "", -1)
	writeJSON(w, http.StatusOK, map[string]string{"redirect": "/"})
}

// ---------------------------------------------------------------- /account

type passkeyEntry struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Authenticator string `json:"authenticator"`
	CreatedAt     int64  `json:"created_at"`
	LastUsedAt    int64  `json:"last_used_at"`
}

func entry(p passkey) passkeyEntry {
	return passkeyEntry{ID: p.ID, Name: p.Name, Authenticator: authenticatorName(p.Credential.Authenticator.AAGUID),
		CreatedAt: p.CreatedAt, LastUsedAt: p.LastUsedAt}
}

// account serves /account/*: JSON, with the session (401 without) and its CSRF token.
func (h *Handler) account(w http.ResponseWriter, r *http.Request) {
	ss := h.c.Sessions.lookup(r)
	if ss == nil {
		jsonError(w, http.StatusUnauthorized, "Bitte melde dich an.")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !equal(r.Header.Get("X-CSRF-Token"), ss.csrf) {
		jsonError(w, http.StatusForbidden, msgSession)
		return
	}
	p, m := r.URL.Path, r.Method
	if h.c.Demo {
		// no passkeys in the demo: the list is empty, everything else is refused
		if p == "/account/passkeys" && m == http.MethodGet {
			writeJSON(w, http.StatusOK, []passkeyEntry{})
			return
		}
		jsonError(w, http.StatusForbidden, msgDemo)
		return
	}
	if p == "/account/confirm" {
		if m != http.MethodPost {
			jsonError(w, http.StatusMethodNotAllowed, "Methode nicht erlaubt.")
			return
		}
		h.confirmPassword(w, r)
		return
	}
	if p != "/account/passkeys" && !strings.HasPrefix(p, "/account/passkeys/") {
		jsonError(w, http.StatusNotFound, "Nicht gefunden.")
		return
	}
	if h.wa == nil {
		jsonError(w, http.StatusNotFound, msgNoPasskeys)
		return
	}
	confirmed := !ss.confirmed.IsZero() && h.c.Now().Sub(ss.confirmed) < confirmFor
	switch {
	case p == "/account/passkeys" && m == http.MethodGet:
		list := []passkeyEntry{}
		for _, k := range h.keys.all() {
			list = append(list, entry(k))
		}
		writeJSON(w, http.StatusOK, list)
	case p == "/account/passkeys/options" && m == http.MethodGet:
		if !confirmed {
			jsonError(w, http.StatusLocked, msgConfirm)
			return
		}
		h.registerOptions(w, r)
	case p == "/account/passkeys" && m == http.MethodPost:
		if !confirmed {
			jsonError(w, http.StatusLocked, msgConfirm)
			return
		}
		h.registerPasskey(w, r)
	case strings.HasPrefix(p, "/account/passkeys/") && p != "/account/passkeys/options" && m == http.MethodDelete:
		if !confirmed {
			jsonError(w, http.StatusLocked, msgConfirm)
			return
		}
		found, err := h.keys.remove(strings.TrimPrefix(p, "/account/passkeys/"))
		switch {
		case err != nil:
			slog.Error("web: saving the passkeys", "error", err)
			jsonError(w, http.StatusInternalServerError, "Der Passkey ließ sich nicht entfernen.")
		case !found:
			jsonError(w, http.StatusNotFound, "Diesen Passkey gibt es nicht (mehr).")
		default:
			slog.Info("web: passkey removed")
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		jsonError(w, http.StatusMethodNotAllowed, "Methode nicht erlaubt.")
	}
}

// POST /account/confirm {password}
func (h *Handler) confirmPassword(w http.ResponseWriter, r *http.Request) {
	addr := h.clientAddr(r)
	wait, undo := h.c.Sessions.attempt(addr)
	if wait > 0 {
		jsonError(w, http.StatusTooManyRequests, lockedMessage(wait))
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		undo() // nothing was checked
		return
	}
	if !h.checkPassword(body.Password) {
		slog.Warn("web: wrong password on confirm", "addr", addr)
		jsonError(w, http.StatusUnprocessableEntity, msgWrongPassword)
		return
	}
	undo()
	h.c.Sessions.confirm(r)
	w.WriteHeader(http.StatusNoContent)
}

// GET /account/passkeys/options
func (h *Handler) registerOptions(w http.ResponseWriter, r *http.Request) {
	user := h.passkeyUser()
	creation, data, err := h.wa.BeginRegistration(user,
		webauthn.WithExclusions(webauthn.Credentials(user.creds).CredentialDescriptors()))
	if err != nil {
		slog.Error("web: passkey registration options", "error", err)
		jsonError(w, http.StatusInternalServerError, "Interner Fehler.")
		return
	}
	h.c.Sessions.setRegistration(r, *data)
	writeJSON(w, http.StatusOK, map[string]any{"options": creation.Response})
}

// POST /account/passkeys {name, credential}
func (h *Handler) registerPasskey(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(body.Name)
	if n := utf8.RuneCountInString(name); n < 1 || n > maxNameLen {
		jsonError(w, http.StatusUnprocessableEntity, msgName)
		return
	}
	data := h.c.Sessions.takeRegistration(r)
	if data == nil {
		jsonError(w, http.StatusUnprocessableEntity, msgRegExpired)
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(body.Credential)
	if err != nil {
		jsonError(w, http.StatusUnprocessableEntity, msgRegInvalid)
		return
	}
	cred, err := h.wa.CreateCredential(h.passkeyUser(), *data, parsed)
	if err != nil {
		jsonError(w, http.StatusUnprocessableEntity, msgRegInvalid)
		return
	}
	cred.Attestation = webauthn.CredentialAttestation{} // not needed later; holds the challenge
	p := passkey{ID: base64.RawURLEncoding.EncodeToString(cred.ID), Name: name, Credential: *cred,
		CreatedAt: h.c.Now().Unix()}
	if msg, ok := h.keys.add(p); !ok {
		jsonError(w, http.StatusUnprocessableEntity, msg)
		return
	}
	slog.Info("web: passkey added")
	writeJSON(w, http.StatusCreated, entry(p))
}

// authenticatorName names well-known passkey providers by their AAGUID; "" for the rest
// (security keys report none when no attestation is asked for).
func authenticatorName(aaguid []byte) string {
	if len(aaguid) != 16 {
		return ""
	}
	a := aaguid
	return knownAuthenticators[fmt.Sprintf("%x-%x-%x-%x-%x", a[0:4], a[4:6], a[6:8], a[8:10], a[10:16])]
}

var knownAuthenticators = map[string]string{
	"fbfc3007-154e-4ecc-8c0b-6e020557d7bd": "iCloud-Schlüsselbund",
	"dd4ec289-e01d-41c9-bb89-70fa845d4bf2": "iCloud-Schlüsselbund",
	"ea9b8d66-4d01-1d21-3ce4-b6b48cb575d4": "Google Passwortmanager",
	"adce0002-35bc-c60a-648b-0b25f1f05503": "Chrome auf dem Mac",
	"08987058-cadc-4b81-b6e1-30de50dcbe96": "Windows Hello",
	"9ddd1817-af5a-4672-a2b9-3e3dd95000a9": "Windows Hello",
	"6028b017-b1d4-4c02-b4b3-afcdafc96bb2": "Windows Hello",
	"bada5566-a7aa-401f-bd96-45619a55120d": "1Password",
	"d548826e-79b4-db40-a3d8-11116f7e8349": "Bitwarden",
	"531126d6-e717-415c-9320-3d9aa6981239": "Dashlane",
	"53414d53-554e-4700-0000-000000000000": "Samsung Pass",
	"cb69481e-8ff7-4039-93ec-0a2729a154a8": "YubiKey 5",
	"ee882879-721c-4913-9775-3dfcce97072a": "YubiKey 5",
	"fa2b99dc-9e39-4257-8f92-4a30d23c4118": "YubiKey 5",
}
