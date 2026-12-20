package geo

import (
	"math"
	"testing"
)

var (
	kenyattaAve = Point{Lat: -1.2841, Lon: 36.8230} // Kenyatta Ave / Moi Ave, Nairobi CBD
	jkia        = Point{Lat: -1.3192, Lon: 36.9278} // the airport
	thika       = Point{Lat: -1.0333, Lon: 37.0693}
)

func TestDistance(t *testing.T) {
	cases := []struct {
		name    string
		a, b    Point
		wantKm  float64
		tolerKm float64
	}{
		{"same point", kenyattaAve, kenyattaAve, 0, 0.001},
		{"CBD to JKIA", kenyattaAve, jkia, 12.29, 0.02}, // straight line, not road distance
		{"CBD to Thika", kenyattaAve, thika, 39.08, 0.02},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DistanceM(c.a, c.b) / 1000
			if math.Abs(got-c.wantKm) > c.tolerKm {
				t.Fatalf("DistanceM = %.2f km, want %.2f ± %.2f", got, c.wantKm, c.tolerKm)
			}
			if back := DistanceM(c.b, c.a) / 1000; math.Abs(back-got) > 1e-9 {
				t.Fatalf("distance is not symmetric: %v vs %v", got, back)
			}
		})
	}
}

func TestValid(t *testing.T) {
	for _, p := range []Point{{0, 0}, {91, 0}, {0, 181}, {math.NaN(), 1}} {
		if p.Valid() {
			t.Errorf("%v should be invalid", p)
		}
	}
	if !kenyattaAve.Valid() {
		t.Error("a Nairobi coordinate should be valid")
	}
}

// Roughly the Nairobi CBD, bounded by Uhuru Highway, Haile Selassie Avenue,
// Moi Avenue and University Way.
var cbd = Polygon{
	{-1.2790, 36.8150}, {-1.2795, 36.8270}, {-1.2900, 36.8290}, {-1.2930, 36.8180},
}

func TestContains(t *testing.T) {
	if !cbd.Contains(kenyattaAve) {
		t.Error("Kenyatta Avenue should be inside the CBD fence")
	}
	if cbd.Contains(jkia) {
		t.Error("JKIA should be outside the CBD fence")
	}
	// A concave "L" shape: the notch must count as outside.
	l := Polygon{{0, 0.001}, {0, 2}, {1, 2}, {1, 1}, {2, 1}, {2, 0.001}}
	if !l.Contains(Point{0.5, 1.5}) || !l.Contains(Point{1.5, 0.5}) {
		t.Error("points in both arms of the L should be inside")
	}
	if l.Contains(Point{1.5, 1.5}) {
		t.Error("the notch of the L should be outside")
	}
}

func TestPolygonValidate(t *testing.T) {
	if err := cbd.Validate(); err != nil {
		t.Fatal(err)
	}
	if (Polygon{{1, 1}, {2, 2}}).Validate() == nil {
		t.Error("two points are not a polygon")
	}
	if (Polygon{{1, 1}, {2, 2}, {0, 0}}).Validate() == nil {
		t.Error("a 0,0 vertex should be rejected")
	}
}

func TestBounds(t *testing.T) {
	sw, ne := cbd.Bounds()
	if sw != (Point{-1.2930, 36.8150}) || ne != (Point{-1.2790, 36.8290}) {
		t.Fatalf("Bounds = %v %v", sw, ne)
	}
}
