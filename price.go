package rideapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Point [Public]: a place on the map.
type Point struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// Route [Public]: the way between two points.
type Route struct {
	Meters  int64        `json:"meters"`
	Seconds int64        `json:"seconds"`
	Line    [][2]float64 `json:"line"` // longitude, latitude
}

// Vehicle [Public]: a kind of vehicle with its price.
type Vehicle struct {
	ID          string `json:"id"`    // "tuktuk"
	Name        string `json:"name"`  // "Tuk tuk"
	Seats       int    `json:"seats"` // 3
	Base        int64  `json:"base"`  // price of the first meters
	FirstMeters int64  `json:"first_meters"`
	PerKM       int64  `json:"per_km"`     // after the first meters
	PerMinute   int64  `json:"per_minute"` // of the whole trip
}

// Price [Public]: returns the price of a trip, rounded up.
func (v Vehicle) Price(route Route, round int64) int64 {
	price := v.Base + (max(0, route.Meters-v.FirstMeters)*v.PerKM+999)/1000 + (route.Seconds*v.PerMinute+59)/60
	return (price + round - 1) / round * round
}

// DefaultVehicles [Public]: example prices in riel, set your own.
func DefaultVehicles() []Vehicle {
	return []Vehicle{
		{ID: "moto", Name: "Motorbike", Seats: 1, Base: 2000, FirstMeters: 1000, PerKM: 1000},
		{ID: "tuktuk", Name: "Tuk tuk", Seats: 3, Base: 3000, FirstMeters: 1000, PerKM: 1500},
		{ID: "car", Name: "Car", Seats: 4, Base: 5000, FirstMeters: 1000, PerKM: 2500},
	}
}

// valid [Private]: tells if the point is on the map; 0,0 is a missing value.
func (p Point) valid() bool {
	return p.Lat >= -90 && p.Lat <= 90 && p.Lng >= -180 && p.Lng <= 180 && (p.Lat != 0 || p.Lng != 0)
}

// Meters [Public]: returns the straight distance to another point.
func (p Point) Meters(to Point) float64 {
	rad := math.Pi / 180
	a := math.Pow(math.Sin((to.Lat-p.Lat)*rad/2), 2) + math.Cos(p.Lat*rad)*math.Cos(to.Lat*rad)*math.Pow(math.Sin((to.Lng-p.Lng)*rad/2), 2)
	return 2 * 6_371_000 * math.Asin(math.Sqrt(min(a, 1)))
}

// Straight [Public]: guesses the way without a map server: 1.4 times the straight line, 20 km/h.
func Straight(_ context.Context, from, to Point) (Route, error) {
	meters := int64(from.Meters(to) * 1.4)
	return Route{Meters: meters, Seconds: meters * 18 / 100, Line: [][2]float64{{from.Lng, from.Lat}, {to.Lng, to.Lat}}}, nil
}

// OSRM [Public]: real roads from your own OSRM server, "http://127.0.0.1:5000".
func OSRM(server string) func(ctx context.Context, from, to Point) (Route, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	return func(ctx context.Context, from, to Point) (Route, error) {
		url := fmt.Sprintf("%s/route/v1/driving/%f,%f;%f,%f?overview=full&geometries=geojson", strings.TrimRight(server, "/"), from.Lng, from.Lat, to.Lng, to.Lat)
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return Route{}, err
		}
		answer, err := client.Do(request)
		if err != nil {
			return Route{}, err
		}
		defer answer.Body.Close()
		var body struct {
			Code   string
			Routes []struct {
				Distance, Duration float64
				Geometry           struct{ Coordinates [][2]float64 }
			}
		}
		if err := json.NewDecoder(io.LimitReader(answer.Body, 8<<20)).Decode(&body); err != nil {
			return Route{}, fmt.Errorf("osrm: status %d: %w", answer.StatusCode, err)
		}
		if body.Code == "NoRoute" || body.Code == "NoSegment" {
			return Route{}, ErrNoRoute
		}
		if body.Code != "Ok" || len(body.Routes) == 0 {
			return Route{}, errors.New("osrm: " + body.Code)
		}
		best := body.Routes[0]
		return Route{Meters: int64(best.Distance), Seconds: int64(best.Duration), Line: best.Geometry.Coordinates}, nil
	}
}
