package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/honestke/fleettrack/internal/api"
	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/hub"
	"github.com/honestke/fleettrack/internal/memstore"
	"github.com/honestke/fleettrack/internal/secure"
)

const bootstrap = "bootstrap-token-for-tests-0123456789abcdef"

type env struct {
	t   *testing.T
	srv *httptest.Server
	now time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store := memstore.New()
	h := hub.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sealer, err := secure.NewSealer(map[string][]byte{"k1": bytes.Repeat([]byte{7}, 32)}, "k1")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, now: time.Now()}
	eng := engine.New(store, h, engine.DefaultConfig(), nil, log)
	s := api.New(api.Deps{Store: store, Engine: eng, Hub: h, Sealer: sealer, Log: log, BootstrapToken: bootstrap,
		TokenRate: 1000, DeviceRate: 1000})
	e.srv = httptest.NewServer(s.Handler())
	t.Cleanup(e.srv.Close)
	return e
}

type resp struct {
	status int
	body   []byte
	header http.Header
}

func (r resp) decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
}

func (e *env) do(method, path, token string, body any, headers ...string) resp {
	e.t.Helper()
	var rdr io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rdr = bytes.NewReader(b)
	case string:
		rdr = strings.NewReader(b)
	default:
		buf, _ := json.Marshal(b)
		rdr = bytes.NewReader(buf)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, body: out, header: res.Header}
}

func (e *env) expect(r resp, status int) resp {
	e.t.Helper()
	if r.status != status {
		e.t.Fatalf("status %d, want %d: %s", r.status, status, r.body)
	}
	return r
}

// newOrg creates an organisation and returns its admin token.
func (e *env) newOrg(name string) string {
	e.t.Helper()
	var out struct{ Token string }
	e.expect(e.do("POST", "/v1/orgs", bootstrap, map[string]string{"name": name}), 201).decode(e.t, &out)
	return out.Token
}

type device struct {
	vehicleID, id string
	secret        []byte
}

func (e *env) newVehicle(token, plate string) device {
	e.t.Helper()
	var v struct{ ID string }
	e.expect(e.do("POST", "/v1/vehicles", token, map[string]any{"plate": plate, "kind": "matatu", "speedLimitKmh": 80}), 201).decode(e.t, &v)
	var d struct {
		Device struct{ ID string }
		Secret string
	}
	e.expect(e.do("POST", "/v1/vehicles/"+v.ID+"/devices", token, nil), 201).decode(e.t, &d)
	return device{vehicleID: v.ID, id: d.Device.ID, secret: []byte(d.Secret)}
}

func batch(lat, lon, speed float64) []byte {
	b, _ := json.Marshal(engine.Batch{Points: []engine.Report{{Lat: lat, Lon: lon, At: time.Now().UnixMilli(), SpeedKmh: speed, Ignition: true}}})
	return b
}

// signed returns the ingest headers for body, signed with secret.
func signed(d device, secret []byte, body []byte, ts int64, nonce string) []string {
	return []string{
		"X-Device-Id", d.id, "X-Timestamp", strconv.FormatInt(ts, 10), "X-Nonce", nonce,
		"X-Signature", secure.Sign(secret, secure.SigningString(d.id, ts, nonce, body)),
	}
}

var nonceN int

func nonce() string {
	nonceN++
	return fmt.Sprintf("nonce-%016d", nonceN)
}

// --- tests ------------------------------------------------------------------------

func TestHealthAndSecurityHeaders(t *testing.T) {
	e := newEnv(t)
	r := e.expect(e.do("GET", "/healthz", "", nil), 200)
	for _, h := range []string{"X-Content-Type-Options", "Content-Security-Policy", "Strict-Transport-Security", "X-Frame-Options"} {
		if r.header.Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
	e.expect(e.do("GET", "/readyz", "", nil), 200)
}

func TestOrgCreationNeedsTheBootstrapToken(t *testing.T) {
	e := newEnv(t)
	e.expect(e.do("POST", "/v1/orgs", "", map[string]string{"name": "Nope"}), 401)
	e.expect(e.do("POST", "/v1/orgs", "wrong-token-wrong-token-wrong-token", map[string]string{"name": "Nope"}), 401)
	token := e.newOrg("Kiambu Sacco")
	if !strings.HasPrefix(token, api.TokenPrefix) {
		t.Fatalf("token %q lacks prefix", token)
	}
	// An org's own admin token cannot create organisations.
	e.expect(e.do("POST", "/v1/orgs", token, map[string]string{"name": "Mine"}), 401)
}

func TestRequiresAValidToken(t *testing.T) {
	e := newEnv(t)
	e.expect(e.do("GET", "/v1/vehicles", "", nil), 401)
	e.expect(e.do("GET", "/v1/vehicles", "ftk_made-up", nil), 401)
	r := e.do("GET", "/v1/vehicles", "not-even-a-token", nil)
	e.expect(r, 401)
	if r.header.Get("WWW-Authenticate") == "" {
		t.Error("401 should carry WWW-Authenticate")
	}
}

func TestScopes(t *testing.T) {
	e := newEnv(t)
	admin := e.newOrg("Scoped Sacco")
	var rd, wr struct{ Token string }
	e.expect(e.do("POST", "/v1/tokens", admin, map[string]string{"name": "wallboard", "scope": "read"}), 201).decode(t, &rd)
	e.expect(e.do("POST", "/v1/tokens", admin, map[string]string{"name": "dispatcher", "scope": "write"}), 201).decode(t, &wr)

	e.expect(e.do("GET", "/v1/vehicles", rd.Token, nil), 200)
	e.expect(e.do("POST", "/v1/vehicles", rd.Token, map[string]any{"plate": "KDA 1A", "kind": "car"}), 403)
	e.expect(e.do("POST", "/v1/vehicles", wr.Token, map[string]any{"plate": "KDA 001A", "kind": "car"}), 201)
	e.expect(e.do("POST", "/v1/tokens", wr.Token, map[string]string{"name": "escalate", "scope": "admin"}), 403)
	e.expect(e.do("GET", "/v1/tokens", wr.Token, nil), 403)

	var list []struct {
		ID   string
		Name string
		Hash string
	}
	e.expect(e.do("GET", "/v1/tokens", admin, nil), 200).decode(t, &list)
	if len(list) != 3 {
		t.Fatalf("want 3 tokens, got %d", len(list))
	}
	for _, tk := range list {
		if tk.Hash != "" {
			t.Fatal("token hashes must never be returned")
		}
	}
}

func TestRevokedTokenStopsWorking(t *testing.T) {
	e := newEnv(t)
	admin := e.newOrg("Revoke Sacco")
	var rd struct {
		Token string
		Info  struct{ ID string }
	}
	e.expect(e.do("POST", "/v1/tokens", admin, map[string]string{"name": "temp", "scope": "read"}), 201).decode(t, &rd)
	e.expect(e.do("GET", "/v1/vehicles", rd.Token, nil), 200)
	e.expect(e.do("DELETE", "/v1/tokens/"+rd.Info.ID, admin, nil), 204)
	e.expect(e.do("GET", "/v1/vehicles", rd.Token, nil), 401)
}

func TestTenantIsolation(t *testing.T) {
	e := newEnv(t)
	a, b := e.newOrg("Org A"), e.newOrg("Org B")
	dev := e.newVehicle(a, "KCA 111A")
	body := batch(-1.2841, 36.8230, 30)
	e.expect(e.do("POST", "/v1/ingest", "", body, signed(dev, dev.secret, body, time.Now().Unix(), nonce())...), 202)

	var list []any
	e.expect(e.do("GET", "/v1/vehicles", b, nil), 200).decode(t, &list)
	if len(list) != 0 {
		t.Fatal("org B sees org A's vehicles")
	}
	e.expect(e.do("GET", "/v1/vehicles/"+dev.vehicleID+"/track", b, nil), 404)
	e.expect(e.do("POST", "/v1/vehicles/"+dev.vehicleID+"/devices", b, nil), 404)
	e.expect(e.do("DELETE", "/v1/devices/"+dev.id, b, nil), 404)
	e.expect(e.do("GET", "/v1/live/state", b, nil), 200).decode(t, &list)
	if len(list) != 0 {
		t.Fatal("org B sees org A's live state")
	}
	e.expect(e.do("GET", "/v1/vehicles/near?lat=-1.2841&lon=36.8230&radiusM=1000", b, nil), 200).decode(t, &list)
	if len(list) != 0 {
		t.Fatal("org B finds org A's vehicles nearby")
	}
	e.expect(e.do("GET", "/v1/vehicles/near?lat=-1.2841&lon=36.8230&radiusM=1000", a, nil), 200).decode(t, &list)
	if len(list) != 1 {
		t.Fatalf("org A should find its vehicle, got %d", len(list))
	}
}

func TestSignedIngest(t *testing.T) {
	e := newEnv(t)
	admin := e.newOrg("Ingest Sacco")
	dev := e.newVehicle(admin, "KCB 222B")
	body := batch(-1.2841, 36.8230, 42)
	now := time.Now().Unix()

	t.Run("valid", func(t *testing.T) {
		var res engine.Result
		e.expect(e.do("POST", "/v1/ingest", "", body, signed(dev, dev.secret, body, now, "fixed-nonce-0001")...), 202).decode(t, &res)
		if res.Accepted != 1 {
			t.Fatalf("result %+v", res)
		}
	})
	t.Run("replayed nonce", func(t *testing.T) {
		e.expect(e.do("POST", "/v1/ingest", "", body, signed(dev, dev.secret, body, now, "fixed-nonce-0001")...), 401)
	})
	t.Run("tampered body", func(t *testing.T) {
		h := signed(dev, dev.secret, body, now, nonce())
		e.expect(e.do("POST", "/v1/ingest", "", batch(-1.2841, 36.8230, 180), h...), 401)
	})
	t.Run("wrong secret", func(t *testing.T) {
		e.expect(e.do("POST", "/v1/ingest", "", body, signed(dev, []byte("guess"), body, now, nonce())...), 401)
	})
	t.Run("stale timestamp", func(t *testing.T) {
		old := time.Now().Add(-10 * time.Minute).Unix()
		e.expect(e.do("POST", "/v1/ingest", "", body, signed(dev, dev.secret, body, old, nonce())...), 401)
	})
	t.Run("unknown device answers like a bad signature", func(t *testing.T) {
		ghost := device{id: "dev_ghost"}
		r := e.do("POST", "/v1/ingest", "", body, signed(ghost, dev.secret, body, now, nonce())...)
		e.expect(r, 401)
		if !strings.Contains(string(r.body), "signature rejected") {
			t.Fatalf("body %s", r.body)
		}
	})
	t.Run("missing headers", func(t *testing.T) {
		e.expect(e.do("POST", "/v1/ingest", "", body), 401)
	})
	t.Run("oversized body", func(t *testing.T) {
		huge := bytes.Repeat([]byte("x"), 70<<10)
		e.expect(e.do("POST", "/v1/ingest", "", huge, signed(dev, dev.secret, huge, now, nonce())...), 413)
	})
	t.Run("unknown fields", func(t *testing.T) {
		odd := []byte(`{"points":[],"admin":true}`)
		e.expect(e.do("POST", "/v1/ingest", "", odd, signed(dev, dev.secret, odd, now, nonce())...), 400)
	})
	t.Run("revoked device", func(t *testing.T) {
		e.expect(e.do("DELETE", "/v1/devices/"+dev.id, admin, nil), 204)
		b2 := batch(-1.2842, 36.8231, 40)
		e.expect(e.do("POST", "/v1/ingest", "", b2, signed(dev, dev.secret, b2, time.Now().Unix(), nonce())...), 401)
	})
}

func TestDeviceSecretIsStoredSealed(t *testing.T) {
	// The secret returned at creation must not be recoverable from any later response.
	e := newEnv(t)
	admin := e.newOrg("Secret Sacco")
	dev := e.newVehicle(admin, "KCC 333C")
	for _, path := range []string{"/v1/vehicles", "/v1/live/state", "/v1/alerts"} {
		r := e.expect(e.do("GET", path, admin, nil), 200)
		if bytes.Contains(r.body, dev.secret) || bytes.Contains(r.body, []byte(base64.RawStdEncoding.EncodeToString(dev.secret))) {
			t.Fatalf("%s leaks the device secret", path)
		}
	}
}

func TestValidation(t *testing.T) {
	e := newEnv(t)
	admin := e.newOrg("Valid Sacco")
	e.expect(e.do("POST", "/v1/vehicles", admin, map[string]any{"plate": "<script>", "kind": "car"}), 400)
	e.expect(e.do("POST", "/v1/vehicles", admin, map[string]any{"plate": "KDD 444D", "kind": "rocket"}), 400)
	e.expect(e.do("POST", "/v1/vehicles", admin, map[string]any{"plate": "KDD 444D", "kind": "car", "speedLimitKmh": 900}), 400)
	e.expect(e.do("POST", "/v1/vehicles", admin, `{"plate":"KDD 444D","kind":"car","orgId":"someone-else"}`), 400)
	e.expect(e.do("POST", "/v1/vehicles", admin, map[string]any{"plate": "kdd 444d", "kind": "car"}), 201)
	e.expect(e.do("POST", "/v1/vehicles", admin, map[string]any{"plate": "KDD 444D", "kind": "van"}), 409)
	e.expect(e.do("POST", "/v1/geofences", admin, map[string]any{"name": "Line", "polygon": [][]float64{}}), 400)
	e.expect(e.do("GET", "/v1/vehicles/near?lat=91&lon=0&radiusM=10", admin, nil), 400)
	e.expect(e.do("GET", "/v1/vehicles/near?lat=-1.28&lon=36.8&radiusM=999999", admin, nil), 400)
}

func TestGeofenceAlertsAndAck(t *testing.T) {
	e := newEnv(t)
	admin := e.newOrg("Fence Sacco")
	dev := e.newVehicle(admin, "KDE 555E")
	e.expect(e.do("POST", "/v1/geofences", admin, map[string]any{
		"name": "Depot", "alertOnEnter": true, "alertOnExit": false,
		"polygon": []map[string]float64{{"lat": -1.270, "lon": 36.830}, {"lat": -1.270, "lon": 36.840}, {"lat": -1.260, "lon": 36.840}, {"lat": -1.260, "lon": 36.830}},
	}), 201)

	send := func(lat, lon float64, at time.Time) {
		b, _ := json.Marshal(engine.Batch{Points: []engine.Report{{Lat: lat, Lon: lon, At: at.UnixMilli(), SpeedKmh: 20}}})
		e.expect(e.do("POST", "/v1/ingest", "", b, signed(dev, dev.secret, b, time.Now().Unix(), nonce())...), 202)
	}
	send(-1.280, 36.835, time.Now().Add(-5*time.Minute))
	send(-1.265, 36.835, time.Now().Add(-1*time.Second))

	var alerts []struct {
		ID, Kind, Message string
	}
	e.expect(e.do("GET", "/v1/alerts?open=true", admin, nil), 200).decode(t, &alerts)
	if len(alerts) != 1 || alerts[0].Kind != "geofence_enter" || alerts[0].Message != "KDE 555E entered Depot" {
		t.Fatalf("alerts = %+v", alerts)
	}
	e.expect(e.do("POST", "/v1/alerts/"+alerts[0].ID+"/ack", admin, nil), 204)
	e.expect(e.do("GET", "/v1/alerts?open=true", admin, nil), 200).decode(t, &alerts)
	if len(alerts) != 0 {
		t.Fatal("acknowledged alert is still open")
	}

	var report struct {
		Vehicles []struct {
			Plate      string
			DistanceKm float64
			Fixes      int
		}
	}
	e.expect(e.do("GET", "/v1/reports/distance", admin, nil), 200).decode(t, &report)
	if len(report.Vehicles) != 1 || report.Vehicles[0].Fixes == 0 {
		t.Fatalf("report = %+v", report)
	}
}

func TestLiveFeed(t *testing.T) {
	e := newEnv(t)
	admin := e.newOrg("Live Sacco")
	other := e.newOrg("Other Sacco")
	dev := e.newVehicle(admin, "KDF 666F")
	wsURL := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/v1/live"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	dial := func(token string) *websocket.Conn {
		c, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		hello, _ := json.Marshal(map[string]string{"token": token})
		if err := c.Write(ctx, websocket.MessageText, hello); err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("bad token is refused", func(t *testing.T) {
		c := dial("ftk_nope")
		defer c.CloseNow()
		_, _, err := c.Read(ctx)
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("want policy violation, got %v", err)
		}
	})

	t.Run("receives only its own org's positions", func(t *testing.T) {
		mine, theirs := dial(admin), dial(other)
		defer mine.CloseNow()
		defer theirs.CloseNow()
		for _, c := range []*websocket.Conn{mine, theirs} {
			_, msg, err := c.Read(ctx)
			if err != nil || !strings.Contains(string(msg), "ready") {
				t.Fatalf("no ready message: %s %v", msg, err)
			}
		}
		body := batch(-1.2841, 36.8230, 25)
		e.expect(e.do("POST", "/v1/ingest", "", body, signed(dev, dev.secret, body, time.Now().Unix(), nonce())...), 202)

		_, msg, err := mine.Read(ctx)
		if err != nil || !strings.Contains(string(msg), `"type":"position"`) || !strings.Contains(string(msg), dev.vehicleID) {
			t.Fatalf("want a position event, got %s %v", msg, err)
		}
		short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		defer stop()
		if _, msg, err := theirs.Read(short); err == nil {
			t.Fatalf("another org received %s", msg)
		}
	})
}

func TestDashboardIsNotServedWithoutFiles(t *testing.T) {
	e := newEnv(t)
	e.expect(e.do("GET", "/", "", nil), 404)
}
