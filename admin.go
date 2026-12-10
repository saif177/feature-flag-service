package flags

import (
	_ "embed"
	"net/http"
)

//go:embed admin.html
var adminHTML []byte

// adminPath is where the dashboard is served.
const adminPath = "/admin"

// isAdminPage reports whether r is a request for the static dashboard shell.
func isAdminPage(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(r.URL.Path == adminPath || r.URL.Path == adminPath+"/")
}

// adminPage serves the single-page admin dashboard. The page itself contains
// no flag data: it talks to the JSON API from the browser, sending the API key
// the operator types in, so it is exempt from API key auth while every data
// request it makes is not.
func (s *Server) adminPage(w http.ResponseWriter, _ *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	_, _ = w.Write(adminHTML)
}
