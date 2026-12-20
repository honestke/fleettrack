// Package api is FleetTrack's HTTP interface: the operator REST API, the
// signed device ingest endpoint, the live WebSocket feed and the dashboard.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/hub"
	"github.com/honestke/fleettrack/internal/secure"
)

type Deps struct {
	Store  fleet.Store
	Engine *engine.Engine
	Hub    *hub.Hub
	Sealer *secure.Sealer
	Log    *slog.Logger
	Now    func() time.Time
	// BootstrapToken lets the platform operator create organisations. Empty disables it.
	BootstrapToken string
	// Dashboard is served at /. Nil serves nothing.
	Dashboard fs.FS
	// Requests per second allowed per API token and per device.
	TokenRate  rate.Limit
	DeviceRate rate.Limit
}

type Server struct {
	Deps
	tokenLimits  *limiterSet
	deviceLimits *limiterSet
}

func New(d Deps) *Server {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.TokenRate == 0 {
		d.TokenRate = 20
	}
	if d.DeviceRate == 0 {
		d.DeviceRate = 5
	}
	return &Server{Deps: d, tokenLimits: newLimiterSet(d.TokenRate, 40), deviceLimits: newLimiterSet(d.DeviceRate, 10)}
}

// Handler returns the full HTTP handler with middleware applied.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /readyz", s.ready)

	mux.HandleFunc("POST /v1/orgs", s.createOrg)

	mux.Handle("GET /v1/tokens", s.auth(fleet.ScopeAdmin, s.listTokens))
	mux.Handle("POST /v1/tokens", s.auth(fleet.ScopeAdmin, s.createToken))
	mux.Handle("DELETE /v1/tokens/{id}", s.auth(fleet.ScopeAdmin, s.revokeToken))

	mux.Handle("GET /v1/vehicles", s.auth(fleet.ScopeRead, s.listVehicles))
	mux.Handle("POST /v1/vehicles", s.auth(fleet.ScopeWrite, s.createVehicle))
	mux.Handle("GET /v1/vehicles/near", s.auth(fleet.ScopeRead, s.near))
	mux.Handle("GET /v1/vehicles/{id}/track", s.auth(fleet.ScopeRead, s.track))
	mux.Handle("POST /v1/vehicles/{id}/devices", s.auth(fleet.ScopeAdmin, s.createDevice))
	mux.Handle("DELETE /v1/devices/{id}", s.auth(fleet.ScopeAdmin, s.revokeDevice))

	mux.Handle("GET /v1/live/state", s.auth(fleet.ScopeRead, s.liveState))
	mux.HandleFunc("GET /v1/live", s.live)

	mux.Handle("GET /v1/geofences", s.auth(fleet.ScopeRead, s.listGeofences))
	mux.Handle("POST /v1/geofences", s.auth(fleet.ScopeWrite, s.createGeofence))
	mux.Handle("DELETE /v1/geofences/{id}", s.auth(fleet.ScopeWrite, s.deleteGeofence))

	mux.Handle("GET /v1/alerts", s.auth(fleet.ScopeRead, s.listAlerts))
	mux.Handle("POST /v1/alerts/{id}/ack", s.auth(fleet.ScopeWrite, s.ackAlert))

	mux.Handle("GET /v1/reports/distance", s.auth(fleet.ScopeRead, s.distanceReport))

	mux.HandleFunc("POST /v1/ingest", s.ingest)

	if s.Dashboard != nil {
		mux.Handle("GET /", http.FileServerFS(s.Dashboard))
	}

	return s.recoverer(s.requestLog(securityHeaders(mux)))
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ready"})
}

// --- auth ---------------------------------------------------------------

type ctxKey struct{}

type caller struct {
	OrgID   string
	TokenID string
	Scope   fleet.Scope
}

func callerFrom(ctx context.Context) caller { return ctx.Value(ctxKey{}).(caller) }

// TokenPrefix marks FleetTrack API tokens so secret scanners can find leaked ones.
const TokenPrefix = "ftk_"

// auth requires a live API token with at least the given scope.
func (s *Server) auth(need fleet.Scope, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, err := s.authenticate(r.Context(), bearer(r))
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="fleettrack"`)
			writeError(w, http.StatusUnauthorized, "missing or invalid API token")
			return
		}
		if !s.tokenLimits.allow(tok.ID) {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "slow down")
			return
		}
		if !tok.Scope.Allows(need) {
			writeError(w, http.StatusForbidden, "this token's scope does not allow that")
			return
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, caller{OrgID: tok.OrgID, TokenID: tok.ID, Scope: tok.Scope})
		h(w, r.WithContext(ctx))
	})
}

func (s *Server) authenticate(ctx context.Context, raw string) (fleet.APIToken, error) {
	if !strings.HasPrefix(raw, TokenPrefix) || len(raw) > 200 {
		return fleet.APIToken{}, errUnauthorized
	}
	tok, err := s.Store.TokenByHash(ctx, secure.HashToken(raw))
	if err != nil || tok.RevokedAt != nil {
		return fleet.APIToken{}, errUnauthorized
	}
	return tok, nil
}

var errUnauthorized = errors.New("unauthorized")

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Server) bootstrapAllowed(r *http.Request) bool {
	if s.BootstrapToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.BootstrapToken)) == 1
}

// --- rate limiting --------------------------------------------------------

type limiterSet struct {
	mu    sync.Mutex
	r     rate.Limit
	burst int
	m     map[string]*limiterEntry
}

type limiterEntry struct {
	l    *rate.Limiter
	seen time.Time
}

func newLimiterSet(r rate.Limit, burst int) *limiterSet {
	return &limiterSet{r: r, burst: burst, m: map[string]*limiterEntry{}}
}

func (ls *limiterSet) allow(key string) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	now := time.Now()
	if len(ls.m) > 10_000 { // forget idle callers so memory stays bounded
		for k, e := range ls.m {
			if now.Sub(e.seen) > 10*time.Minute {
				delete(ls.m, k)
			}
		}
	}
	e, ok := ls.m[key]
	if !ok {
		e = &limiterEntry{l: rate.NewLimiter(ls.r, ls.burst)}
		ls.m[key] = e
	}
	e.seen = now
	return e.l.Allow()
}

// --- helpers --------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

const maxBody = 64 << 10

// readJSON decodes a size-limited body and refuses unknown fields.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "body too large")
		} else {
			writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		}
		return false
	}
	return true
}

func storeError(w http.ResponseWriter, log *slog.Logger, err error) {
	switch {
	case errors.Is(err, fleet.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, fleet.ErrConflict):
		writeError(w, http.StatusConflict, "already exists")
	default:
		log.Error("store error", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data: https://tile.openstreetmap.org; connect-src 'self'; "+
				"style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (sw *statusWriter) WriteHeader(code int) {
	sw.status = code
	sw.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer (WebSockets need it).
func (sw *statusWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

func (s *Server) requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/healthz" {
			return
		}
		s.Log.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"ms", time.Since(start).Milliseconds(), "remote", r.RemoteAddr)
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.Log.Error("panic", "value", v, "path", r.URL.Path)
				writeError(w, http.StatusInternalServerError, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
