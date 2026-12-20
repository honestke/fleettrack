package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/geo"
	"github.com/honestke/fleettrack/internal/secure"
)

func newID() string { return uuid.Must(uuid.NewV7()).String() }

func validName(s string, max int) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 2 && len(s) <= max
}

// --- organisations and tokens ----------------------------------------------

// createOrg is for the platform operator only (bootstrap token). It returns the
// new organisation's first admin token, which is shown once.
func (s *Server) createOrg(w http.ResponseWriter, r *http.Request) {
	if !s.bootstrapAllowed(r) {
		writeError(w, http.StatusUnauthorized, "bootstrap token required")
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !validName(in.Name, 120) {
		writeError(w, http.StatusBadRequest, "name must be 2-120 characters")
		return
	}
	org := fleet.Org{ID: newID(), Name: strings.TrimSpace(in.Name), CreatedAt: s.Now()}
	if err := s.Store.CreateOrg(r.Context(), org); err != nil {
		storeError(w, s.Log, err)
		return
	}
	raw, tok, err := s.issueToken(r.Context(), org.ID, "first admin token", fleet.ScopeAdmin)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	s.Log.Info("organisation created", "org", org.ID)
	writeJSON(w, http.StatusCreated, map[string]any{"org": org, "token": raw, "tokenId": tok.ID})
}

func (s *Server) issueToken(ctx context.Context, orgID, name string, scope fleet.Scope) (string, fleet.APIToken, error) {
	raw := TokenPrefix + secure.RandomToken(32)
	tok := fleet.APIToken{ID: newID(), OrgID: orgID, Name: name, Scope: scope, Hash: secure.HashToken(raw), CreatedAt: s.Now()}
	return raw, tok, s.Store.CreateToken(ctx, tok)
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.Store.ListTokens(r.Context(), callerFrom(r.Context()).OrgID)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, nonNil(toks))
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string      `json:"name"`
		Scope fleet.Scope `json:"scope"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !validName(in.Name, 80) || !in.Scope.Valid() {
		writeError(w, http.StatusBadRequest, "name (2-80 characters) and scope (read, write or admin) are required")
		return
	}
	raw, tok, err := s.issueToken(r.Context(), callerFrom(r.Context()).OrgID, strings.TrimSpace(in.Name), in.Scope)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": raw, "info": tok})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	c := callerFrom(r.Context())
	if r.PathValue("id") == c.TokenID {
		writeError(w, http.StatusConflict, "a token cannot revoke itself")
		return
	}
	if err := s.Store.RevokeToken(r.Context(), c.OrgID, r.PathValue("id"), s.Now()); err != nil {
		storeError(w, s.Log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- vehicles and devices ---------------------------------------------------

var plateRe = regexp.MustCompile(`^[A-Z0-9 -]{3,12}$`)

func (s *Server) createVehicle(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Plate         string `json:"plate"`
		Kind          string `json:"kind"`
		SpeedLimitKmh int    `json:"speedLimitKmh"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	plate := strings.ToUpper(strings.TrimSpace(in.Plate))
	kinds := map[string]bool{"boda": true, "car": true, "van": true, "matatu": true, "bus": true, "truck": true}
	switch {
	case !plateRe.MatchString(plate):
		writeError(w, http.StatusBadRequest, "plate must be 3-12 letters, numbers, spaces or dashes")
		return
	case !kinds[in.Kind]:
		writeError(w, http.StatusBadRequest, "kind must be boda, car, van, matatu, bus or truck")
		return
	case in.SpeedLimitKmh < 0 || in.SpeedLimitKmh > 200:
		writeError(w, http.StatusBadRequest, "speedLimitKmh must be 0-200 (0 = no limit)")
		return
	}
	v := fleet.Vehicle{ID: newID(), OrgID: callerFrom(r.Context()).OrgID, Plate: plate, Kind: in.Kind,
		SpeedLimitKmh: in.SpeedLimitKmh, CreatedAt: s.Now()}
	if err := s.Store.CreateVehicle(r.Context(), v); err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) listVehicles(w http.ResponseWriter, r *http.Request) {
	vs, err := s.Store.ListVehicles(r.Context(), callerFrom(r.Context()).OrgID)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, nonNil(vs))
}

// createDevice registers a tracker and returns its secret exactly once.
func (s *Server) createDevice(w http.ResponseWriter, r *http.Request) {
	c := callerFrom(r.Context())
	v, err := s.Store.GetVehicle(r.Context(), c.OrgID, r.PathValue("id"))
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	id := "dev_" + strings.ReplaceAll(newID(), "-", "")
	secret := secure.RandomToken(32)
	sealed, err := s.Sealer.Seal([]byte(secret), []byte(id))
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	d := fleet.Device{ID: id, OrgID: c.OrgID, VehicleID: v.ID, SealedSecret: sealed, CreatedAt: s.Now()}
	if err := s.Store.CreateDevice(r.Context(), d); err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"device": d,
		"secret": secret,
		"note":   "Store this secret on the tracker now. It cannot be shown again.",
	})
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.RevokeDevice(r.Context(), callerFrom(r.Context()).OrgID, r.PathValue("id"), s.Now()); err != nil {
		storeError(w, s.Log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) track(w http.ResponseWriter, r *http.Request) {
	c := callerFrom(r.Context())
	if _, err := s.Store.GetVehicle(r.Context(), c.OrgID, r.PathValue("id")); err != nil {
		storeError(w, s.Log, err)
		return
	}
	now := s.Now()
	from, to := now.Add(-24*time.Hour), now
	if v := r.URL.Query().Get("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from must be RFC 3339")
			return
		}
		from = t
	}
	if v := r.URL.Query().Get("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "to must be RFC 3339")
			return
		}
		to = t
	}
	if !to.After(from) || to.Sub(from) > 31*24*time.Hour {
		writeError(w, http.StatusBadRequest, "the range must be positive and at most 31 days")
		return
	}
	ps, err := s.Store.Track(r.Context(), c.OrgID, r.PathValue("id"), from, to, 10_000)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, map[string]any{"from": from, "to": to, "points": nonNil(ps), "distanceKm": round1(pathKm(ps))})
}

func (s *Server) near(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	lat, err1 := strconv.ParseFloat(q.Get("lat"), 64)
	lon, err2 := strconv.ParseFloat(q.Get("lon"), 64)
	radius, err3 := strconv.ParseFloat(q.Get("radiusM"), 64)
	p := geo.Point{Lat: lat, Lon: lon}
	if err1 != nil || err2 != nil || err3 != nil || !p.Valid() || radius <= 0 || radius > 50_000 {
		writeError(w, http.StatusBadRequest, "lat, lon and radiusM (1-50000) are required")
		return
	}
	sts, err := s.Store.Near(r.Context(), callerFrom(r.Context()).OrgID, p, radius)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, nonNil(sts))
}

// --- geofences and alerts ---------------------------------------------------

func (s *Server) createGeofence(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name         string      `json:"name"`
		Polygon      geo.Polygon `json:"polygon"`
		AlertOnEnter bool        `json:"alertOnEnter"`
		AlertOnExit  bool        `json:"alertOnExit"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !validName(in.Name, 80) {
		writeError(w, http.StatusBadRequest, "name must be 2-80 characters")
		return
	}
	if err := in.Polygon.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	g := fleet.Geofence{ID: newID(), OrgID: callerFrom(r.Context()).OrgID, Name: strings.TrimSpace(in.Name),
		Polygon: in.Polygon, AlertOnEnter: in.AlertOnEnter, AlertOnExit: in.AlertOnExit, CreatedAt: s.Now()}
	if err := s.Store.CreateGeofence(r.Context(), g); err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, http.StatusCreated, g)
}

func (s *Server) listGeofences(w http.ResponseWriter, r *http.Request) {
	gs, err := s.Store.ListGeofences(r.Context(), callerFrom(r.Context()).OrgID)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, nonNil(gs))
}

func (s *Server) deleteGeofence(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteGeofence(r.Context(), callerFrom(r.Context()).OrgID, r.PathValue("id")); err != nil {
		storeError(w, s.Log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listAlerts(w http.ResponseWriter, r *http.Request) {
	open := r.URL.Query().Get("open") == "true"
	as, err := s.Store.ListAlerts(r.Context(), callerFrom(r.Context()).OrgID, open, 200)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, nonNil(as))
}

func (s *Server) ackAlert(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.AckAlert(r.Context(), callerFrom(r.Context()).OrgID, r.PathValue("id"), s.Now()); err != nil {
		storeError(w, s.Log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// distanceReport gives each vehicle's distance for one day in Nairobi time.
func (s *Server) distanceReport(w http.ResponseWriter, r *http.Request) {
	nairobi := time.FixedZone("EAT", 3*3600)
	day := s.Now().In(nairobi).Format(time.DateOnly)
	if v := r.URL.Query().Get("date"); v != "" {
		day = v
	}
	start, err := time.ParseInLocation(time.DateOnly, day, nairobi)
	if err != nil {
		writeError(w, http.StatusBadRequest, "date must be YYYY-MM-DD")
		return
	}
	c := callerFrom(r.Context())
	vs, err := s.Store.ListVehicles(r.Context(), c.OrgID)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	type row struct {
		VehicleID  string  `json:"vehicleId"`
		Plate      string  `json:"plate"`
		DistanceKm float64 `json:"distanceKm"`
		Fixes      int     `json:"fixes"`
	}
	rows := []row{}
	for _, v := range vs {
		ps, err := s.Store.Track(r.Context(), c.OrgID, v.ID, start, start.Add(24*time.Hour), 100_000)
		if err != nil {
			storeError(w, s.Log, err)
			return
		}
		rows = append(rows, row{VehicleID: v.ID, Plate: v.Plate, DistanceKm: round1(pathKm(ps)), Fixes: len(ps)})
	}
	writeJSON(w, 200, map[string]any{"date": day, "vehicles": rows})
}

// --- device ingest ------------------------------------------------------------

// ingest accepts a signed batch of GPS fixes from a tracker. Headers:
//
//	X-Device-Id, X-Timestamp (unix seconds), X-Nonce (16-64 chars),
//	X-Signature = hex HMAC-SHA256(secret, secure.SigningString(...))
func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	deviceID := r.Header.Get("X-Device-Id")
	nonce := r.Header.Get("X-Nonce")
	ts, tsErr := strconv.ParseInt(r.Header.Get("X-Timestamp"), 10, 64)
	sig := r.Header.Get("X-Signature")
	if deviceID == "" || len(deviceID) > 64 || len(nonce) < 16 || len(nonce) > 64 || tsErr != nil || sig == "" {
		writeError(w, http.StatusUnauthorized, "missing or malformed signature headers")
		return
	}
	if !s.deviceLimits.allow(deviceID) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "slow down")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "body too large")
		return
	}

	// Every failure below gets the same answer, so a caller cannot tell an
	// unknown device from a bad signature.
	deny := func(reason string) {
		s.Log.Warn("device rejected", "device", deviceID, "reason", reason, "remote", r.RemoteAddr)
		writeError(w, http.StatusUnauthorized, "signature rejected")
	}
	if !secure.FreshTimestamp(ts, s.Now()) {
		deny("stale timestamp")
		return
	}
	dev, secret, err := s.deviceSecret(r.Context(), deviceID)
	if err != nil {
		deny(err.Error())
		return
	}
	if !secure.VerifySignature(secret, secure.SigningString(deviceID, ts, nonce, body), sig) {
		deny("bad signature")
		return
	}
	fresh, err := s.Store.RememberNonce(r.Context(), deviceID, nonce, s.Now().Add(2*secure.MaxClockSkew))
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	if !fresh {
		deny("replayed nonce")
		return
	}

	var batch engine.Batch
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&batch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	res, err := s.Engine.Ingest(r.Context(), dev, batch)
	if errors.Is(err, engine.ErrBatch) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

// DeviceSecret returns an active device and its decrypted secret. The MQTT
// listener uses it too.
func (s *Server) deviceSecret(ctx context.Context, id string) (fleet.Device, []byte, error) {
	dev, err := s.Store.GetDevice(ctx, id)
	if err != nil {
		return fleet.Device{}, nil, errors.New("unknown device")
	}
	if dev.RevokedAt != nil {
		return fleet.Device{}, nil, errors.New("revoked device")
	}
	secret, err := s.Sealer.Open(dev.SealedSecret, []byte(dev.ID))
	if err != nil {
		return fleet.Device{}, nil, errors.New("cannot open device secret")
	}
	return dev, secret, nil
}

// DeviceSecret is the exported form for other listeners.
func (s *Server) DeviceSecret(ctx context.Context, id string) (fleet.Device, []byte, error) {
	return s.deviceSecret(ctx, id)
}

// --- live feed --------------------------------------------------------------

func (s *Server) liveState(w http.ResponseWriter, r *http.Request) {
	sts, err := s.Store.ListStates(r.Context(), callerFrom(r.Context()).OrgID)
	if err != nil {
		storeError(w, s.Log, err)
		return
	}
	writeJSON(w, 200, nonNil(sts))
}

// live streams an organisation's positions and alerts over a WebSocket. The
// token is sent as the first message, not in the URL, so it never ends up in
// proxy or server logs.
func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil) // same-origin only
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4096)

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	_, msg, err := conn.Read(ctx)
	cancel()
	if err != nil {
		conn.Close(websocket.StatusPolicyViolation, "send your token first")
		return
	}
	var hello struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(msg, &hello)
	tok, err := s.authenticate(r.Context(), hello.Token)
	if err != nil || !tok.Scope.Allows(fleet.ScopeRead) {
		conn.Close(websocket.StatusPolicyViolation, "invalid token")
		return
	}

	events, stop := s.Hub.Subscribe(tok.OrgID)
	defer stop()
	ctx = conn.CloseRead(r.Context())
	_ = writeWS(ctx, conn, map[string]string{"type": "ready"})
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-events:
			if !ok || writeWS(ctx, conn, e) != nil {
				return
			}
		case <-ping.C:
			if conn.Ping(ctx) != nil {
				return
			}
		}
	}
}

func writeWS(ctx context.Context, c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

// --- small helpers ------------------------------------------------------------

func pathKm(ps []fleet.Position) float64 {
	total := 0.0
	for i := 1; i < len(ps); i++ {
		total += geo.DistanceM(ps[i-1].Point, ps[i].Point)
	}
	return total / 1000
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
