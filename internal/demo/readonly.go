package demo

import (
	"log/slog"
	"net/http"
)

// AllowedWrites are the only requests besides GET and HEAD that the demo answers, as
// "METHOD path" (exact match) with the reason why they are harmless. Everything else is
// refused, so a new route is locked until it is listed here. List a route only if it stores
// nothing another visitor could see.
var AllowedWrites = map[string]string{
	"POST /login":            "signs the visitor in: only their own session, no app data",
	"POST /logout":           "ends the visitor's own session, no app data",
	"POST /api/sources/test": "answers from demo.Prober: a simulated result, nothing is sent or stored",
}

// ReadOnly makes the demo read-only: it stands in front of the whole app (interface, API and
// Core protocol) and refuses every request that could change something, whoever sends it.
func ReadOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, allowed := AllowedWrites[r.Method+" "+r.URL.Path]
		if allowed || r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		slog.Debug("demo: refused", "method", r.Method, "path", r.URL.Path)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"` + Locked + `"}` + "\n"))
	})
}
