// Demo of ride-api: go run ./example, then open http://127.0.0.1:8136
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"log"
	"net/http"

	authapi "github.com/SORNISITH/auth-api"
	rideapi "github.com/SORNISITH/ride-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// demoAuth [Private]: everyone is the user "demo", never use it in a real app.
type demoAuth struct{}

func (demoAuth) CurrentUser(*gin.Context) (authapi.User, bool) {
	return authapi.User{ID: "demo", Email: "demo@example.com", Username: "Dara"}, true
}
func (demoAuth) InjectUser() gin.HandlerFunc  { return func(*gin.Context) {} }
func (demoAuth) RequireAuth() gin.HandlerFunc { return func(*gin.Context) {} }

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	r := gin.New()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())
	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme}); err != nil {
			log.Print(err)
		}
	})

	rides := rideapi.New(rideapi.Config{
		Router: r, Auth: demoAuth{}, DB: db, Dialect: "sqlite",
		Admin: func(*gin.Context) {},
	})
	check(rides.Init())
	ctx := context.Background()
	_, err = rides.SaveDriver(ctx, rideapi.Driver{ID: "driver1", Name: "Sophea", Phone: "012 345 678", Vehicle: "tuktuk", Plate: "PP-1234", Approved: true})
	check(err)
	_, err = rides.Approve(ctx, "driver1", true)
	check(err)
	_, err = rides.SetOnline(ctx, "driver1", true)
	check(err)
	check(rides.Position(ctx, "driver1", rideapi.Point{Lat: 11.5564, Lng: 104.9282}))
	check(r.Run("127.0.0.1:8136"))
}
