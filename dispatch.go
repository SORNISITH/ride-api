package rideapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
)

// newID [Private]: returns a random ID.
func newID() string { return strings.ToLower(rand.Text()) }

// Search [Public]: offers waiting rides to the next driver; Init calls it every second, several servers can do it.
func (m *Module) Search(ctx context.Context) error {
	waiting, err := m.rides.Find(ctx, "WHERE status = ? AND offer_until <= ? ORDER BY offer_until LIMIT 200", Searching, now())
	if err != nil {
		return err
	}
	for _, ride := range waiting {
		err = errors.Join(err, m.next(ctx, ride))
	}
	return err
}

// next [Private]: takes the ride back from the last driver and offers it to the nearest free one.
func (m *Module) next(ctx context.Context, ride Ride) error {
	before, at := ride, now()
	mine := false
	err := dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		rides, drivers := m.rides.In(tx), m.drivers.In(tx)
		// Writing first locks the ride: another server or an accept at the same moment wins or loses here.
		ride.OfferedTo, ride.OfferUntil = "", at+3000
		if ride.OfferUntil == before.OfferUntil {
			ride.OfferUntil++
		}
		n, err := rides.Exec(ctx, "UPDATE {t} SET offered_to = '', offer_until = ? WHERE id = ? AND status = ? AND offered_to = ? AND offer_until = ?",
			ride.OfferUntil, ride.ID, Searching, before.OfferedTo, before.OfferUntil)
		if err != nil || n == 0 {
			return err
		}
		mine = true
		if err := m.release(ctx, drivers, ride.ID); err != nil {
			return err
		}
		if at >= ride.SearchUntil {
			ride.Status, ride.Active, ride.EndedAt = NoDriver, ride.ID, at
			_, err := rides.Exec(ctx, "UPDATE {t} SET status = ?, active = id, ended_at = ? WHERE id = ?", NoDriver, at, ride.ID)
			return err
		}
		driver, err := m.nearest(ctx, drivers, ride)
		if err != nil || driver == "" {
			return err
		}
		ride.OfferedTo, ride.OfferUntil, ride.Tried = driver, at+m.config.OfferTime.Milliseconds(), ride.Tried+driver+"\n"
		_, err = rides.Exec(ctx, "UPDATE {t} SET offered_to = ?, offer_until = ?, tried = ? WHERE id = ?", ride.OfferedTo, ride.OfferUntil, ride.Tried, ride.ID)
		return err
	})
	if err != nil || !mine {
		return err
	}
	switch {
	case ride.Status == NoDriver:
		m.changed(ctx, ride, before.OfferedTo)
	default:
		m.tell(before.OfferedTo, "ride", map[string]string{"id": ride.ID})
		m.tell(ride.OfferedTo, "ride", map[string]string{"id": ride.ID})
	}
	return nil
}

// nearest [Private]: reserves the nearest free driver, "" when there is none.
func (m *Module) nearest(ctx context.Context, drivers dbtable.Table[Driver], ride Ride) (string, error) {
	const degree = 111_320 // meters
	wide := math.Max(math.Cos(ride.FromLat*math.Pi/180), 0.01)
	up := m.config.Radius / degree
	tried := append(strings.Fields(ride.Tried), ride.RiderID)
	args := []any{true, true, ride.Vehicle, now() - m.config.SeenTime.Milliseconds(), ride.FromLat - up, ride.FromLat + up, ride.FromLng - up/wide, ride.FromLng + up/wide}
	for _, id := range tried {
		args = append(args, id)
	}
	args = append(args, ride.FromLat, ride.FromLat, ride.FromLng, ride.FromLng, wide*wide)
	near, err := drivers.Find(ctx, "WHERE online = ? AND approved = ? AND ride_id = '' AND vehicle = ? AND seen_at >= ? AND lat BETWEEN ? AND ? AND lng BETWEEN ? AND ? AND user_id NOT IN (?"+strings.Repeat(", ?", len(tried)-1)+
		") ORDER BY (lat - ?) * (lat - ?) + (lng - ?) * (lng - ?) * ? LIMIT 10", args...)
	if err != nil {
		return "", err
	}
	from := Point{ride.FromLat, ride.FromLng}
	for _, driver := range near {
		if from.Meters(Point{driver.Lat, driver.Lng}) > m.config.Radius {
			break
		}
		n, err := drivers.Exec(ctx, "UPDATE {t} SET ride_id = ? WHERE user_id = ? AND ride_id = '' AND online = ?", ride.ID, driver.ID, true)
		if err != nil || n == 1 {
			return driver.ID, err
		}
	}
	return "", nil
}

// release [Private]: makes the driver of the ride free.
func (m *Module) release(ctx context.Context, drivers dbtable.Table[Driver], rideID string) error {
	_, err := drivers.Exec(ctx, "UPDATE {t} SET ride_id = '' WHERE ride_id = ?", rideID)
	return err
}

// Accept [Public]: gives the ride to the driver who has the offer now.
func (m *Module) Accept(ctx context.Context, rideID, driverID string) (Ride, error) {
	driver, err := m.Driver(ctx, driverID)
	if err != nil {
		return Ride{}, err
	}
	if !driver.Approved {
		return Ride{}, errNotApproved
	}
	at := now()
	return m.move(ctx, rideID, false, "status = ?, driver_id = ?, driver_name = ?, driver_phone = ?, plate = ?, offered_to = '', accepted_at = ?",
		[]any{Accepted, driver.ID, driver.Name, driver.Phone, driver.Plate, at}, "status = ? AND offered_to = ? AND offer_until > ?", Searching, driver.ID, at)
}

// Decline [Public]: gives the offer to the next driver.
func (m *Module) Decline(ctx context.Context, rideID, driverID string) error {
	ride, err := m.Get(ctx, rideID)
	if err != nil {
		return err
	}
	if ride.Status != Searching || ride.OfferedTo != driverID {
		return ErrTooLate
	}
	return m.next(ctx, ride)
}

// Arrive [Public]: the driver is at the first place.
func (m *Module) Arrive(ctx context.Context, rideID, driverID string) (Ride, error) {
	return m.move(ctx, rideID, false, "status = ?", []any{Arrived}, "status = ? AND driver_id = ?", Accepted, driverID)
}

// Start [Public]: the rider is in the vehicle.
func (m *Module) Start(ctx context.Context, rideID, driverID string) (Ride, error) {
	return m.move(ctx, rideID, false, "status = ?, started_at = ?", []any{Riding, now()}, "status = ? AND driver_id = ?", Arrived, driverID)
}

// Finish [Public]: the trip is over and the driver is free again.
func (m *Module) Finish(ctx context.Context, rideID, driverID string) (Ride, error) {
	return m.move(ctx, rideID, true, "status = ?, active = id, ended_at = ?", []any{Done, now()}, "status = ? AND driver_id = ?", Riding, driverID)
}

// CancelByRider [Public]: ends the ride before it starts.
func (m *Module) CancelByRider(ctx context.Context, rideID, riderID, reason string) (Ride, error) {
	return m.cancel(ctx, rideID, reason, "rider", "rider_id = ? AND status IN (?, ?, ?)", riderID, Searching, Accepted, Arrived)
}

// CancelByAdmin [Public]: ends any open ride.
func (m *Module) CancelByAdmin(ctx context.Context, rideID, reason string) (Ride, error) {
	return m.cancel(ctx, rideID, reason, "admin", "status IN (?, ?, ?, ?)", Searching, Accepted, Arrived, Riding)
}

// cancel [Private]: ends the ride when the condition is true.
func (m *Module) cancel(ctx context.Context, rideID, reason, by, where string, args ...any) (Ride, error) {
	if err := clean("reason", &reason, 200, false); err != nil {
		return Ride{}, err
	}
	return m.move(ctx, rideID, true, "status = ?, active = id, cancelled_by = ?, reason = ?, ended_at = ?", []any{Cancelled, by, reason, now()}, where, args...)
}

// CancelByDriver [Public]: the driver cannot come, the ride looks for another driver.
func (m *Module) CancelByDriver(ctx context.Context, rideID, driverID string) (Ride, error) {
	at := now()
	ride, err := m.move(ctx, rideID, true, "status = ?, driver_id = '', driver_name = '', driver_phone = '', plate = '', accepted_at = 0, offer_until = ?, search_until = ?",
		[]any{Searching, at, at + m.config.SearchTime.Milliseconds()}, "driver_id = ? AND status IN (?, ?)", driverID, Accepted, Arrived)
	if err != nil {
		return ride, err
	}
	m.tell(driverID, "ride", map[string]string{"id": rideID})
	return ride, m.next(ctx, ride)
}

// move [Private]: changes the ride only when the condition is still true, else ErrTooLate.
func (m *Module) move(ctx context.Context, rideID string, free bool, set string, values []any, where string, args ...any) (Ride, error) {
	var ride Ride
	offered := ""
	err := dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		rides := m.rides.In(tx)
		n, err := rides.Exec(ctx, "UPDATE {t} SET "+set+" WHERE id = ? AND "+where, slices.Concat(values, []any{rideID}, args)...)
		if err != nil {
			return err
		}
		if ride, err = one(rides.Find(ctx, "WHERE id = ?", rideID)); err != nil {
			return err
		}
		if n == 0 {
			return ErrTooLate
		}
		if offered = ride.OfferedTo; free {
			if ride.OfferedTo != "" {
				ride.OfferedTo = ""
				if _, err := rides.Exec(ctx, "UPDATE {t} SET offered_to = '' WHERE id = ?", rideID); err != nil {
					return err
				}
			}
			return m.release(ctx, m.drivers.In(tx), rideID)
		}
		return nil
	})
	if err != nil {
		return Ride{}, err
	}
	m.changed(ctx, ride, offered)
	return ride, nil
}

// Rate [Public]: saves 1 to 5 stars of the rider, once.
func (m *Module) Rate(ctx context.Context, rideID, riderID string, stars int64, note string) error {
	if stars < 1 || stars > 5 {
		return &Error{http.StatusBadRequest, "1 to 5 stars"}
	}
	if err := clean("note", &note, 500, false); err != nil {
		return err
	}
	return dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		n, err := m.rides.In(tx).Exec(ctx, "UPDATE {t} SET stars = ?, stars_note = ? WHERE id = ? AND rider_id = ? AND status = ? AND stars = 0", stars, note, rideID, riderID, Done)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrTooLate
		}
		ride, err := one(m.rides.In(tx).Find(ctx, "WHERE id = ?", rideID))
		if err != nil {
			return err
		}
		_, err = m.drivers.In(tx).Exec(ctx, "UPDATE {t} SET stars_sum = stars_sum + ?, ratings = ratings + 1 WHERE user_id = ?", stars, ride.DriverID)
		return err
	})
}

// SaveDriver [Public]: saves name, phone, vehicle and plate; another vehicle or plate needs a new approval.
func (m *Module) SaveDriver(ctx context.Context, driver Driver) (Driver, error) {
	if driver.ID == "" {
		return driver, errors.New("ride-api: the ID of the driver is required")
	}
	if err := errors.Join(clean("name", &driver.Name, 100, true), clean("phone", &driver.Phone, 30, true), clean("plate", &driver.Plate, 30, true)); err != nil {
		return driver, err
	}
	if !slices.ContainsFunc(m.config.Vehicles, func(v Vehicle) bool { return v.ID == driver.Vehicle }) {
		return driver, &Error{http.StatusBadRequest, "unknown vehicle"}
	}
	old, err := m.Driver(ctx, driver.ID)
	if errors.Is(err, ErrNotFound) {
		driver = Driver{ID: driver.ID, Name: driver.Name, Phone: driver.Phone, Vehicle: driver.Vehicle, Plate: driver.Plate, CreatedAt: now()}
		return driver, m.drivers.Insert(ctx, driver)
	}
	if err != nil {
		return driver, err
	}
	if old.RideID != "" {
		return old, &Error{http.StatusConflict, "finish your ride first"}
	}
	same := old.Vehicle == driver.Vehicle && old.Plate == driver.Plate
	if _, err := m.drivers.Exec(ctx, "UPDATE {t} SET name = ?, phone = ?, vehicle = ?, plate = ?, approved = ?, online = ? WHERE user_id = ? AND ride_id = ''",
		driver.Name, driver.Phone, driver.Vehicle, driver.Plate, old.Approved && same, old.Online && same, driver.ID); err != nil {
		return old, err
	}
	return m.Driver(ctx, driver.ID)
}

// Approve [Public]: lets a driver work, or stops it; an open ride continues.
func (m *Module) Approve(ctx context.Context, userID string, approved bool) (Driver, error) {
	if _, err := m.drivers.Exec(ctx, "UPDATE {t} SET approved = ?, online = ? WHERE user_id = ?", approved, false, userID); err != nil {
		return Driver{}, err
	}
	m.tell(userID, "ride", map[string]string{})
	return m.Driver(ctx, userID)
}

// Drivers [Public]: returns drivers, not approved ones first; page starts at 1.
func (m *Module) Drivers(ctx context.Context, page int) ([]Driver, error) {
	page = min(max(page, 1), 1_000_000)
	return m.drivers.Find(ctx, "ORDER BY approved, created_at DESC, user_id LIMIT 50 OFFSET ?", (page-1)*50)
}

// SetOnline [Public]: starts or stops the work of a driver.
func (m *Module) SetOnline(ctx context.Context, userID string, online bool) (Driver, error) {
	driver, err := m.Driver(ctx, userID)
	if err != nil {
		return driver, err
	}
	if online && !driver.Approved {
		return driver, errNotApproved
	}
	if !online && driver.RideID != "" {
		if err := m.Decline(ctx, driver.RideID, userID); errors.Is(err, ErrTooLate) {
			return driver, &Error{http.StatusConflict, "finish your ride first"}
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return driver, err
		}
	}
	if _, err := m.drivers.Exec(ctx, "UPDATE {t} SET online = ? WHERE user_id = ? AND approved = ?", online, userID, true); err != nil {
		return driver, err
	}
	return m.Driver(ctx, userID)
}

// Position [Public]: saves where the driver is and shows it to the rider.
func (m *Module) Position(ctx context.Context, userID string, at Point) error {
	if !at.valid() {
		return &Error{http.StatusBadRequest, "wrong position"}
	}
	if _, err := m.drivers.Exec(ctx, "UPDATE {t} SET lat = ?, lng = ?, seen_at = ? WHERE user_id = ? AND (online = ? OR ride_id <> '')", at.Lat, at.Lng, now(), userID, true); err != nil {
		return err
	}
	if m.config.Live == nil {
		return nil
	}
	rides, err := m.rides.Find(ctx, "WHERE driver_id = ? AND status IN (?, ?, ?)", userID, Accepted, Arrived, Riding)
	if err != nil {
		return err
	}
	for _, ride := range rides {
		m.tell(ride.RiderID, "position", at)
	}
	return nil
}

// DeleteUser [Public]: deletes the driver and the personal data in rides, for authapi.Config{OnDelete}; prices stay.
func (m *Module) DeleteUser(ctx context.Context, userID string) error {
	asRider, asDriver, err := m.Current(ctx, userID)
	if err != nil {
		return err
	}
	if asRider != nil || asDriver != nil {
		return authapi.DeleteRefused("Finish your ride first.")
	}
	return dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		if n, err := m.drivers.In(tx).Exec(ctx, "DELETE FROM {t} WHERE user_id = ? AND ride_id = ''", userID); err != nil {
			return err
		} else if n == 0 {
			if _, err := one(m.drivers.In(tx).Find(ctx, "WHERE user_id = ?", userID)); !errors.Is(err, ErrNotFound) {
				return errors.Join(err, ErrTooLate)
			}
		}
		_, first := m.rides.In(tx).Exec(ctx, "UPDATE {t} SET rider_id = '', rider_name = '', rider_phone = '', from_lat = 0, from_lng = 0, from_text = '', to_lat = 0, to_lng = 0, to_text = '', note = '', stars_note = '', reason = '' WHERE rider_id = ?", userID)
		_, second := m.rides.In(tx).Exec(ctx, "UPDATE {t} SET driver_id = '', driver_name = '', driver_phone = '', plate = '' WHERE driver_id = ?", userID)
		return errors.Join(first, second)
	})
}
