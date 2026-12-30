# ride-api: Book rides like in a taxi app

**[Example](https://sornisith.github.io/example/ride-api)**

A rider books a tuk tuk, the nearest free driver gets the offer, and the rider sees the vehicle on the map. Two drivers can never get the same ride. Works with SQLite, PostgreSQL and MySQL.

## Configuration

```go
live := liveapi.New(liveapi.Config{Router: r, Auth: auth})
err := live.Init()

rides := rideapi.New(rideapi.Config{
	Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Live: live, Admin: perms.Require("rides", "manage"),
	UI: rideui.New(rideui.Config{Live: "/api/live"}), // pages on /ride
})
err = rides.Init()
defer rides.Close()
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `TablePrefix` | `string` | `"nz_ride_"` |
| `Prefix` | `string` | `"/api/rides"` |
| `Vehicles` | `[]Vehicle` | `rideapi.DefaultVehicles()`, example prices |
| `Currency` | `string` | `"KHR"`; `"USD"` is in cents |
| `Round` | `int64` | `100`, prices are rounded up to it |
| `Route` | `func(ctx, from, to Point) (Route, error)` | `rideapi.Straight`, a guess |
| `Radius` | `float64` | `5000` meters to the driver |
| `MaxMeters` | `int64` | `100000` |
| `OfferTime` | `time.Duration` | `15s` for one driver |
| `SearchTime` | `time.Duration` | `3m`, then `no_driver` |
| `SeenTime` | `time.Duration` | `1m`, older positions get no offer |
| `Live` | `Live` | none = pages ask again every 4 seconds |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `Check` | `func(ride *Ride) error` | none; the error is shown to the rider |
| `OnChange` | `func(ctx, ride Ride)` | none; after each status |
| `UI` | `Frontend` | none = no pages |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
rideapi.Config{
	Route: rideapi.OSRM("http://127.0.0.1:5000"), // real roads from your own OSRM server
	Vehicles: []rideapi.Vehicle{{ID: "tuktuk", Name: "Tuk tuk", Seats: 3, Base: 3000, FirstMeters: 1000, PerKM: 1500}},
	OnChange: func(ctx context.Context, ride rideapi.Ride) {
		if ride.Status == rideapi.Done { /* save your commission */ }
	},
}
authapi.Config{OnDelete: func(ctx context.Context, user authapi.User) error { return rides.DeleteUser(ctx, user.ID) }}
```

## API

- `rideapi.New(config Config) *Module`, `(m *Module) Init() error`, `Close()`
- `Plan(ctx, from, to Point) (Route, map[string]int64, error)`, `Book(ctx, Ride) (Ride, error)`
- `Get(ctx, id)`, `Current(ctx, userID) (asRider, asDriver *Ride, err error)`, `History(ctx, userID, before, limit)`
- `Accept` `Arrive` `Start` `Finish` `(ctx, rideID, driverID) (Ride, error)`, `Decline(ctx, rideID, driverID) error`
- `CancelByRider(ctx, rideID, riderID, reason)`, `CancelByDriver(ctx, rideID, driverID)`, `CancelByAdmin(ctx, rideID, reason)`, `Rate(ctx, rideID, riderID, stars, note)`
- `SaveDriver(ctx, Driver)`, `Approve(ctx, userID, approved)`, `SetOnline(ctx, userID, online)`, `Position(ctx, userID, Point)`, `Driver(ctx, userID)`, `Drivers(ctx, page)`
- `DeleteUser(ctx, userID) error`, `rideapi.OSRM(server)`, `rideapi.ErrNotFound`, `rideapi.ErrTooLate`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/rides/now` | own open ride, own job as driver, vehicles |
| `POST` | `/api/rides/plan` `{"from": {"lat": 0, "lng": 0}, "to": {}}` | way and price of each vehicle |
| `POST` | `/api/rides` `{"vehicle": "tuktuk", "price": 3000, ...}` | ride; `409` other price or open ride |
| `GET` | `/api/rides?before=` `/api/rides/:id` | own rides |
| `POST` | `/api/rides/:id/cancel` `/:id/rate` | ride / `204` |
| `PUT` | `/api/rides/driver` `/driver/online` `/driver/position` | driver / driver / `204` |
| `POST` | `/api/rides/:id/accept` `decline` `arrive` `start` `finish` | ride; `409` too late |
| `GET` | `/api/rides/admin/drivers?page=` `/admin/rides?user=&before=` | for the owner |
| `PUT` | `/api/rides/admin/drivers/:id` `{"approved": true}` `/admin/rides/:id/cancel` | driver / ride |

## Status of a ride

| Status | Next |
| --- | --- |
| `searching` | `accepted` `cancelled` `no_driver` |
| `accepted` | `arrived` `cancelled`, or `searching` when the driver cancels |
| `arrived` | `riding` `cancelled`, or `searching` when the driver cancels |
| `riding` | `done` |

Live events to `user:ID`: `ride` (load `/now` again), `position` `{"lat": 0, "lng": 0}`.

## Limits

- Cash only: connect a payment in `OnChange`.
- The prices are examples, and `Straight` guesses the way: use your own OSRM server for real roads. The public OSRM demo server is not for apps.
- Phone numbers are visible only during a ride.
- A driver can send a wrong position; approve only people you know.
- A ride app can need a license, in Cambodia from the Ministry of Public Works and Transport. Ask before you start.
