// Package geo holds the small amount of geometry FleetTrack needs: distances
// on the Earth's surface and point-in-polygon tests for geofences.
package geo

import (
	"errors"
	"math"
)

const earthRadiusM = 6_371_008.8

// Point is a WGS84 coordinate in decimal degrees.
type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// Valid reports whether p is a real coordinate and not the 0,0 "null island"
// that faulty GPS units report before they have a fix.
func (p Point) Valid() bool {
	if math.IsNaN(p.Lat) || math.IsNaN(p.Lon) {
		return false
	}
	if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 {
		return false
	}
	return !(p.Lat == 0 && p.Lon == 0)
}

// DistanceM is the great-circle (haversine) distance between a and b in metres.
func DistanceM(a, b Point) float64 {
	φ1, φ2 := rad(a.Lat), rad(b.Lat)
	dφ, dλ := rad(b.Lat-a.Lat), rad(b.Lon-a.Lon)
	h := math.Sin(dφ/2)*math.Sin(dφ/2) + math.Cos(φ1)*math.Cos(φ2)*math.Sin(dλ/2)*math.Sin(dλ/2)
	return 2 * earthRadiusM * math.Asin(math.Min(1, math.Sqrt(h)))
}

func rad(deg float64) float64 { return deg * math.Pi / 180 }

// Polygon is a closed ring of points. The last point need not repeat the first.
type Polygon []Point

var ErrPolygon = errors.New("a geofence needs between 3 and 500 valid points")

// Validate checks the ring has a usable number of real points.
func (pg Polygon) Validate() error {
	if len(pg) < 3 || len(pg) > 500 {
		return ErrPolygon
	}
	for _, p := range pg {
		if !p.Valid() {
			return ErrPolygon
		}
	}
	return nil
}

// Contains reports whether p lies inside the polygon (ray casting). Fences
// are city-sized, so treating degrees as planar is accurate enough.
func (pg Polygon) Contains(p Point) bool {
	inside := false
	for i, j := 0, len(pg)-1; i < len(pg); j, i = i, i+1 {
		a, b := pg[i], pg[j]
		if (a.Lat > p.Lat) != (b.Lat > p.Lat) &&
			p.Lon < (b.Lon-a.Lon)*(p.Lat-a.Lat)/(b.Lat-a.Lat)+a.Lon {
			inside = !inside
		}
	}
	return inside
}

// Bounds returns the south-west and north-east corners of the polygon.
func (pg Polygon) Bounds() (sw, ne Point) {
	sw, ne = pg[0], pg[0]
	for _, p := range pg[1:] {
		sw.Lat, sw.Lon = math.Min(sw.Lat, p.Lat), math.Min(sw.Lon, p.Lon)
		ne.Lat, ne.Lon = math.Max(ne.Lat, p.Lat), math.Max(ne.Lon, p.Lon)
	}
	return sw, ne
}
