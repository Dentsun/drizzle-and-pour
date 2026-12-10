package web

import (
	"net/http"
	"time"
	_ "time/tzdata" // the container ships no zoneinfo, so a zone name must resolve from the binary
)

// zoneCookie is where static/tz.js leaves the browser's IANA time zone name.
const zoneCookie = "tz"

// viewerZone is the time zone the browser reported, or UTC when it reported none or a name that is not a zone. The cookie
// is browser input: LoadLocation refuses a name that is not a plain zone name.
func viewerZone(r *http.Request) *time.Location {
	if c, err := r.Cookie(zoneCookie); err == nil && c.Value != "Local" {
		if loc, err := time.LoadLocation(c.Value); err == nil {
			return loc
		}
	}
	return time.UTC
}

// nowFor is the clock in the viewer's zone, which is what formats every time and day label on the page.
func (s *server) nowFor(r *http.Request) time.Time { return s.now().In(viewerZone(r)) }
