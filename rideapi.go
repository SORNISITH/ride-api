// Package rideapi:
//
//	rides := rideapi.New(rideapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Live: live, Admin: perms.Require("rides", "manage")})
//	err := rides.Init()
//
// Routes: /api/rides  /api/rides/driver  /api/rides/admin
// Custom: Config{Vehicles: rideapi.DefaultVehicles(), Route: rideapi.OSRM("http://127.0.0.1:5000")}
package rideapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

// Status of a ride.
const (
	Searching = "searching" // looking for a driver
	Accepted  = "accepted"  // the driver is on the way
	Arrived   = "arrived"   // the driver waits for the rider
	Riding    = "riding"
	Done      = "done"
	Cancelled = "cancelled"
	NoDriver  = "no_driver" // nobody accepted in time
)

// Ride [Public]: one trip.
type Ride struct {
	ID          string  `json:"id" db:"id,key,size=40"`
	Active      string  `json:"-" db:"active,size=191,unique"` // rider while the ride is open, so one rider has one ride
	Status      string  `json:"status" db:"status,size=20,index"`
	Vehicle     string  `json:"vehicle" db:"vehicle,size=40"`
	RiderID     string  `json:"-" db:"rider_id,size=191,index"`
	RiderName   string  `json:"rider_name" db:"rider_name,size=100"`
	RiderPhone  string  `json:"rider_phone" db:"rider_phone,size=30"`
	DriverID    string  `json:"-" db:"driver_id,size=191,index"`
	DriverName  string  `json:"driver_name" db:"driver_name,size=100"`
	DriverPhone string  `json:"driver_phone" db:"driver_phone,size=30"`
	Plate       string  `json:"plate" db:"plate,size=30"`
	FromLat     float64 `json:"from_lat" db:"from_lat"`
	FromLng     float64 `json:"from_lng" db:"from_lng"`
	FromText    string  `json:"from_text" db:"from_text,size=200"`
	ToLat       float64 `json:"to_lat" db:"to_lat"`
	ToLng       float64 `json:"to_lng" db:"to_lng"`
	ToText      string  `json:"to_text" db:"to_text,size=200"`
	Note        string  `json:"note" db:"note,size=300"` // "red gate"
	Meters      int64   `json:"meters" db:"meters"`
	Seconds     int64   `json:"seconds" db:"seconds"`
	Price       int64   `json:"price" db:"price"`
	Currency    string  `json:"currency" db:"currency,size=10"`
	Stars       int64   `json:"stars" db:"stars"` // 1 to 5, 0 = not rated
	StarsNote   string  `json:"stars_note" db:"stars_note,size=500"`
	Reason      string  `json:"reason" db:"reason,size=200"` // why it was cancelled
	CancelledBy string  `json:"cancelled_by" db:"cancelled_by,size=10"`
	OfferedTo   string  `json:"-" db:"offered_to,size=191"`
	OfferUntil  int64   `json:"offer_until" db:"offer_until,index"`
	SearchUntil int64   `json:"-" db:"search_until"`
	Tried       string  `json:"-" db:"tried"` // drivers that had the offer, one in each line
	CreatedAt   int64   `json:"created_at" db:"created_at,index"`
	AcceptedAt  int64   `json:"accepted_at" db:"accepted_at"`
	StartedAt   int64   `json:"started_at" db:"started_at"`
	EndedAt     int64   `json:"ended_at" db:"ended_at"`
}

// Driver [Public]: a person who takes rides.
type Driver struct {
	ID        string  `json:"id" db:"user_id,key,size=191"`
	Name      string  `json:"name" db:"name,size=100"`
	Phone     string  `json:"phone" db:"phone,size=30"`
	Vehicle   string  `json:"vehicle" db:"vehicle,size=40"`
	Plate     string  `json:"plate" db:"plate,size=30"`
	Approved  bool    `json:"approved" db:"approved"`
	Online    bool    `json:"online" db:"online"`
	Lat       float64 `json:"lat" db:"lat,index"`
	Lng       float64 `json:"lng" db:"lng"`
	SeenAt    int64   `json:"seen_at" db:"seen_at"`
	RideID    string  `json:"-" db:"ride_id,size=40,index"` // offer or open ride, so one driver has one
	StarsSum  int64   `json:"stars_sum" db:"stars_sum"`
	Ratings   int64   `json:"ratings" db:"ratings"`
	CreatedAt int64   `json:"created_at" db:"created_at,index"`
}

// Live [Interface]: sends events to open pages, for example live-api.
type Live interface {
	Publish(topic, event string, value any) error
}

// Frontend [Interface]: pages of the module, for example ride-ui; login is the sign-in page of auth-api or "".
type Frontend interface {
	Mount(r gin.IRouter, api, login string) error
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router      gin.IRouter                                              // r, or nil -> no routes
	Auth        authapi.Authenticator                                    // required with Router
	DB          *sql.DB                                                  // required
	Dialect     string                                                   // "sqlite" (default) | "postgres" | "mysql"
	TablePrefix string                                                   // "nz_ride_" (default)
	Prefix      string                                                   // "/api/rides" (default)
	Vehicles    []Vehicle                                                // rideapi.DefaultVehicles() (default)
	Currency    string                                                   // "KHR" (default)
	Round       int64                                                    // 100 (default), prices are rounded up to it
	Route       func(ctx context.Context, from, to Point) (Route, error) // rideapi.OSRM("http://127.0.0.1:5000"); rideapi.Straight (default)
	Radius      float64                                                  // 5000 (default) meters, how far a driver can be
	MaxMeters   int64                                                    // 100000 (default), longest trip
	OfferTime   time.Duration                                            // 15 * time.Second (default), time for one driver to accept
	SearchTime  time.Duration                                            // 3 * time.Minute (default), then the ride ends without a driver
	SeenTime    time.Duration                                            // time.Minute (default), a driver without a newer position gets no offer
	Live        Live                                                     // live-api; nil -> the pages ask again every few seconds
	Admin       gin.HandlerFunc                                          // perms.Require("rides", "manage"); nil -> no admin routes
	Check       func(ride *Ride) error                                   // own rules before booking, the error is shown to the rider
	OnChange    func(ctx context.Context, ride Ride)                     // after each new status: payment, messages
	UI          Frontend                                                 // rideui.New(rideui.Config{}); nil -> no pages
	Logger      *slog.Logger                                             // slog.Default() (default)
}

// Module [Public]: books rides and finds drivers.
type Module struct {
	config  Config
	rides   dbtable.Table[Ride]
	drivers dbtable.Table[Driver]
	stop    context.CancelFunc
	work    sync.WaitGroup
}

// Error [Public]: a message for the user with its HTTP status.
type Error struct {
	Status  int
	Message string
}

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

var (
	ErrNotFound error = &Error{http.StatusNotFound, "ride not found"}
	ErrNoRoute  error = &Error{http.StatusBadRequest, "there is no road between these places"}
	ErrTooLate  error = &Error{http.StatusConflict, "too late, the ride has changed"}

	errNotApproved error = &Error{http.StatusForbidden, "your account is not approved yet"}
)

// New [Public]: creates the module.
func New(config Config) *Module {
	or := func(value *string, fallback string) {
		if *value == "" {
			*value = fallback
		}
	}
	or(&config.Dialect, "sqlite")
	or(&config.TablePrefix, "nz_ride_")
	or(&config.Prefix, "/api/rides")
	or(&config.Currency, "KHR")
	if len(config.Vehicles) == 0 {
		config.Vehicles = DefaultVehicles()
	}
	if config.Route == nil {
		config.Route = Straight
	}
	config.Round = max(config.Round, 0)
	if config.Round == 0 {
		config.Round = 100
	}
	if config.Radius <= 0 {
		config.Radius = 5000
	}
	if config.MaxMeters <= 0 {
		config.MaxMeters = 100_000
	}
	if config.OfferTime <= 0 {
		config.OfferTime = 15 * time.Second
	}
	if config.SearchTime <= 0 {
		config.SearchTime = 3 * time.Minute
	}
	if config.SeenTime <= 0 {
		config.SeenTime = time.Minute
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{
		config:  config,
		rides:   dbtable.Table[Ride]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "rides"},
		drivers: dbtable.Table[Driver]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "drivers"},
	}
}

// Init [Public]: creates the tables, mounts the routes and starts looking for drivers.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil || c.Router != nil && c.Auth == nil {
		return errors.New("ride-api: DB is required, and Auth with Router")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.rides.Sync(ctx), m.drivers.Sync(ctx)); err != nil {
		return fmt.Errorf("ride-api: %w", err)
	}
	if c.Router != nil {
		m.mount()
		if c.UI != nil {
			login := ""
			if auth, ok := c.Auth.(*authapi.Module); ok {
				login = auth.Routes.LoginPage
			}
			if err := c.UI.Mount(c.Router, c.Prefix, login); err != nil {
				return fmt.Errorf("ride-api: %w", err)
			}
		}
	}
	if m.stop != nil {
		return nil
	}
	loop, stop := context.WithCancel(context.Background())
	m.stop = stop
	m.work.Go(func() {
		for tick := time.NewTicker(time.Second); ; {
			select {
			case <-loop.Done():
				tick.Stop()
				return
			case <-tick.C:
				if err := m.Search(loop); err != nil && loop.Err() == nil {
					c.Logger.Error("ride-api: search", "error", err)
				}
			}
		}
	})
	return nil
}

// Close [Public]: stops looking for drivers; open rides continue after the next start.
func (m *Module) Close() {
	if m.stop != nil {
		m.stop()
		m.work.Wait()
	}
}

// now [Private]: the time in milliseconds.
func now() int64 { return time.Now().UnixMilli() }

// clean [Private]: removes spaces around the text and letters that databases refuse, and checks its length.
func clean(name string, text *string, size int, required bool) error {
	*text = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(*text, ""), "\x00", ""))
	if required && *text == "" {
		return &Error{http.StatusBadRequest, name + " is required"}
	}
	if len([]rune(*text)) > size {
		return &Error{http.StatusBadRequest, fmt.Sprintf("%s: %d characters at most", name, size)}
	}
	return nil
}

// Plan [Public]: returns the way and the price of each vehicle.
func (m *Module) Plan(ctx context.Context, from, to Point) (Route, map[string]int64, error) {
	if !from.valid() || !to.valid() {
		return Route{}, nil, &Error{http.StatusBadRequest, "choose both places on the map"}
	}
	far := &Error{http.StatusBadRequest, fmt.Sprintf("the trip is longer than %d km", m.config.MaxMeters/1000)}
	if from.Meters(to) > float64(m.config.MaxMeters) {
		return Route{}, nil, far
	}
	route, err := m.config.Route(ctx, from, to)
	if err != nil {
		var refused *Error
		if errors.As(err, &refused) || ctx.Err() != nil {
			return Route{}, nil, err
		}
		m.config.Logger.Error("ride-api: the map server does not answer, the way is a guess", "error", err)
		route, _ = Straight(ctx, from, to)
	}
	if route.Meters > m.config.MaxMeters {
		return Route{}, nil, far
	}
	prices := map[string]int64{}
	for _, v := range m.config.Vehicles {
		prices[v.ID] = v.Price(route, m.config.Round)
	}
	return route, prices, nil
}

// Book [Public]: books a ride for ride.RiderID; a Price that is not the current one is refused.
func (m *Module) Book(ctx context.Context, ride Ride) (Ride, error) {
	if ride.RiderID == "" {
		return ride, errors.New("ride-api: RiderID is required")
	}
	if err := errors.Join(clean("rider_name", &ride.RiderName, 100, true), clean("rider_phone", &ride.RiderPhone, 30, true), clean("from_text", &ride.FromText, 200, false),
		clean("to_text", &ride.ToText, 200, false), clean("note", &ride.Note, 300, false)); err != nil {
		return ride, err
	}
	if !slices.ContainsFunc(m.config.Vehicles, func(v Vehicle) bool { return v.ID == ride.Vehicle }) {
		return ride, &Error{http.StatusBadRequest, "unknown vehicle"}
	}
	route, prices, err := m.Plan(ctx, Point{ride.FromLat, ride.FromLng}, Point{ride.ToLat, ride.ToLng})
	if err != nil {
		return ride, err
	}
	price, at := prices[ride.Vehicle], now()
	if ride.Price != price {
		return ride, &Error{http.StatusConflict, fmt.Sprintf("the price is now %d %s, look again", price, m.config.Currency)}
	}
	// Only the wanted fields: the rest of the input is not trusted.
	ride = Ride{ID: newID(), Active: ride.RiderID, Status: Searching, Vehicle: ride.Vehicle, RiderID: ride.RiderID, RiderName: ride.RiderName, RiderPhone: ride.RiderPhone,
		FromLat: ride.FromLat, FromLng: ride.FromLng, FromText: ride.FromText, ToLat: ride.ToLat, ToLng: ride.ToLng, ToText: ride.ToText, Note: ride.Note,
		Meters: route.Meters, Seconds: route.Seconds, Price: price, Currency: m.config.Currency, OfferUntil: at, SearchUntil: at + m.config.SearchTime.Milliseconds(), CreatedAt: at}
	if m.config.Check != nil {
		if err := m.config.Check(&ride); err != nil {
			return ride, &Error{http.StatusBadRequest, err.Error()}
		}
	}
	if err := m.rides.Insert(ctx, ride); err != nil {
		// The unique column refuses a second open ride.
		if open, findErr := m.rides.Find(ctx, "WHERE active = ?", ride.RiderID); findErr == nil && len(open) > 0 {
			return ride, &Error{http.StatusConflict, "you already have an open ride"}
		}
		return ride, err
	}
	m.changed(ctx, ride)
	return ride, m.next(ctx, ride)
}

// Get [Public]: returns a ride.
func (m *Module) Get(ctx context.Context, id string) (Ride, error) {
	return one(m.rides.Find(ctx, "WHERE id = ?", id))
}

// Driver [Public]: returns a driver.
func (m *Module) Driver(ctx context.Context, userID string) (Driver, error) {
	return one(m.drivers.Find(ctx, "WHERE user_id = ?", userID))
}

// one [Private]: returns the first row, or ErrNotFound.
func one[T any](rows []T, err error) (T, error) {
	var row T
	if err == nil && len(rows) == 0 {
		err = ErrNotFound
	}
	if err == nil {
		row = rows[0]
	}
	return row, err
}

// History [Public]: returns rides of a user as rider or driver, of everyone with ""; before is a CreatedAt, 0 = newest.
func (m *Module) History(ctx context.Context, userID string, before int64, limit int) ([]Ride, error) {
	if before <= 0 {
		before = 1 << 62
	}
	limit = min(max(limit, 1), 100)
	if userID == "" {
		return m.rides.Find(ctx, "WHERE created_at < ? ORDER BY created_at DESC LIMIT ?", before, limit)
	}
	return m.rides.Find(ctx, "WHERE (rider_id = ? OR driver_id = ?) AND created_at < ? ORDER BY created_at DESC LIMIT ?", userID, userID, before, limit)
}

// Current [Public]: returns the open ride of a rider, and the offer or open ride of a driver.
func (m *Module) Current(ctx context.Context, userID string) (asRider, asDriver *Ride, err error) {
	rides, err := m.rides.Find(ctx, "WHERE active = ?", userID)
	if err != nil {
		return nil, nil, err
	}
	if len(rides) > 0 {
		asRider = &rides[0]
	}
	driver, err := m.Driver(ctx, userID)
	if errors.Is(err, ErrNotFound) || err == nil && driver.RideID == "" {
		return asRider, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	ride, err := m.Get(ctx, driver.RideID)
	if errors.Is(err, ErrNotFound) || err == nil && ride.Status == Searching && (ride.OfferedTo != userID || ride.OfferUntil <= now()) {
		return asRider, nil, nil
	}
	return asRider, &ride, err
}

// changed [Private]: tells the pages and the app about a new status; the pages load the ride again.
func (m *Module) changed(ctx context.Context, ride Ride, also ...string) {
	for _, user := range append(also, ride.RiderID, ride.DriverID, ride.OfferedTo) {
		m.tell(user, "ride", gin.H{"id": ride.ID})
	}
	if m.config.OnChange != nil {
		m.config.OnChange(context.WithoutCancel(ctx), ride)
	}
}

// tell [Private]: sends an event to the pages of a user.
func (m *Module) tell(userID, event string, value any) {
	if m.config.Live == nil || userID == "" {
		return
	}
	if err := m.config.Live.Publish("user:"+userID, event, value); err != nil {
		m.config.Logger.Error("ride-api: live", "error", err)
	}
}
