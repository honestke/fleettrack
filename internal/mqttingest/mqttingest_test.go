package mqttingest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/hub"
	"github.com/honestke/fleettrack/internal/memstore"
	"github.com/honestke/fleettrack/internal/secure"
)

var secret = []byte("device-secret-for-tests")

func newHook(t *testing.T) (*hook, *memstore.Store) {
	t.Helper()
	ctx := context.Background()
	store := memstore.New()
	must(t, store.CreateOrg(ctx, fleet.Org{ID: "org"}))
	must(t, store.CreateVehicle(ctx, fleet.Vehicle{ID: "veh", OrgID: "org", Plate: "KMA 001A", SpeedLimitKmh: 80}))
	must(t, store.CreateDevice(ctx, fleet.Device{ID: "dev_1", OrgID: "org", VehicleID: "veh"}))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	secrets := func(ctx context.Context, id string) (fleet.Device, []byte, error) {
		d, err := store.GetDevice(ctx, id)
		if err != nil || d.RevokedAt != nil {
			return fleet.Device{}, nil, errors.New("inactive")
		}
		return d, secret, nil
	}
	eng := engine.New(store, hub.New(), engine.DefaultConfig(), nil, log)
	return &hook{secrets: secrets, engine: eng, log: log, now: time.Now}, store
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func client(id, username string) *mqtt.Client {
	cl := &mqtt.Client{ID: id}
	cl.Properties.Username = []byte(username)
	return cl
}

func connect(username, password string) packets.Packet {
	var pk packets.Packet
	pk.Connect.Username = []byte(username)
	pk.Connect.Password = []byte(password)
	return pk
}

func TestAuthenticate(t *testing.T) {
	h, _ := newHook(t)
	now := time.Now().Unix()
	good := mqttPassword("dev_1", now)

	cases := []struct {
		name           string
		clientID, user string
		password       string
		want           bool
	}{
		{"valid", "dev_1", "dev_1", good, true},
		{"client id differs from username", "other", "dev_1", good, false},
		{"unknown device", "dev_x", "dev_x", secure.MQTTPassword(secret, "dev_x", now), false},
		{"expired password", "dev_1", "dev_1", mqttPassword("dev_1", now-600), false},
		{"password for another device", "dev_1", "dev_1", secure.MQTTPassword(secret, "dev_2", now), false},
		{"garbage", "dev_1", "dev_1", "hunter2", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := h.OnConnectAuthenticate(client(c.clientID, c.user), connect(c.user, c.password)); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func mqttPassword(id string, unix int64) string { return secure.MQTTPassword(secret, id, unix) }

func TestACL(t *testing.T) {
	h, _ := newHook(t)
	cl := client("dev_1", "dev_1")
	if !h.OnACLCheck(cl, "devices/dev_1/telemetry", true) {
		t.Fatal("a device must be able to publish its own telemetry")
	}
	for _, topic := range []string{"devices/dev_2/telemetry", "devices/+/telemetry", "#", "devices/dev_1/commands"} {
		if h.OnACLCheck(cl, topic, true) {
			t.Fatalf("publish to %q allowed", topic)
		}
	}
	if h.OnACLCheck(cl, "devices/dev_1/telemetry", false) {
		t.Fatal("devices must not subscribe")
	}
}

func TestPublishIngests(t *testing.T) {
	h, store := newHook(t)
	cl := client("dev_1", "dev_1")
	var pk packets.Packet
	pk.TopicName = TelemetryTopic("dev_1")
	pk.Payload = []byte(`{"points":[{"lat":-1.2841,"lon":36.823,"at":` + strconv.FormatInt(time.Now().UnixMilli(), 10) + `,"speedKmh":30}]}`)
	if _, err := h.OnPublish(cl, pk); !errors.Is(err, packets.ErrRejectPacket) {
		t.Fatalf("telemetry should be consumed, not forwarded: %v", err)
	}
	st, err := store.GetState(context.Background(), "org", "veh")
	must(t, err)
	if st.Last == nil || st.Last.SpeedKmh != 30 {
		t.Fatalf("state = %+v", st)
	}

	pk.Payload = []byte(`not json`)
	if _, err := h.OnPublish(cl, pk); !errors.Is(err, packets.ErrRejectPacket) {
		t.Fatal("bad payload must be rejected")
	}
}
