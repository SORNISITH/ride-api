package rideapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbconnector "github.com/SORNISITH/db-connector"
	"github.com/gin-gonic/gin"
)

type headerAuth struct{}

func (headerAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id}, id != ""
}
func (headerAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }
func (a headerAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

type events struct {
	mu  sync.Mutex
	all []string
}

func (e *events) Publish(topic, event string, _ any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.all = append(e.all, topic+" "+event)
	return nil
}

func (e *events) has(want string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Contains(strings.Join(e.all, "\n")+"\n", want+"\n")
}

var phnomPenh = Point{11.5564, 104.9282}

func north(meters float64) Point { return Point{phnomPenh.Lat + meters/111_320, phnomPenh.Lng} }

func testModule(t *testing.T, db *sql.DB, dialect, prefix string, change func(*Config)) *Module {
	t.Helper()
	config := Config{DB: db, Dialect: dialect, TablePrefix: prefix}
	if change != nil {
		change(&config)
	}
	m := New(config)
	ctx := context.Background()
	if err := errors.Join(m.rides.Sync(ctx), m.drivers.Sync(ctx)); err != nil {
		t.Fatal(err)
	}
	if config.Router != nil {
		m.mount()
	}
	return m
}

func work(t *testing.T, m *Module, id, vehicle string, at Point) {
	t.Helper()
	ctx := context.Background()
	if _, err := m.SaveDriver(ctx, Driver{ID: id, Name: id, Phone: "012", Plate: "1A-" + id, Vehicle: vehicle, Approved: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetOnline(ctx, id, true); err == nil {
		t.Fatal("a driver works without approval")
	}
	if _, err := m.Approve(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetOnline(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Position(ctx, id, at); err != nil {
		t.Fatal(err)
	}
}

func book(m *Module, rider string) (Ride, error) {
	to := north(3000)
	_, prices, err := m.Plan(context.Background(), phnomPenh, to)
	if err != nil {
		return Ride{}, err
	}
	return m.Book(context.Background(), Ride{RiderID: rider, RiderName: rider, RiderPhone: "099", Vehicle: "tuktuk", FromLat: phnomPenh.Lat, FromLng: phnomPenh.Lng, ToLat: to.Lat, ToLng: to.Lng, Price: prices["tuktuk"]})
}

func offered(t *testing.T, m *Module, id string) string {
	t.Helper()
	ride, err := m.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return ride.OfferedTo
}

func TestPrice(t *testing.T) {
	tuktuk := DefaultVehicles()[1]
	for meters, want := range map[int64]int64{0: 3000, 1000: 3000, 1001: 3100, 2000: 4500, 5000: 9000} {
		if got := tuktuk.Price(Route{Meters: meters}, 100); got != want {
			t.Errorf("%d m: %d, want %d", meters, got, want)
		}
	}
	if got := (Vehicle{Base: 100, PerMinute: 60}).Price(Route{Seconds: 61}, 1); got != 161 {
		t.Error(got)
	}
	if meters := phnomPenh.Meters(north(1000)); meters < 995 || meters > 1005 {
		t.Error(meters)
	}
}

func TestRideStory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, prefix string) {
		ctx, r, live := context.Background(), gin.New(), &events{}
		var changes []string
		m := testModule(t, db, dialect, prefix, func(c *Config) {
			c.Router, c.Auth, c.Live = r, headerAuth{}, live
			c.OnChange = func(_ context.Context, ride Ride) { changes = append(changes, ride.Status) }
			c.Admin = func(c *gin.Context) {
				if c.GetHeader("X-User") != "boss" {
					c.AbortWithStatus(http.StatusForbidden)
				}
			}
		})
		do := func(user, method, path, body string, status int, into any) string {
			t.Helper()
			q := httptest.NewRequest(method, "/api/rides"+path, strings.NewReader(body))
			q.Header.Set("X-User", user)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, q)
			if w.Code != status {
				t.Fatalf("%s %s %s: %d, want %d: %s", user, method, path, w.Code, status, w.Body)
			}
			if into != nil {
				if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
					t.Fatal(err)
				}
			}
			return w.Body.String()
		}
		do("", "GET", "/now", "", 401, nil)
		do("dara", "PUT", "/driver", `{"name":"Dara","phone":"012","vehicle":"tuktuk","plate":"1A-1","approved":true}`, 200, nil)
		do("dara", "PUT", "/driver/online", `{"online":true}`, 403, nil)
		do("dara", "PUT", "/admin/drivers/dara", `{"approved":true}`, 403, nil)
		do("dara", "POST", "/none/accept", "", 403, nil)
		do("boss", "PUT", "/admin/drivers/dara", `{"approved":true}`, 200, nil)
		do("dara", "PUT", "/driver/online", `{"online":true}`, 200, nil)
		do("dara", "PUT", "/driver/position", `{"lat":0,"lng":0}`, 400, nil)
		do("dara", "PUT", "/driver/position", `{"lat":11.5574,"lng":104.9282}`, 204, nil)

		from, to := `"from_lat":11.5564,"from_lng":104.9282`, `"to_lat":11.5864,"to_lng":104.9282`
		var plan struct{ Prices map[string]int64 }
		do("ann", "POST", "/plan", `{"from":{"lat":11.5564,"lng":104.9282},"to":{"lat":11.5864,"lng":104.9282}}`, 200, &plan)
		do("ann", "POST", "/plan", `{"from":{"lat":11.5564,"lng":104.9282},"to":{"lat":13.36,"lng":103.86}}`, 400, nil)
		ask := func(price int64) string {
			return fmt.Sprintf(`{"rider_name":"Ann","rider_phone":"099","vehicle":"tuktuk",%s,%s,"price":%d,"status":"done","driver_name":"x"}`, from, to, price)
		}
		do("ann", "POST", "", ask(1), 409, nil)
		var ride Ride
		do("ann", "POST", "", ask(plan.Prices["tuktuk"]), 200, &ride)
		if ride.Status != Searching || ride.DriverName != "" || ride.Price != plan.Prices["tuktuk"] {
			t.Fatalf("%+v", ride)
		}
		do("ann", "POST", "", ask(plan.Prices["tuktuk"]), 409, nil)
		if text := do("dara", "GET", "/now", "", 200, nil); !strings.Contains(text, ride.ID) || strings.Contains(text, "099") {
			t.Fatal("the offer is missing or shows the phone: ", text)
		}
		id := "/" + ride.ID
		do("bob", "GET", id, "", 404, nil)
		do("bob", "POST", id+"/cancel", `{}`, 404, nil)
		do("bob", "POST", id+"/accept", "", 404, nil)
		do("dara", "POST", id+"/start", "", 409, nil)
		do("dara", "POST", id+"/accept", "", 200, nil)
		do("dara", "POST", id+"/accept", "", 409, nil)
		do("dara", "PUT", "/driver/online", `{"online":false}`, 409, nil)
		do("dara", "PUT", "/driver", `{"name":"Dara","phone":"012","vehicle":"car","plate":"2"}`, 409, nil)
		if text := do("dara", "GET", "/now", "", 200, nil); !strings.Contains(text, "099") {
			t.Error("the driver has no phone of the rider: ", text)
		}
		do("dara", "PUT", "/driver/position", `{"lat":11.5565,"lng":104.9282}`, 204, nil)
		if text := do("ann", "GET", "/now", "", 200, nil); !strings.Contains(text, `"plate":"1A-1"`) || !strings.Contains(text, `"position":{"lat":11.5565`) {
			t.Error(text)
		}
		for _, want := range []string{"user:dara ride", "user:ann ride", "user:ann position"} {
			if !live.has(want) {
				t.Error("no event ", want)
			}
		}
		do("dara", "POST", id+"/arrive", "", 200, nil)
		do("ann", "POST", id+"/rate", `{"stars":5}`, 409, nil)
		do("dara", "POST", id+"/start", "", 200, nil)
		do("ann", "POST", id+"/cancel", `{}`, 409, nil)
		if _, ok := errors.AsType[authapi.DeleteRefused](m.DeleteUser(ctx, "ann")); !ok {
			t.Error("deleted during a ride")
		}
		do("dara", "POST", id+"/finish", "", 200, nil)
		do("dara", "POST", id+"/finish", "", 409, nil)
		if text := do("dara", "GET", "", "", 200, nil); !strings.Contains(text, ride.ID) || strings.Contains(text, "099") {
			t.Error("the phone is visible after the ride: ", text)
		}
		do("ann", "POST", id+"/rate", `{"stars":6}`, 400, nil)
		do("ann", "POST", id+"/rate", `{"stars":4,"note":"good"}`, 204, nil)
		do("ann", "POST", id+"/rate", `{"stars":1}`, 409, nil)
		if d, err := m.Driver(ctx, "dara"); err != nil || d.StarsSum != 4 || d.Ratings != 1 || d.RideID != "" {
			t.Errorf("%+v %v", d, err)
		}
		do("ann", "GET", "/admin/rides", "", 403, nil)
		do("boss", "GET", "/admin/rides", "", 200, nil)
		if got := strings.Join(changes, " "); got != "searching accepted arrived riding done" {
			t.Error(got)
		}
		if err := errors.Join(m.DeleteUser(ctx, "ann"), m.DeleteUser(ctx, "dara")); err != nil {
			t.Fatal(err)
		}
		left, err := m.Get(ctx, ride.ID)
		if err != nil || left.RiderPhone+left.RiderName+left.DriverName+left.Plate+left.StarsNote != "" || left.FromLat != 0 || left.Price != ride.Price {
			t.Errorf("%+v %v", left, err)
		}
	})
}

func TestNextDriver(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, prefix string) {
		ctx := context.Background()
		m := testModule(t, db, dialect, prefix, func(c *Config) {
			c.OfferTime, c.SearchTime, c.SeenTime = 300*time.Millisecond, 4*time.Second, 10*time.Second
		})
		work(t, m, "far", "tuktuk", north(2000))
		work(t, m, "near", "tuktuk", north(100))
		work(t, m, "middle", "tuktuk", north(900))
		work(t, m, "moto", "moto", north(10))
		work(t, m, "outside", "tuktuk", north(9000))
		ride, err := book(m, "ann")
		if err != nil {
			t.Fatal(err)
		}
		if got := offered(t, m, ride.ID); got != "near" {
			t.Fatal("not the nearest: ", got)
		}
		if err := m.Decline(ctx, ride.ID, "far"); !errors.Is(err, ErrTooLate) {
			t.Fatal(err)
		}
		if err := m.Decline(ctx, ride.ID, "near"); err != nil || offered(t, m, ride.ID) != "middle" {
			t.Fatal(err, offered(t, m, ride.ID))
		}
		time.Sleep(350 * time.Millisecond)
		if _, err := m.Accept(ctx, ride.ID, "middle"); !errors.Is(err, ErrTooLate) {
			t.Fatal("accepted after the time: ", err)
		}
		if err := m.Search(ctx); err != nil || offered(t, m, ride.ID) != "far" {
			t.Fatal(err, offered(t, m, ride.ID))
		}
		if _, err := m.Accept(ctx, ride.ID, "far"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.CancelByDriver(ctx, ride.ID, "far"); err != nil {
			t.Fatal(err)
		}
		if got := offered(t, m, ride.ID); got != "" {
			t.Fatal("offered again to ", got)
		}
		deadline := time.Now().Add(15 * time.Second)
		for {
			if err := m.Search(ctx); err != nil {
				t.Fatal(err)
			}
			if ride, _ = m.Get(ctx, ride.ID); ride.Status == NoDriver {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the search never ends")
			}
			time.Sleep(200 * time.Millisecond)
		}
		ride, err = book(m, "ann")
		if err != nil {
			t.Fatal("a second ride after the first: ", err)
		}
		holder := offered(t, m, ride.ID)
		if _, err := m.CancelByRider(ctx, ride.ID, "ann", "too long"); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Accept(ctx, ride.ID, holder); !errors.Is(err, ErrTooLate) {
			t.Fatal("accepted a cancelled ride: ", err)
		}
		if d, _ := m.Driver(ctx, "near"); d.RideID != "" {
			t.Error("the driver is not free")
		}
	})
}

func TestManyAtOnce(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, prefix string) {
		ctx := context.Background()
		m := testModule(t, db, dialect, prefix, func(c *Config) { c.OfferTime = 20 * time.Second })
		const people = 6
		for i := range people {
			work(t, m, fmt.Sprint("d", i), "tuktuk", north(float64(i*50)))
		}
		var wg sync.WaitGroup
		for i := range people {
			wg.Go(func() {
				if _, err := book(m, fmt.Sprint("r", i)); err != nil {
					t.Log("book: ", err)
				}
			})
		}
		wg.Wait()
		for range 25 {
			var again sync.WaitGroup
			for range 3 {
				again.Go(func() { _ = m.Search(ctx) })
			}
			again.Wait()
			time.Sleep(200 * time.Millisecond)
			if full, _ := m.drivers.Find(ctx, "WHERE ride_id <> ''"); len(full) == people {
				break
			}
		}
		rides, err := m.rides.Find(ctx, "")
		if err != nil || len(rides) != people {
			t.Fatal(len(rides), err)
		}
		var accepted atomic.Int64
		for _, ride := range rides {
			for i := range people {
				wg.Go(func() {
					if _, err := m.Accept(ctx, ride.ID, fmt.Sprint("d", i)); err == nil {
						accepted.Add(1)
					}
				})
			}
		}
		wg.Wait()
		rides, _ = m.rides.Find(ctx, "")
		drivers := map[string]bool{}
		for _, ride := range rides {
			if ride.Status != Accepted || drivers[ride.DriverID] {
				t.Errorf("%s driver %q used before: %v", ride.Status, ride.DriverID, drivers[ride.DriverID])
			}
			drivers[ride.DriverID] = true
		}
		if accepted.Load() != people {
			t.Error("accepted: ", accepted.Load())
		}
	})
}

func TestOSRM(t *testing.T) {
	answer := `{"code":"Ok","routes":[{"distance":1234.5,"duration":99.9,"geometry":{"coordinates":[[104.9,11.5],[104.8,11.6]]}}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/route/v1/driving/104.928200,11.556400;") {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, answer)
	}))
	defer server.Close()
	m := New(Config{Route: OSRM(server.URL + "/")})
	route, _, err := m.Plan(context.Background(), phnomPenh, north(900))
	if err != nil || route.Meters != 1234 || route.Seconds != 99 || len(route.Line) != 2 {
		t.Fatal(route, err)
	}
	answer = `{"code":"NoRoute"}`
	if _, _, err := m.Plan(context.Background(), phnomPenh, north(900)); !errors.Is(err, ErrNoRoute) {
		t.Fatal(err)
	}
	answer = "broken"
	if route, _, err := m.Plan(context.Background(), phnomPenh, north(1000)); err != nil || route.Meters < 1390 || route.Meters > 1410 {
		t.Fatal("no guess: ", route, err)
	}
}

func TestInitAndClose(t *testing.T) {
	db, err := dbconnector.Open(context.Background(), dbconnector.Config{Dialect: "sqlite", DSN: filepath.Join(t.TempDir(), "a.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if New(Config{}).Init() == nil || New(Config{DB: db.DB, Router: gin.New()}).Init() == nil {
		t.Error("starts without DB or Auth")
	}
	m := New(Config{DB: db.DB})
	if err := m.Init(); err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ride, err := book(m, "ann")
	if err != nil {
		t.Fatal(err)
	}
	work(t, m, "dara", "tuktuk", north(50))
	for range 80 {
		if offered(t, m, ride.ID) == "dara" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the loop does not find the driver")
}

func eachDatabase(t *testing.T, test func(t *testing.T, db *sql.DB, dialect, prefix string)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			prefix := fmt.Sprintf("nz_t%d_", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, table := range []string{"rides", "drivers"} {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + prefix + table); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, db.DB, name, prefix)
		})
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
