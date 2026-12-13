// Package geo holds Chicago's 77 community areas (name + centroid) and distances between them.
package geo

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"sort"
)

//go:embed community_areas.json
var raw []byte

type Area struct {
	ID   int     `json:"area"`
	Name string  `json:"name"`
	Lat  float64 `json:"lat"`
	Lon  float64 `json:"lon"`
}

type Areas struct {
	byID map[int]Area
}

func Load() (*Areas, error) {
	var f struct {
		Areas []Area `json:"areas"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse community areas: %w", err)
	}
	a := &Areas{byID: map[int]Area{}}
	for _, x := range f.Areas {
		a.byID[x.ID] = x
	}
	return a, nil
}

func (a *Areas) Get(id int) (Area, bool) {
	x, ok := a.byID[id]
	return x, ok
}

func (a *Areas) Name(id int) string {
	if x, ok := a.byID[id]; ok {
		return x.Name
	}
	return fmt.Sprintf("Area %d", id)
}

type Neighbor struct {
	Area
	KM float64 `json:"km"`
}

// Within returns other areas whose centroid is within km of the area's centroid, nearest first.
func (a *Areas) Within(id int, km float64) []Neighbor {
	center, ok := a.byID[id]
	if !ok {
		return nil
	}
	var out []Neighbor
	for _, x := range a.byID {
		if x.ID == id {
			continue
		}
		if d := Haversine(center.Lat, center.Lon, x.Lat, x.Lon); d <= km {
			out = append(out, Neighbor{Area: x, KM: math.Round(d*10) / 10})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].KM < out[j].KM })
	return out
}

func Haversine(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371.0
	rad := math.Pi / 180
	dLat, dLon := (lat2-lat1)*rad, (lon2-lon1)*rad
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * r * math.Asin(math.Sqrt(h))
}
