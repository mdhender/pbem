package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func get(t *testing.T, s *server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

var hrefPattern = regexp.MustCompile(`href="([^"]*)"`)

// TestPages renders every page and follows every link it contains, so a
// template that names a missing page or a route that is not registered fails.
func TestPages(t *testing.T) {
	s, err := newServer()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pages {
		t.Run(p.Name, func(t *testing.T) {
			rec := get(t, s, p.Path)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status %d", p.Path, rec.Code)
			}
			body := rec.Body.String()
			if want := "<h1>" + p.Title + "</h1>"; !strings.Contains(body, want) {
				t.Errorf("GET %s: body does not contain %q", p.Path, want)
			}
			for _, m := range hrefPattern.FindAllStringSubmatch(body, -1) {
				if code := get(t, s, m[1]).Code; code != http.StatusOK {
					t.Errorf("GET %s: link to %s returned status %d", p.Path, m[1], code)
				}
			}
		})
	}
}

func TestUnknownPath(t *testing.T) {
	s, err := newServer()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/nope", "/login/extra", "/login.html", "/static/nope.css"} {
		rec := get(t, s, path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want %d", path, rec.Code, http.StatusNotFound)
		}
	}
	if body := get(t, s, "/nope").Body.String(); !strings.Contains(body, "<h1>Page not found</h1>") {
		t.Error("GET /nope: body is not the mockup's not-found page")
	}
}

func TestFormPost(t *testing.T) {
	s, err := newServer()
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/login", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /login: status %d, want %d", rec.Code, http.StatusSeeOther)
	}
	loc := rec.Header().Get("Location")
	if loc != "/login?notice=saved" {
		t.Fatalf("POST /login: Location %q", loc)
	}
	if body := get(t, s, loc).Body.String(); !strings.Contains(body, savedNotice) {
		t.Errorf("GET %s: body does not contain the saved notice", loc)
	}
}
