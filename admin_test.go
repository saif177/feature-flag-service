package flags

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminPageServed(t *testing.T) {
	h := NewServer(NewEnvironments())
	for _, path := range []string{"/admin", "/admin/"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s: content type %q", path, ct)
		}
		if !strings.Contains(rec.Body.String(), "/v1/envs/") {
			t.Errorf("%s: page does not reference the API", path)
		}
		if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: missing security headers", path)
		}
	}
}

func TestAdminPageNotWritable(t *testing.T) {
	h := NewServer(NewEnvironments())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /admin = %d, want 405", rec.Code)
	}
}

func TestAdminPageBypassesAuthButAPIDoesNot(t *testing.T) {
	h := authedServer(t)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET /admin without key = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/envs/dev/flags", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("API without key = %d, want 401", rec.Code)
	}

	// A path that merely starts with /admin must not skip auth.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/../v1/envs/dev/flags", nil))
	if rec.Code == http.StatusOK {
		t.Errorf("traversal-style path served without key")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/adminx", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/adminx without key = %d, want 401", rec.Code)
	}
}
