// Command simulator drives virtual matatus along Nairobi routes and sends
// signed telemetry to fleetd, so the system can be demonstrated and load-tested
// without hardware.
//
//	simulator -url http://localhost:8080 -bootstrap $FLEET_BOOTSTRAP_TOKEN -vehicles 6
//
// It creates an organisation, vehicles and devices, prints the admin token for
// the dashboard, then reports positions every few seconds.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/geo"
	"github.com/honestke/fleettrack/internal/secure"
)

// Routes out of the CBD, as rough waypoints.
var routes = map[string][]geo.Point{
	"Thika Road":   {{Lat: -1.2833, Lon: 36.8250}, {Lat: -1.2650, Lon: 36.8400}, {Lat: -1.2400, Lon: 36.8780}, {Lat: -1.2190, Lon: 36.8890}, {Lat: -1.1960, Lon: 36.9300}, {Lat: -1.1500, Lon: 36.9600}},
	"Mombasa Road": {{Lat: -1.2920, Lon: 36.8280}, {Lat: -1.3080, Lon: 36.8330}, {Lat: -1.3240, Lon: 36.8500}, {Lat: -1.3370, Lon: 36.8780}, {Lat: -1.3600, Lon: 36.9100}},
	"Ngong Road":   {{Lat: -1.2950, Lon: 36.8150}, {Lat: -1.3000, Lon: 36.7900}, {Lat: -1.3020, Lon: 36.7650}, {Lat: -1.3100, Lon: 36.7400}, {Lat: -1.3300, Lon: 36.7100}},
	"Waiyaki Way":  {{Lat: -1.2780, Lon: 36.8100}, {Lat: -1.2650, Lon: 36.7900}, {Lat: -1.2560, Lon: 36.7700}, {Lat: -1.2500, Lon: 36.7450}, {Lat: -1.2450, Lon: 36.7150}},
	"Jogoo Road":   {{Lat: -1.2870, Lon: 36.8330}, {Lat: -1.2900, Lon: 36.8550}, {Lat: -1.2920, Lon: 36.8750}, {Lat: -1.2880, Lon: 36.9000}, {Lat: -1.2850, Lon: 36.9250}},
}

type vehicle struct {
	plate    string
	deviceID string
	secret   []byte
	route    []geo.Point
	leg      int
	frac     float64
	forward  bool
	speed    float64
}

func main() {
	base := flag.String("url", "http://localhost:8080", "fleetd base URL")
	bootstrap := flag.String("bootstrap", os.Getenv("FLEET_BOOTSTRAP_TOKEN"), "bootstrap token")
	count := flag.Int("vehicles", 6, "number of vehicles")
	every := flag.Duration("every", 3*time.Second, "report interval")
	speeder := flag.Bool("speeder", true, "make one vehicle break the speed limit now and then")
	flag.Parse()
	if *bootstrap == "" {
		log.Fatal("set -bootstrap or FLEET_BOOTSTRAP_TOKEN")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	c := &client{base: *base, http: &http.Client{Timeout: 10 * time.Second}}

	var org struct {
		Token string `json:"token"`
	}
	must(c.call("POST", "/v1/orgs", *bootstrap, map[string]string{"name": "Demo Sacco " + time.Now().Format("15:04")}, &org))
	fmt.Printf("\nDashboard: %s\nAdmin token (sign in with this): %s\n\n", *base, org.Token)

	// The CBD stage as a geofence, so arrivals and departures raise alerts.
	must(c.call("POST", "/v1/geofences", org.Token, map[string]any{
		"name": "CBD stage", "alertOnEnter": true, "alertOnExit": true,
		"polygon": []geo.Point{{Lat: -1.2790, Lon: 36.8180}, {Lat: -1.2790, Lon: 36.8320}, {Lat: -1.2900, Lon: 36.8320}, {Lat: -1.2900, Lon: 36.8180}},
	}, nil))

	names := make([]string, 0, len(routes))
	for n := range routes {
		names = append(names, n)
	}
	var fleet []*vehicle
	for i := range *count {
		plate := fmt.Sprintf("KD%c %03d%c", 'A'+rune(i%26), 100+rand.IntN(900), 'A'+rune(rand.IntN(26)))
		var v struct {
			ID string `json:"id"`
		}
		must(c.call("POST", "/v1/vehicles", org.Token, map[string]any{"plate": plate, "kind": "matatu", "speedLimitKmh": 80}, &v))
		var d struct {
			Device struct {
				ID string `json:"id"`
			} `json:"device"`
			Secret string `json:"secret"`
		}
		must(c.call("POST", "/v1/vehicles/"+v.ID+"/devices", org.Token, nil, &d))
		route := routes[names[i%len(names)]]
		fleet = append(fleet, &vehicle{plate: plate, deviceID: d.Device.ID, secret: []byte(d.Secret), route: route,
			leg: rand.IntN(len(route) - 1), frac: rand.Float64(), forward: i%2 == 0, speed: 30 + rand.Float64()*30})
		fmt.Printf("  %s on %s\n", plate, names[i%len(names)])
	}

	t := time.NewTicker(*every)
	defer t.Stop()
	for tick := 0; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for i, v := range fleet {
			target := 25 + rand.Float64()*40
			if *speeder && i == 0 && tick%40 >= 30 {
				target = 95 + rand.Float64()*15 // a stretch of speeding
			}
			v.speed += (target - v.speed) * 0.3
			p := v.advance(v.speed * every.Hours() * 1000)
			batch := engine.Batch{Points: []engine.Report{{
				Lat: p.Lat, Lon: p.Lon, At: time.Now().UnixMilli(), SpeedKmh: math.Round(v.speed*10) / 10,
				Heading: 0, Ignition: true,
			}}}
			if err := c.ingest(v, batch); err != nil {
				log.Printf("%s: %v", v.plate, err)
			}
		}
	}
}

// advance moves the vehicle metres along its route, bouncing at the ends.
func (v *vehicle) advance(metres float64) geo.Point {
	for metres > 0 {
		a, b := v.route[v.leg], v.route[v.leg+1]
		legLen := geo.DistanceM(a, b)
		remaining := legLen * (1 - v.frac)
		if !v.forward {
			remaining = legLen * v.frac
		}
		if metres < remaining {
			step := metres / legLen
			if v.forward {
				v.frac += step
			} else {
				v.frac -= step
			}
			break
		}
		metres -= remaining
		switch {
		case v.forward && v.leg+2 < len(v.route):
			v.leg, v.frac = v.leg+1, 0
		case !v.forward && v.leg > 0:
			v.leg, v.frac = v.leg-1, 1
		default:
			v.forward = !v.forward
		}
	}
	a, b := v.route[v.leg], v.route[v.leg+1]
	return geo.Point{Lat: a.Lat + (b.Lat-a.Lat)*v.frac, Lon: a.Lon + (b.Lon-a.Lon)*v.frac}
}

type client struct {
	base string
	http *http.Client
}

func (c *client) call(method, path, token string, in, out any) error {
	var body bytes.Buffer
	if in != nil {
		if err := json.NewEncoder(&body).Encode(in); err != nil {
			return err
		}
	}
	req, err := http.NewRequest(method, c.base+path, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		var e struct{ Error string }
		_ = json.NewDecoder(res.Body).Decode(&e)
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, e.Error)
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	return nil
}

// ingest sends a batch signed the way a real tracker would.
func (c *client) ingest(v *vehicle, b engine.Batch) error {
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	ts := time.Now().Unix()
	nonce := secure.RandomToken(16)
	req, err := http.NewRequest("POST", c.base+"/v1/ingest", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Device-Id", v.deviceID)
	req.Header.Set("X-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Nonce", nonce)
	req.Header.Set("X-Signature", secure.Sign(v.secret, secure.SigningString(v.deviceID, ts, nonce, body)))
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return fmt.Errorf("ingest: %s", res.Status)
	}
	return nil
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
