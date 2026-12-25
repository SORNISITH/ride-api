package rideapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

// mount [Private]: mounts the routes.
func (m *Module) mount() {
	c := m.config
	r := c.Router.Group(c.Prefix, c.Auth.RequireAuth())
	r.GET("/now", m.handleNow)
	r.POST("/plan", m.handlePlan)
	r.POST("", m.handleBook)
	r.GET("", m.handleHistory)
	r.GET("/:id", m.handleRide)
	r.POST("/:id/cancel", m.handleCancel)
	r.POST("/:id/rate", m.handleRate)
	r.POST("/:id/:step", m.handleStep)
	r.PUT("/driver", m.handleSaveDriver)
	r.PUT("/driver/online", m.handleOnline)
	r.PUT("/driver/position", m.handlePosition)
	if c.Admin != nil {
		admin := r.Group("/admin", c.Admin)
		admin.GET("/drivers", m.handleDrivers)
		admin.PUT("/drivers/:id", m.handleApprove)
		admin.GET("/rides", m.handleRides)
		admin.PUT("/rides/:id/cancel", m.handleAdminCancel)
	}
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	c.Header("Cache-Control", "no-store")
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(refused.Status, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("ride-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	case value == nil:
		c.Status(http.StatusNoContent)
	default:
		c.JSON(http.StatusOK, value)
	}
}

// read [Private]: returns the signed-in user and the JSON body, or answers the error.
func (m *Module) read(c *gin.Context, body any) (string, bool) {
	user, ok := m.config.Auth.CurrentUser(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"authenticated": false})
		return "", false
	}
	if body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
		if err := c.ShouldBindJSON(body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return "", false
		}
	}
	return user.ID, true
}

// view [Private]: hides what this user must not see: phones only during the ride.
func view(ride Ride, userID string) Ride {
	open := ride.Status == Accepted || ride.Status == Arrived || ride.Status == Riding
	if ride.RiderID != userID && !open {
		ride.RiderPhone = ""
	}
	if ride.DriverID != userID && !open {
		ride.DriverPhone = ""
	}
	if ride.RiderID != userID {
		ride.StarsNote = ""
	}
	return ride
}

// handleNow [Route]: GET /api/rides/now
func (m *Module) handleNow(c *gin.Context) {
	user, ok := m.read(c, nil)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	body := gin.H{"vehicles": m.config.Vehicles, "currency": m.config.Currency, "now": now(), "ride": nil, "job": nil, "driver": nil, "position": nil}
	ride, job, err := m.Current(ctx, user)
	if err != nil {
		m.answer(c, nil, err)
		return
	}
	if ride != nil {
		body["ride"] = view(*ride, user)
		if ride.DriverID != "" {
			if driver, err := m.Driver(ctx, ride.DriverID); err == nil && driver.SeenAt > 0 {
				body["position"] = Point{driver.Lat, driver.Lng}
			}
		}
	}
	if job != nil {
		body["job"] = view(*job, user)
	}
	driver, err := m.Driver(ctx, user)
	if err == nil {
		body["driver"] = driver
	} else if errors.Is(err, ErrNotFound) {
		err = nil
	}
	m.answer(c, body, err)
}

// handlePlan [Route]: POST /api/rides/plan
func (m *Module) handlePlan(c *gin.Context) {
	var body struct{ From, To Point }
	if _, ok := m.read(c, &body); ok {
		route, prices, err := m.Plan(c.Request.Context(), body.From, body.To)
		m.answer(c, gin.H{"route": route, "prices": prices, "currency": m.config.Currency}, err)
	}
}

// handleBook [Route]: POST /api/rides
func (m *Module) handleBook(c *gin.Context) {
	var ride Ride
	if user, ok := m.read(c, &ride); ok {
		ride.RiderID = user
		ride, err := m.Book(c.Request.Context(), ride)
		m.answer(c, view(ride, user), err)
	}
}

// handleHistory [Route]: GET /api/rides?before=
func (m *Module) handleHistory(c *gin.Context) {
	if user, ok := m.read(c, nil); ok {
		before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
		rides, err := m.History(c.Request.Context(), user, before, 30)
		for i := range rides {
			rides[i] = view(rides[i], user)
		}
		m.answer(c, rides, err)
	}
}

// handleRide [Route]: GET /api/rides/:id
func (m *Module) handleRide(c *gin.Context) {
	if user, ok := m.read(c, nil); ok {
		ride, err := m.Get(c.Request.Context(), c.Param("id"))
		if err == nil && ride.RiderID != user && ride.DriverID != user {
			err = ErrNotFound
		}
		m.answer(c, view(ride, user), err)
	}
}

// handleCancel [Route]: POST /api/rides/:id/cancel
func (m *Module) handleCancel(c *gin.Context) {
	var body struct{ Reason string }
	user, ok := m.read(c, &body)
	if !ok {
		return
	}
	ctx, id := c.Request.Context(), c.Param("id")
	ride, err := m.Get(ctx, id)
	switch {
	case err != nil:
	case ride.RiderID == user:
		ride, err = m.CancelByRider(ctx, id, user, body.Reason)
	case ride.DriverID == user:
		_, err = m.CancelByDriver(ctx, id, user)
		m.answer(c, nil, err)
		return
	default:
		err = ErrNotFound
	}
	m.answer(c, view(ride, user), err)
}

// handleRate [Route]: POST /api/rides/:id/rate
func (m *Module) handleRate(c *gin.Context) {
	var body struct {
		Stars int64
		Note  string
	}
	if user, ok := m.read(c, &body); ok {
		m.answer(c, nil, m.Rate(c.Request.Context(), c.Param("id"), user, body.Stars, body.Note))
	}
}

// handleStep [Route]: POST /api/rides/:id/accept  decline  arrive  start  finish
func (m *Module) handleStep(c *gin.Context) {
	user, ok := m.read(c, nil)
	if !ok {
		return
	}
	ctx, id := c.Request.Context(), c.Param("id")
	var ride Ride
	var err error
	switch c.Param("step") {
	case "accept":
		ride, err = m.Accept(ctx, id, user)
	case "decline":
		m.answer(c, nil, m.Decline(ctx, id, user))
		return
	case "arrive":
		ride, err = m.Arrive(ctx, id, user)
	case "start":
		ride, err = m.Start(ctx, id, user)
	case "finish":
		ride, err = m.Finish(ctx, id, user)
	default:
		err = ErrNotFound
	}
	m.answer(c, view(ride, user), err)
}

// handleSaveDriver [Route]: PUT /api/rides/driver
func (m *Module) handleSaveDriver(c *gin.Context) {
	var driver Driver
	if user, ok := m.read(c, &driver); ok {
		driver.ID = user
		driver, err := m.SaveDriver(c.Request.Context(), driver)
		m.answer(c, driver, err)
	}
}

// handleOnline [Route]: PUT /api/rides/driver/online
func (m *Module) handleOnline(c *gin.Context) {
	var body struct{ Online bool }
	if user, ok := m.read(c, &body); ok {
		driver, err := m.SetOnline(c.Request.Context(), user, body.Online)
		m.answer(c, driver, err)
	}
}

// handlePosition [Route]: PUT /api/rides/driver/position
func (m *Module) handlePosition(c *gin.Context) {
	var at Point
	if user, ok := m.read(c, &at); ok {
		m.answer(c, nil, m.Position(c.Request.Context(), user, at))
	}
}

// handleDrivers [Route]: GET /api/rides/admin/drivers?page=1
func (m *Module) handleDrivers(c *gin.Context) {
	page, _ := strconv.Atoi(c.Query("page"))
	drivers, err := m.Drivers(c.Request.Context(), page)
	m.answer(c, drivers, err)
}

// handleApprove [Route]: PUT /api/rides/admin/drivers/:id
func (m *Module) handleApprove(c *gin.Context) {
	var body struct{ Approved bool }
	if _, ok := m.read(c, &body); ok {
		driver, err := m.Approve(c.Request.Context(), c.Param("id"), body.Approved)
		m.answer(c, driver, err)
	}
}

// handleRides [Route]: GET /api/rides/admin/rides?user=&before=
func (m *Module) handleRides(c *gin.Context) {
	before, _ := strconv.ParseInt(c.Query("before"), 10, 64)
	rides, err := m.History(c.Request.Context(), c.Query("user"), before, 50)
	m.answer(c, rides, err)
}

// handleAdminCancel [Route]: PUT /api/rides/admin/rides/:id/cancel
func (m *Module) handleAdminCancel(c *gin.Context) {
	var body struct{ Reason string }
	if _, ok := m.read(c, &body); ok {
		ride, err := m.CancelByAdmin(c.Request.Context(), c.Param("id"), body.Reason)
		m.answer(c, ride, err)
	}
}
