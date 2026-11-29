// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/store"
	"github.com/mdhender/pbem/internal/turns"
	"zombiezen.com/go/sqlite"
)

// outbox is a Mailer that keeps what it is asked to send.
type outbox struct {
	mu   sync.Mutex
	sent []mail.Message
	err  error
}

func (o *outbox) Send(_ context.Context, msg mail.Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return o.err
	}
	o.sent = append(o.sent, msg)
	return nil
}

var tokenInLink = regexp.MustCompile(`token=([A-Z0-9]+)`)

func tokenOf(t *testing.T, text string) string {
	t.Helper()
	m := tokenInLink.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no token in %q", text)
	}
	return m[1]
}

type site struct {
	t        *testing.T
	url      string
	auth     *auth.Service
	mail     *outbox
	srv      *server
	filesDir string
}

func newSite(t *testing.T) *site {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	box := &outbox{}
	svc := auth.New(db, box, "https://pbem.example.com")
	filesDir := filepath.Join(dir, "files")
	srv, err := newServer(options{
		db:          db,
		auth:        svc,
		adminSvc:    admin.New(db),
		memberSvc:   membership.New(db, box, "https://pbem.example.com"),
		turnSvc:     turns.New(db),
		fileSvc:     files.New(db, filesDir),
		version:     "test",
		mailEnabled: true,
		emailInfo: emailInfo{
			Enabled: true,
			Domain:  "mg.example.com",
			From:    "noreply@mg.example.com",
		},
		publicURL: "https://pbem.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.background = func(fn func()) { fn() }
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &site{t: t, url: ts.URL, auth: svc, mail: box, srv: srv, filesDir: filesDir}
}

// invite creates a site invitation and returns its token.
func (s *site) invite(email string, admin bool) string {
	s.t.Helper()
	in := auth.NewSiteInvitation{Email: email}
	if admin {
		in.SiteRole = auth.RoleAdministrator
	}
	link, err := s.auth.CreateSiteInvitation(s.t.Context(), in)
	if err != nil {
		s.t.Fatal(err)
	}
	return tokenOf(s.t, link)
}

// browser is an HTTP client with its own cookies, like one browser profile.
type browser struct {
	*site
	client *http.Client
}

func (s *site) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{site: s, client: &http.Client{Jar: jar}}
}

// page is a response after redirects have been followed.
type page struct {
	status int
	path   string // the final URL's path and query
	body   string
	header http.Header
}

func (b *browser) do(req *http.Request) page {
	b.t.Helper()
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return page{status: resp.StatusCode, path: resp.Request.URL.RequestURI(), body: string(body), header: resp.Header}
}

func (b *browser) get(path string) page {
	b.t.Helper()
	req, _ := http.NewRequestWithContext(b.t.Context(), http.MethodGet, b.url+path, nil)
	return b.do(req)
}

// post submits a form given as alternating names and values.
func (b *browser) post(path string, pairs ...string) page {
	b.t.Helper()
	form := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		form.Set(pairs[i], pairs[i+1])
	}
	req, _ := http.NewRequestWithContext(b.t.Context(), http.MethodPost, b.url+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

type uploadFile struct {
	name string
	data string
}

func (b *browser) postFiles(path string, fields map[string]string, fileField string, list []uploadFile) page {
	b.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			b.t.Fatal(err)
		}
	}
	for _, f := range list {
		part, err := mw.CreateFormFile(fileField, f.name)
		if err != nil {
			b.t.Fatal(err)
		}
		if _, err := io.WriteString(part, f.data); err != nil {
			b.t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		b.t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(b.t.Context(), http.MethodPost, b.url+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return b.do(req)
}

// want checks a page's status, final path, and that its body has each text.
func (p page) want(t *testing.T, status int, path string, texts ...string) {
	t.Helper()
	if p.status != status || p.path != path {
		t.Errorf("got %d at %s, want %d at %s", p.status, p.path, status, path)
	}
	for _, text := range texts {
		if !strings.Contains(p.body, text) {
			t.Errorf("%s: body does not contain %q", p.path, text)
		}
	}
}

// signUp accepts a fresh invitation and returns the signed-in browser.
func (s *site) signUp(email, name, password string, admin bool) *browser {
	s.t.Helper()
	b := s.browser()
	b.post("/invitations/accept", "token", s.invite(email, admin),
		"display_name", name, "password", password, "confirm", password).
		want(s.t, http.StatusOK, "/dashboard?notice=invitation-accepted", "Invitation accepted.")
	return b
}

func TestSignedOut(t *testing.T) {
	b := newSite(t).browser()

	b.get("/").want(t, http.StatusOK, "/login", "Welcome back", "Accounts are by invitation only.")
	b.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard", `name="next" value="/dashboard"`)
	b.get("/admin/invitations").want(t, http.StatusOK, "/login?next=%2Fadmin%2Finvitations")
	b.post("/account", "display_name", "x").want(t, http.StatusOK, "/login")
	b.get("/nope").want(t, http.StatusNotFound, "/nope", "Resource unavailable")
	b.get("/password/new?token=NOPE").want(t, http.StatusGone, "/password/new?token=NOPE", "no longer valid")
	b.get("/invitations/accept?token=NOPE").want(t, http.StatusGone, "/invitations/accept?token=NOPE", "no longer valid")
	b.get("/static/style.css").want(t, http.StatusOK, "/static/style.css", "box-sizing")

	p := b.get("/healthz")
	p.want(t, http.StatusOK, "/healthz", "ok test")
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'",
		"Referrer-Policy":         "no-referrer",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Cache-Control":           "no-store",
	} {
		if got := p.header.Get(name); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestInvitationSignInSignOut(t *testing.T) {
	s := newSite(t)
	b := s.browser()
	token := s.invite("admin@example.com", true)

	b.get("/invitations/accept?token="+token).want(t, http.StatusOK, "/invitations/accept?token="+token,
		"You have been invited to PBeM Exchange", "admin@example.com · Site administrator", "Display name")
	b.post("/invitations/accept", "token", token, "display_name", "Morgan", "password", "long enough", "confirm", "different").
		want(t, http.StatusUnprocessableEntity, "/invitations/accept", "The two passwords do not match.", `value="Morgan"`)
	b.post("/invitations/accept", "token", token, "display_name", "Morgan", "password", "short", "confirm", "short").
		want(t, http.StatusUnprocessableEntity, "/invitations/accept", "between 8 and 72 characters")
	b.post("/invitations/accept", "token", token, "display_name", "Morgan", "password", "long enough", "confirm", "long enough").
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted", "Invitation accepted.", "No games yet", "Morgan", "Administration")
	b.get("/invitations/accept?token="+token).want(t, http.StatusGone, "/invitations/accept?token="+token)

	// The session cookie is HttpOnly and SameSite=Lax.
	u, _ := url.Parse(s.url)
	cookies := b.client.Jar.Cookies(u)
	if len(cookies) != 1 || cookies[0].Name != sessionCookie {
		t.Fatalf("cookies = %v", cookies)
	}

	// Signed in, the sign-in page has nothing to do.
	b.get("/login").want(t, http.StatusOK, "/dashboard")

	b.post("/logout").want(t, http.StatusOK, "/signed-out", "You have signed out")
	b.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard")

	b.post("/login", "email", "admin@example.com", "password", "wrong password").
		want(t, http.StatusUnauthorized, "/login", "The email address or password is incorrect.", `value="admin@example.com"`)
	b.post("/login", "email", "nobody@example.com", "password", "long enough").
		want(t, http.StatusUnauthorized, "/login", "The email address or password is incorrect.")
	b.post("/login", "email", "Admin@Example.com", "password", "long enough", "next", "/account/sessions").
		want(t, http.StatusOK, "/account/sessions", "Your sessions", "Current session")
	b.post("/logout")
	b.post("/login", "email", "admin@example.com", "password", "long enough", "next", "https://evil.example/").
		want(t, http.StatusOK, "/dashboard")
}

func TestCookieAttributes(t *testing.T) {
	s := newSite(t)
	s.srv.secure = true
	token := s.invite("p@example.com", false)

	form := url.Values{"token": {token}, "display_name": {"P"}, "password": {"long enough"}, "confirm": {"long enough"}}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/invitations/accept", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.srv.ServeHTTP(rec, req)

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("status %d, cookies = %v", rec.Code, cookies)
	}
	c := cookies[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge <= 0 {
		t.Errorf("cookie = %+v", c)
	}
}

func TestCrossSitePostIsRefused(t *testing.T) {
	s := newSite(t)
	b := s.signUp("p@example.com", "P", "long enough", false)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url+"/logout", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	b.do(req).want(t, http.StatusForbidden, "/logout", "came from another site")
	b.get("/dashboard").want(t, http.StatusOK, "/dashboard")
}

func TestAccountPages(t *testing.T) {
	s := newSite(t)
	b := s.signUp("p@example.com", "Pat", "first password", false)

	b.get("/account").want(t, http.StatusOK, "/account", `value="Pat"`, `value="p@example.com" readonly`)
	b.post("/account", "display_name", "  ").want(t, http.StatusUnprocessableEntity, "/account", "A display name is required.")
	b.post("/account", "display_name", "Patricia").
		want(t, http.StatusOK, "/account?notice=profile-saved", "Your profile has been saved.", `value="Patricia"`)

	// A second browser signs in; the first sees and revokes it.
	other := s.browser()
	other.post("/login", "email", "p@example.com", "password", "first password").want(t, http.StatusOK, "/dashboard")
	list := b.get("/account/sessions")
	list.want(t, http.StatusOK, "/account/sessions", "Current session", `action="/account/sessions/revoke"`)
	id := regexp.MustCompile(`name="id" value="(\d+)"`).FindStringSubmatch(list.body)
	if id == nil {
		t.Fatal("no revocable session listed")
	}
	b.post("/account/sessions/revoke", "id", id[1]).
		want(t, http.StatusOK, "/account/sessions?notice=session-revoked", "That session has been signed out.")
	other.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard")
	b.post("/account/sessions/revoke", "id", "x").want(t, http.StatusBadRequest, "/account/sessions/revoke")

	other.post("/login", "email", "p@example.com", "password", "first password")
	b.post("/account/password", "current", "wrong", "password", "second password", "confirm", "second password").
		want(t, http.StatusUnprocessableEntity, "/account/password", "The current password is incorrect.")
	b.post("/account/password", "current", "first password", "password", "second password", "confirm", "nope").
		want(t, http.StatusUnprocessableEntity, "/account/password", "The two passwords do not match.")
	b.post("/account/password", "current", "first password", "password", "second password", "confirm", "second password").
		want(t, http.StatusOK, "/account?notice=password-changed", "Your other sessions were signed out.")
	other.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard")
	b.get("/dashboard").want(t, http.StatusOK, "/dashboard")

	other.post("/login", "email", "p@example.com", "password", "second password").want(t, http.StatusOK, "/dashboard")
	b.post("/account/sessions/revoke-others").
		want(t, http.StatusOK, "/account/sessions?notice=sessions-revoked", "Your other sessions have been signed out.")
	other.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard")
}

func TestPasswordResetFlow(t *testing.T) {
	s := newSite(t)
	b := s.signUp("p@example.com", "Pat", "first password", false)
	visitor := s.browser()

	const sent = "If an eligible account exists, a reset link has been sent."
	visitor.post("/password/reset", "email", "nobody@example.com").want(t, http.StatusOK, "/password/reset", sent)
	if len(s.mail.sent) != 0 {
		t.Fatalf("mail sent for an unknown address: %+v", s.mail.sent)
	}
	visitor.post("/password/reset", "email", "p@example.com").want(t, http.StatusOK, "/password/reset", sent)
	if len(s.mail.sent) != 1 || s.mail.sent[0].To != "p@example.com" {
		t.Fatalf("mail = %+v", s.mail.sent)
	}
	token := tokenOf(t, s.mail.sent[0].Text)
	if !strings.Contains(s.mail.sent[0].Text, "https://pbem.example.com/password/new?token="+token) {
		t.Errorf("mail text = %q", s.mail.sent[0].Text)
	}

	visitor.get("/password/new?token="+token).want(t, http.StatusOK, "/password/new?token="+token, `name="token" value="`+token+`"`)
	visitor.post("/password/new", "token", token, "password", "second password", "confirm", "nope").
		want(t, http.StatusUnprocessableEntity, "/password/new", "The two passwords do not match.")
	b.get("/dashboard").want(t, http.StatusOK, "/dashboard") // nothing has changed yet
	visitor.post("/password/new", "token", token, "password", "second password", "confirm", "second password").
		want(t, http.StatusOK, "/login?notice=reset-done", "Sign in with the new password.")

	b.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard") // signed out everywhere
	visitor.get("/password/new?token="+token).want(t, http.StatusGone, "/password/new?token="+token)
	visitor.post("/password/new", "token", token, "password", "third password", "confirm", "third password").
		want(t, http.StatusGone, "/password/new")
	visitor.post("/login", "email", "p@example.com", "password", "second password").want(t, http.StatusOK, "/dashboard")
}

func TestAdminInvitations(t *testing.T) {
	s := newSite(t)
	admin := s.signUp("admin@example.com", "Admin", "admin password", true)
	player := s.signUp("p@example.com", "Pat", "player password", false)

	player.get("/admin/invitations").want(t, http.StatusForbidden, "/admin/invitations", "You do not have access")
	player.post("/admin/invitations", "email", "x@example.com", "days", "7").want(t, http.StatusForbidden, "/admin/invitations")
	if strings.Contains(player.get("/dashboard").body, "Administration") {
		t.Error("a non-administrator is shown the administration link")
	}

	admin.get("/admin/invitations").want(t, http.StatusOK, "/admin/invitations",
		"Invite someone to the site", "admin@example.com", "Accepted")
	admin.post("/admin/invitations", "email", "nonsense", "days", "7").
		want(t, http.StatusUnprocessableEntity, "/admin/invitations", "The email address is not valid.")
	admin.post("/admin/invitations", "email", "new@example.com", "days", "99").
		want(t, http.StatusUnprocessableEntity, "/admin/invitations", "between 1 and 30 days")

	created := admin.post("/admin/invitations", "email", "new@example.com", "days", "3", "send", "1")
	created.want(t, http.StatusOK, "/admin/invitations", "Invitation created and emailed.", "shown only once", "new@example.com", "Pending")
	token := tokenOf(t, created.body)
	if got := s.mail.sent[len(s.mail.sent)-1]; got.To != "new@example.com" || tokenOf(t, got.Text) != token {
		t.Errorf("mail = %+v", got)
	}
	// The link is not shown again.
	if strings.Contains(admin.get("/admin/invitations").body, token) {
		t.Error("the invitation link is shown on a later visit")
	}

	// An existing account accepts with its password, or while signed in.
	exists := s.browser()
	again := s.invite("p@example.com", false)
	exists.get("/invitations/accept?token="+again).want(t, http.StatusOK, "/invitations/accept?token="+again, "You already have an account")
	exists.post("/invitations/accept", "token", again, "password", "wrong").
		want(t, http.StatusUnprocessableEntity, "/invitations/accept", "The email address or password is incorrect.")
	exists.post("/invitations/accept", "token", again, "password", "player password").
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted", "Pat")
	signedIn := s.invite("other@example.com", false)
	player.get("/invitations/accept?token="+signedIn).want(t, http.StatusOK, "/invitations/accept?token="+signedIn, "Accept as Pat")
	player.post("/invitations/accept", "token", signedIn).want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")

	// Revoke the pending invitation; its link stops working.
	list := admin.get("/admin/invitations")
	id := regexp.MustCompile(`action="/admin/invitations/revoke"><input type="hidden" name="id" value="(\d+)"`).FindStringSubmatch(list.body)
	if id == nil {
		t.Fatal("no revocable invitation listed")
	}
	admin.post("/admin/invitations/revoke", "id", id[1]).
		want(t, http.StatusOK, "/admin/invitations?notice=invitation-revoked", "The invitation has been revoked.", "Revoked")
	s.browser().get("/invitations/accept?token="+token).want(t, http.StatusGone, "/invitations/accept?token="+token)
}

func TestLoginRateLimit(t *testing.T) {
	s := newSite(t)
	s.signUp("p@example.com", "Pat", "right password", false)
	b := s.browser()

	for range 5 {
		b.post("/login", "email", "p@example.com", "password", "wrong password").want(t, http.StatusUnauthorized, "/login")
	}
	b.post("/login", "email", "P@example.com", "password", "right password").
		want(t, http.StatusTooManyRequests, "/login", "Too many attempts.")
	// Another address from the same client is unaffected.
	b.post("/login", "email", "q@example.com", "password", "x").want(t, http.StatusUnauthorized, "/login")

	now := time.Now()
	s.srv.logins.now = func() time.Time { return now.Add(16 * time.Minute) }
	b.post("/login", "email", "p@example.com", "password", "right password").want(t, http.StatusOK, "/dashboard")

	s.srv.resets.now = func() time.Time { return now }
	for range 10 {
		b.post("/password/reset", "email", "nobody@example.com").want(t, http.StatusOK, "/password/reset")
	}
	b.post("/password/reset", "email", "p@example.com").want(t, http.StatusTooManyRequests, "/password/reset", "Too many attempts.")
	if len(s.mail.sent) != 0 {
		t.Errorf("a blocked reset request sent mail: %+v", s.mail.sent)
	}

	s.srv.resetTokens.now = func() time.Time { return now }
	for range 10 {
		b.post("/password/new", "token", "BOGUSTOKEN", "password", "new password 123", "confirm", "new password 123").
			want(t, http.StatusGone, "/password/new")
	}
	b.post("/password/new", "token", "BOGUSTOKEN", "password", "new password 123", "confirm", "new password 123").
		want(t, http.StatusTooManyRequests, "/password/new", "Too many attempts.")
}

func TestSafeNext(t *testing.T) {
	for next, want := range map[string]string{
		"":                            "/dashboard",
		"/account":                    "/account",
		"/invitations/accept?token=X": "/invitations/accept?token=X",
		"//evil.example":              "/dashboard",
		"/\\evil.example":             "/dashboard",
		"https://evil.example":        "/dashboard",
		"account":                     "/dashboard",
	} {
		if got := safeNext(next); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", next, got, want)
		}
	}
}

func TestClientIP(t *testing.T) {
	for _, tc := range []struct{ remote, forwarded, want string }{
		{"127.0.0.1:5000", "", "127.0.0.1"},
		{"127.0.0.1:5000", "203.0.113.9", "203.0.113.9"},
		{"127.0.0.1:5000", "10.0.0.1, 203.0.113.9", "203.0.113.9"},
		{"[::1]:5000", "203.0.113.9", "203.0.113.9"},
		{"198.51.100.7:5000", "203.0.113.9", "198.51.100.7"}, // not from the proxy: header ignored
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := clientIP(r); got != tc.want {
			t.Errorf("clientIP(%s, %q) = %q, want %q", tc.remote, tc.forwarded, got, tc.want)
		}
	}
}

func TestAdminAccountsAndReset(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin One", "admin password", true)
	playerB := s.signUp("player@example.com", "Morgan", "player password", false)

	// Non-administrators are forbidden from every admin route.
	for _, path := range []string{"/admin", "/admin/accounts", "/admin/games", "/admin/roles"} {
		playerB.get(path).want(t, http.StatusForbidden, path, "You do not have access")
	}

	// Overview and account search.
	adminB.get("/admin").want(t, http.StatusOK, "/admin", "Site administration", "Accounts", "Recent activity")
	list := adminB.get("/admin/accounts")
	list.want(t, http.StatusOK, "/admin/accounts", "admin@example.com", "player@example.com")
	adminB.get("/admin/accounts?q=morgan").want(t, http.StatusOK, "/admin/accounts?q=morgan", "player@example.com")
	if strings.Contains(adminB.get("/admin/accounts?q=morgan").body, "admin@example.com") {
		t.Error("search returned non-matching account")
	}

	// Find player's ID from the Manage link.
	m := regexp.MustCompile(`href="/admin/accounts/(\d+)"`).FindAllStringSubmatch(list.body, -1)
	if len(m) != 2 {
		t.Fatalf("expected 2 account links, got %v", m)
	}
	adminID, playerID := m[0][1], m[1][1]

	// Validation: duplicate email and self-suspension fail cleanly.
	adminB.post("/admin/accounts/"+playerID, "email", "admin@example.com", "display_name", "Morgan", "status", "active").
		want(t, http.StatusUnprocessableEntity, "/admin/accounts/"+playerID, "already exists")
	adminB.post("/admin/accounts/"+adminID, "email", "admin@example.com", "display_name", "Admin One", "status", "suspended").
		want(t, http.StatusUnprocessableEntity, "/admin/accounts/"+adminID, "cannot suspend your own account")

	// Admin-initiated password reset succeeds without leaking token or breaking current password.
	adminB.get("/admin/accounts/"+playerID+"/reset").
		want(t, http.StatusOK, "/admin/accounts/"+playerID+"/reset", "player@example.com", "Send reset email")
	res := adminB.post("/admin/accounts/" + playerID + "/reset")
	res.want(t, http.StatusOK, "/admin/accounts/"+playerID+"?notice=reset-sent", "A password reset link has been emailed")
	if len(s.mail.sent) != 1 || s.mail.sent[0].To != "player@example.com" {
		t.Fatalf("mail = %+v", s.mail.sent)
	}
	token := tokenOf(t, s.mail.sent[0].Text)
	if strings.Contains(res.body, token) {
		t.Error("admin response leaked password reset token")
	}
	playerB.get("/dashboard").want(t, http.StatusOK, "/dashboard")

	// Mail delivery failure flashes an error on the reset page.
	s.mail.err = errors.New("mailgun 500")
	adminB.post("/admin/accounts/"+playerID+"/reset").
		want(t, http.StatusServiceUnavailable, "/admin/accounts/"+playerID+"/reset", "could not be sent")
	s.mail.err = nil

	// Exceeding the open reset cap flashes the error on the reset page.
	adminB.post("/admin/accounts/"+playerID+"/reset").want(t, http.StatusOK, "/admin/accounts/"+playerID+"?notice=reset-sent")
	adminB.post("/admin/accounts/"+playerID+"/reset").want(t, http.StatusOK, "/admin/accounts/"+playerID+"?notice=reset-sent")
	adminB.post("/admin/accounts/"+playerID+"/reset").
		want(t, http.StatusUnprocessableEntity, "/admin/accounts/"+playerID+"/reset", "maximum number of active password reset links")

	// Suspending player immediately revokes their session; reactivating does not revive it.
	adminB.post("/admin/accounts/"+playerID, "email", "morgan@example.com", "display_name", "Morgan le Fay", "status", "suspended").
		want(t, http.StatusOK, "/admin/accounts/"+playerID+"?notice=account-suspended", "suspended and its active sessions have been signed out")
	playerB.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard")

	// Attempting to reset a suspended account flashes an error.
	adminB.post("/admin/accounts/"+playerID+"/reset").
		want(t, http.StatusUnprocessableEntity, "/admin/accounts/"+playerID+"/reset", "A suspended account cannot reset its password.")

	// Reactivating still leaves old session revoked, while new sign-in works.
	adminB.post("/admin/accounts/"+playerID, "email", "morgan@example.com", "display_name", "Morgan le Fay", "status", "active").
		want(t, http.StatusOK, "/admin/accounts/"+playerID+"?notice=account-saved")
	playerB.get("/dashboard").want(t, http.StatusOK, "/login?next=%2Fdashboard")
	playerB.post("/login", "email", "morgan@example.com", "password", "player password").want(t, http.StatusOK, "/dashboard")
}

func TestAdminResetMailDisabledFlash(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "pbem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	authSvc := auth.New(db, mail.Disabled{}, "https://pbem.example.com")
	srv, err := newServer(options{
		db:          db,
		auth:        authSvc,
		adminSvc:    admin.New(db),
		memberSvc:   membership.New(db, mail.Disabled{}, "https://pbem.example.com"),
		turnSvc:     turns.New(db),
		fileSvc:     files.New(db, filepath.Join(t.TempDir(), "files")),
		version:     "test",
		mailEnabled: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	s := &site{t: t, url: ts.URL, auth: authSvc, srv: srv}

	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	s.signUp("p@example.com", "Pat", "player password", false)
	adminB.post("/admin/accounts/2/reset").
		want(t, http.StatusServiceUnavailable, "/admin/accounts/2/reset", "Email is not configured")
}

func TestAdminGamesAndRoles(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	gm1 := s.signUp("gm1@example.com", "GM One", "gm1 password", false)
	gm2 := s.signUp("gm2@example.com", "GM Two", "gm2 password", false)

	// Create game validation and success.
	adminB.get("/admin/games/new").want(t, http.StatusOK, "/admin/games/new", "New game")
	adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "Bad Slug!").
		want(t, http.StatusUnprocessableEntity, "/admin/games/new", "lowercase letters, digits and hyphens")
	created := adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "olympia-g4", "accept_late_orders", "1")
	created.want(t, http.StatusOK, "/admin/games/1?notice=game-created", "The game has been created.", "Olympia — G4", "olympia-g4")

	// Duplicate slug fails.
	adminB.post("/admin/games/new", "name", "Other", "slug", "olympia-g4").
		want(t, http.StatusUnprocessableEntity, "/admin/games/new", "slug already exists")

	// Admin is NOT automatically a gamemaster on /dashboard.
	adminB.get("/dashboard").want(t, http.StatusOK, "/dashboard", "No games yet")

	// Assign multiple gamemasters to the same game.
	adminB.get("/admin/roles?game=1").want(t, http.StatusOK, "/admin/roles?game=1", "Site administrators", "Game gamemasters")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned", "Gamemaster assigned.", "gm1@example.com")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm2@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned", "gm2@example.com")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusUnprocessableEntity, "/admin/roles/gamemasters/assign", "already a gamemaster")

	// Both gamemasters see the game on their dashboard.
	gm1.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Olympia — G4", "Gamemaster")
	gm2.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Olympia — G4", "Gamemaster")

	// Revoke gm2's gamemaster role; dashboard marks membership retired.
	rolesPage := adminB.get("/admin/roles")
	gmIDs := regexp.MustCompile(`action="/admin/roles/gamemasters/revoke"><input type="hidden" name="membership_id" value="(\d+)"`).
		FindAllStringSubmatch(rolesPage.body, -1)
	if len(gmIDs) != 2 {
		t.Fatalf("expected 2 gm revoke forms, got %v", gmIDs)
	}
	adminB.post("/admin/roles/gamemasters/revoke", "membership_id", gmIDs[1][1]).
		want(t, http.StatusOK, "/admin/roles?notice=gm-revoked", "Gamemaster role revoked.")
	gm2.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Retired")

	// Grant and revoke site administrator role.
	gm1.get("/admin").want(t, http.StatusForbidden, "/admin")
	adminB.post("/admin/roles/administrators/grant", "email", "gm1@example.com").
		want(t, http.StatusOK, "/admin/roles?notice=admin-granted", "Site administrator role granted.")
	gm1.get("/admin").want(t, http.StatusOK, "/admin", "Site administration")
	adminB.post("/admin/roles/administrators/revoke", "account_id", "1").
		want(t, http.StatusUnprocessableEntity, "/admin/roles/administrators/revoke", "cannot revoke your own administrator role")
	adminB.post("/admin/roles/administrators/revoke", "account_id", "2").
		want(t, http.StatusOK, "/admin/roles?notice=admin-revoked", "Site administrator role revoked.")
	gm1.get("/admin").want(t, http.StatusForbidden, "/admin")

	// Archive game and verify listing.
	adminB.post("/admin/games/1", "name", "Olympia — G4", "slug", "olympia-g4", "status", "archived").
		want(t, http.StatusOK, "/admin/games/1?notice=game-saved", "Game changes have been saved.")
	adminB.get("/admin/games").want(t, http.StatusOK, "/admin/games", "Olympia — G4", "Archived", "Not allowed")
	adminB.get(fmt.Sprintf("/admin/games/%d", 999)).want(t, http.StatusNotFound, "/admin/games/999")
}

func TestGMMembershipAndPositions(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	gm1 := s.signUp("gm1@example.com", "GM One", "gm1 password", false)
	gm2 := s.signUp("gm2@example.com", "GM Two", "gm2 password", false)
	morgan := s.signUp("morgan@example.com", "Morgan", "morgan pass", false)

	// Admin creates two games and assigns separate GMs.
	adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "olympia-g4").
		want(t, http.StatusOK, "/admin/games/1?notice=game-created")
	adminB.post("/admin/games/new", "name", "T'Nyc — Alpha", "slug", "tnyc-alpha").
		want(t, http.StatusOK, "/admin/games/2?notice=game-created")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm2@example.com", "game_id", "2").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")

	// Scoped roles: site admin, GM of game 2, and non-members are forbidden from game 1 GM routes.
	for _, b := range []*browser{adminB, gm2, morgan} {
		b.get("/gm/1").want(t, http.StatusForbidden, "/gm/1", "You do not have access")
		b.get("/gm/1/players").want(t, http.StatusForbidden, "/gm/1/players")
		b.get("/gm/1/players/invite").want(t, http.StatusForbidden, "/gm/1/players/invite")
		b.post("/gm/1/players/invite", "email", "x@example.com", "identifier", "104", "days", "7").
			want(t, http.StatusForbidden, "/gm/1/players/invite")
	}

	// GM1 sees Manage game link on dashboard and /gm/1 opens the GM turn dashboard.
	gm1.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Olympia — G4", `href="/gm/1"`)
	gm1.get("/gm/1").want(t, http.StatusOK, "/gm/1", "Manage Olympia — G4", "No turns yet")
	gm1.get("/gm/1/players").want(t, http.StatusOK, "/gm/1/players", "Manage Olympia — G4", "No positions yet.")

	// Create an unassigned position directly.
	gm1.get("/gm/1/positions/new").want(t, http.StatusOK, "/gm/1/positions/new", "New position")
	gm1.post("/gm/1/positions/new", "identifier", "../bad", "display_name", "Bad").
		want(t, http.StatusUnprocessableEntity, "/gm/1/positions/new", "must start with a letter or digit")
	gm1.post("/gm/1/positions/new", "identifier", "104", "display_name", "Westmarch").
		want(t, http.StatusOK, "/gm/1/positions/1?notice=position-created", "The position has been created.", "Position 104")

	// Pre-filled invite form from unassigned position 104.
	gm1.get("/gm/1/players/invite?position=1").
		want(t, http.StatusOK, "/gm/1/players/invite?position=1", `value="104"`, `value="Westmarch"`)

	// Invite existing account Morgan to position 104, with email enabled.
	invited := gm1.post("/gm/1/players/invite",
		"email", "morgan@example.com", "identifier", "104", "display_name", "The Free Lords of Westmarch", "days", "7", "send", "1")
	invited.want(t, http.StatusOK, "/gm/1/players/invite", "Invitation created and emailed.", "shown only once", "morgan@example.com", "Pending")
	morganToken := tokenOf(t, invited.body)
	if strings.Contains(gm1.get("/gm/1/players/invite").body, morganToken) {
		t.Error("game invitation link was shown on a later visit")
	}

	// Duplicate pending invite for 104 fails cleanly.
	gm1.post("/gm/1/players/invite", "email", "other@example.com", "identifier", "104", "days", "7").
		want(t, http.StatusUnprocessableEntity, "/gm/1/players/invite", "already a pending invitation")

	// Morgan accepts while signed in; no duplicate account created and /games/1 works.
	morgan.get("/invitations/accept?token="+morganToken).
		want(t, http.StatusOK, "/invitations/accept?token="+morganToken, "Olympia — G4", "104 — The Free Lords of Westmarch", "Accept as Morgan")
	morgan.post("/invitations/accept", "token", morganToken).
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted", "Olympia — G4", "104 — The Free Lords of Westmarch", `href="/games/1"`)
	morgan.get("/games/1").want(t, http.StatusOK, "/games/1", "Olympia — G4", "104 — The Free Lords of Westmarch")

	// Non-player (admin and gm1) cannot open player page /games/1.
	adminB.get("/games/1").want(t, http.StatusForbidden, "/games/1")
	gm1.get("/games/1").want(t, http.StatusForbidden, "/games/1")

	// Invite a brand-new user Casey to new position 105, then accept as new account.
	invited2 := gm1.post("/gm/1/players/invite",
		"email", "casey@example.com", "identifier", "105", "display_name", "Black Company", "days", "7")
	invited2.want(t, http.StatusOK, "/gm/1/players/invite", "Invitation created.", "casey@example.com")
	caseyToken := tokenOf(t, invited2.body)
	casey := s.browser()
	casey.post("/invitations/accept", "token", caseyToken, "display_name", "Casey", "password", "casey password", "confirm", "casey password").
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted", "Olympia — G4", "105 — Black Company")

	// Invite and revoke a third position 106.
	invited3 := gm1.post("/gm/1/players/invite",
		"email", "taylor@example.com", "identifier", "106", "display_name", "Silver League", "days", "7")
	invited3.want(t, http.StatusOK, "/gm/1/players/invite", "taylor@example.com")
	taylorToken := tokenOf(t, invited3.body)
	invIDMatch := regexp.MustCompile(`action="/gm/1/invitations/revoke"><input type="hidden" name="id" value="(\d+)"`).FindStringSubmatch(invited3.body)
	if invIDMatch == nil {
		t.Fatal("expected revoke button for pending invitation")
	}
	gm1.post("/gm/1/invitations/revoke", "id", invIDMatch[1]).
		want(t, http.StatusOK, "/gm/1/players/invite?notice=invitation-revoked", "The invitation has been revoked.")
	s.browser().get("/invitations/accept?token="+taylorToken).want(t, http.StatusGone, "/invitations/accept?token="+taylorToken)

	// Roster lists positions and players; find Morgan's and Casey's membership IDs.
	rosterPage := gm1.get("/gm/1/players")
	rosterPage.want(t, http.StatusOK, "/gm/1/players", "104", "105", "106", "Morgan", "Casey")
	retireForms := regexp.MustCompile(`action="/gm/1/players/(\d+)/retire"`).FindAllStringSubmatch(rosterPage.body, -1)
	if len(retireForms) != 2 {
		t.Fatalf("expected 2 active player retire forms, got %v", retireForms)
	}
	// Alphabetical by display name: Casey first, Morgan second.
	caseyMemID, morganMemID := retireForms[0][1], retireForms[1][1]

	// Transfer position 104 from Morgan to Casey: Casey controls two positions and history shows both.
	gm1.post("/gm/1/positions/1/assign", "membership_id", caseyMemID).
		want(t, http.StatusOK, "/gm/1/positions/1?notice=position-assigned", "Position control has been updated.", "Casey", "Morgan", "GM One", "Invitation")
	casey.get("/games/1").want(t, http.StatusOK, "/games/1", "104 — The Free Lords of Westmarch", "105 — Black Company")

	// Edit position 104 identifier and display name.
	gm1.post("/gm/1/positions/1", "identifier", "F104", "display_name", "Westmarch", "status", "active").
		want(t, http.StatusOK, "/gm/1/positions/1?notice=position-saved", "Position F104")

	// Retire Casey: ends both position assignments and gives Casey the retired read-only game view.
	gm1.post("/gm/1/players/"+caseyMemID+"/retire").
		want(t, http.StatusOK, "/gm/1/players?notice=player-retired", "The player has been retired.")
	casey.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Retired · read-only history", "View retired game")
	casey.get("/games/1").want(t, http.StatusOK, "/games/1", "Retired · read only", "Positions you previously controlled", "F104 — Westmarch", "105 — Black Company")

	// Reactivate Casey and assign position 106 to Morgan.
	gm1.post("/gm/1/players/"+caseyMemID+"/reactivate").
		want(t, http.StatusOK, "/gm/1/players?notice=player-reactivated", "The player membership has been reactivated.")
	gm1.post("/gm/1/positions/3/assign", "membership_id", morganMemID).
		want(t, http.StatusOK, "/gm/1/positions/3?notice=position-assigned", "Morgan")

	// Retire position 106: ends assignment cleanly.
	gm1.post("/gm/1/positions/3", "identifier", "106", "display_name", "Silver League", "status", "retired").
		want(t, http.StatusOK, "/gm/1/positions/3?notice=position-retired", "The position has been retired")

	// Missing position inside GM's own game returns 404.
	gm1.get("/gm/1/positions/999").want(t, http.StatusNotFound, "/gm/1/positions/999")

	// Archived game becomes read-only for GM.
	adminB.post("/admin/games/1", "name", "Olympia — G4", "slug", "olympia-g4", "status", "archived").
		want(t, http.StatusOK, "/admin/games/1?notice=game-saved")
	gm1.get("/gm/1/players").want(t, http.StatusOK, "/gm/1/players", "This game is archived.")
	gm1.post("/gm/1/positions/new", "identifier", "200").
		want(t, http.StatusUnprocessableEntity, "/gm/1/positions/new", "archived and cannot be changed")
}

func TestGMTurnsLifecycle(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	gm1 := s.signUp("gm1@example.com", "GM One", "gm1 password", false)
	gm2 := s.signUp("gm2@example.com", "GM Two", "gm2 password", false)
	morgan := s.signUp("morgan@example.com", "Morgan", "morgan pass", false)

	// Admin creates two games and assigns separate GMs.
	adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "olympia-g4").
		want(t, http.StatusOK, "/admin/games/1?notice=game-created")
	adminB.post("/admin/games/new", "name", "T'Nyc — Alpha", "slug", "tnyc-alpha").
		want(t, http.StatusOK, "/admin/games/2?notice=game-created")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm2@example.com", "game_id", "2").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")

	// Invite Morgan to position 104 in game 1 and accept.
	inv := gm1.post("/gm/1/players/invite", "email", "morgan@example.com", "identifier", "104", "display_name", "Westmarch", "days", "7")
	morgan.post("/invitations/accept", "token", tokenOf(t, inv.body)).
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")

	// Scoped roles: admin, gm2, and morgan are forbidden from game 1 turn routes and settings.
	for _, b := range []*browser{adminB, gm2, morgan} {
		b.get("/gm/1").want(t, http.StatusForbidden, "/gm/1")
		b.get("/gm/1/turns").want(t, http.StatusForbidden, "/gm/1/turns")
		b.get("/gm/1/turns/new").want(t, http.StatusForbidden, "/gm/1/turns/new")
		b.post("/gm/1/turns/new", "label", "1").want(t, http.StatusForbidden, "/gm/1/turns/new")
		b.get("/gm/1/settings").want(t, http.StatusForbidden, "/gm/1/settings")
		b.post("/gm/1/settings", "accept_late_orders", "1").want(t, http.StatusForbidden, "/gm/1/settings")
	}

	// GM1 creates draft Turn 1 with a custom label and UTC deadline.
	gm1.get("/gm/1/turns/new").want(t, http.StatusOK, "/gm/1/turns/new", "New turn (sequence #1)", `value="1"`)
	gm1.post("/gm/1/turns/new", "label", "Spring 1901", "deadline", "not-a-date").
		want(t, http.StatusUnprocessableEntity, "/gm/1/turns/new", "Enter a valid UTC deadline")
	gm1.post("/gm/1/turns/new", "label", "Spring 1901", "deadline", "2026-12-04T18:00").
		want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-created", "The turn has been created as a draft.", "Turn Spring 1901", "Draft")

	// Draft turn is hidden from players on /dashboard and /games/1, visible to GM1.
	morganDash := morgan.get("/dashboard")
	morganDash.want(t, http.StatusOK, "/dashboard", "Olympia — G4", "No turns yet.")
	if strings.Contains(morganDash.body, "Spring 1901") {
		t.Error("draft turn leaked to player dashboard")
	}
	morganGame := morgan.get("/games/1")
	morganGame.want(t, http.StatusOK, "/games/1", "No turn is open yet.")
	if strings.Contains(morganGame.body, "Spring 1901") {
		t.Error("draft turn leaked to player game page")
	}
	gm1.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Turn Spring 1901", "Draft")

	// GM1 edits Turn 1 label and opens it.
	gm1.post("/gm/1/turns/1", "label", "17", "deadline", "2027-12-04T18:00").
		want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-saved", "Turn changes have been saved.", "Turn 17")
	gm1.post("/gm/1/turns/1/open").
		want(t, http.StatusOK, "/gm/1?notice=turn-opened", "The turn is now open and accepting orders.", "Turn 17", "104 — Westmarch", "Missing")

	// Player now sees open Turn 17 on /dashboard and /games/1.
	morgan.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Turn 17", "Open", "Dec 4, 2027 18:00 UTC")
	morgan.get("/games/1").want(t, http.StatusOK, "/games/1", "Turn 17", "Accepting orders", "Dec 4, 2027 18:00 UTC")

	// GM1 creates draft Turn 18; cannot open it while Turn 17 is open.
	gm1.post("/gm/1/turns/new", "label", "18").
		want(t, http.StatusOK, "/gm/1/turns/2?notice=turn-created", "Turn 18")
	gm1.post("/gm/1/turns/2/open").
		want(t, http.StatusUnprocessableEntity, "/gm/1/turns/2/open", "Another turn is already open for this game.")

	// GM1 locks Turn 17 via lock confirmation page.
	gm1.get("/gm/1/turns/1/lock").
		want(t, http.StatusOK, "/gm/1/turns/1/lock", "Freeze submissions for Turn 17", "0 of 1 expected position has submitted")
	gm1.post("/gm/1/turns/1/lock").
		want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-locked", "The turn has been locked.", "Locked")
	morgan.get("/games/1").want(t, http.StatusOK, "/games/1", "Turn 17", "Locked")

	// GM1 reopens Turn 17: empty reason rejected, valid reason recorded and shown in audit history.
	gm1.get("/gm/1/turns/1/reopen").want(t, http.StatusOK, "/gm/1/turns/1/reopen", "Reopen Turn 17")
	gm1.post("/gm/1/turns/1/reopen", "reason", "   ").
		want(t, http.StatusUnprocessableEntity, "/gm/1/turns/1/reopen", "A reason for reopening the turn is required.")
	gm1.post("/gm/1/turns/1/reopen", "reason", "Morgan needed to resend orders").
		want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-reopened", "The turn has been reopened.", "Reopen audit history", "Morgan needed to resend orders")

	// GM1 re-locks Turn 17, then publishes it while opening existing draft Turn 18 atomically.
	gm1.post("/gm/1/turns/1/lock").want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-locked")
	gm1.get("/gm/1/turns/1/publish").
		want(t, http.StatusOK, "/gm/1/turns/1/publish", "Publish results for Turn 17", "Open Turn 18 (existing draft) after publication")
	gm1.post("/gm/1/turns/1/publish", "open_next", "1").
		want(t, http.StatusOK, "/gm/1?notice=turn-published-next", "Turn results have been published and the next turn is now open.", "Turn 18")

	// GM1 archives published Turn 17.
	gm1.post("/gm/1/turns/1/archive").
		want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-archived", "The turn has been archived.", "Archived")

	// GM1 locks Turn 18 and publishes with open_next=1 when no draft exists -> creates and opens Turn 3 (sequence #3).
	gm1.post("/gm/1/turns/2/lock").want(t, http.StatusOK, "/gm/1/turns/2?notice=turn-locked")
	gm1.get("/gm/1/turns/2/publish").
		want(t, http.StatusOK, "/gm/1/turns/2/publish", "Create and open Turn 3 after publication")
	gm1.post("/gm/1/turns/2/publish", "open_next", "1").
		want(t, http.StatusOK, "/gm/1?notice=turn-published-next", "Turn 3", "Accepting orders")

	// GM1 lists all turns (newest first) and updates game late-order setting.
	gm1.get("/gm/1/turns").want(t, http.StatusOK, "/gm/1/turns", "Turn", "17", "18", "3", "Archived", "Published", "Open")
	gm1.get("/gm/1/settings").want(t, http.StatusOK, "/gm/1/settings", "Accept late orders")
	gm1.post("/gm/1/settings", "accept_late_orders", "1").
		want(t, http.StatusOK, "/gm/1/settings?notice=settings-saved", "Game settings have been saved.", "checked")

	// Unknown turn in GM's game returns 404.
	gm1.get("/gm/1/turns/999").want(t, http.StatusNotFound, "/gm/1/turns/999")

	// Archived game makes turns and settings read-only.
	adminB.post("/admin/games/1", "name", "Olympia — G4", "slug", "olympia-g4", "status", "archived").
		want(t, http.StatusOK, "/admin/games/1?notice=game-saved")
	gm1.get("/gm/1/turns").want(t, http.StatusOK, "/gm/1/turns", "This game is archived.")
	gm1.post("/gm/1/turns/new", "label", "4").
		want(t, http.StatusUnprocessableEntity, "/gm/1/turns/new", "archived and cannot be changed")
	gm1.post("/gm/1/settings").
		want(t, http.StatusUnprocessableEntity, "/gm/1/settings", "archived and cannot be changed")
}

func TestPlayerOrderFilesEndToEnd(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	gm1 := s.signUp("gm1@example.com", "GM One", "gm1 password", false)
	gm2 := s.signUp("gm2@example.com", "GM Two", "gm2 password", false)
	morgan := s.signUp("morgan@example.com", "Morgan", "morgan pass", false)
	casey := s.signUp("casey@example.com", "Casey", "casey pass", false)

	// Setup two games and assign separate GMs.
	adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "olympia-g4").
		want(t, http.StatusOK, "/admin/games/1?notice=game-created")
	adminB.post("/admin/games/new", "name", "T'Nyc — Alpha", "slug", "tnyc-alpha").
		want(t, http.StatusOK, "/admin/games/2?notice=game-created")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm2@example.com", "game_id", "2").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")

	// Invite Morgan (pos 104) and Casey (pos 106), plus assign Morgan a second position 105.
	inv1 := gm1.post("/gm/1/players/invite", "email", "morgan@example.com", "identifier", "104", "display_name", "Westmarch", "days", "7")
	morgan.post("/invitations/accept", "token", tokenOf(t, inv1.body)).
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")
	inv2 := gm1.post("/gm/1/players/invite", "email", "casey@example.com", "identifier", "106", "display_name", "Silver League", "days", "7")
	casey.post("/invitations/accept", "token", tokenOf(t, inv2.body)).
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")

	gm1.post("/gm/1/positions/new", "identifier", "105", "display_name", "Black Company").
		want(t, http.StatusOK, "/gm/1/positions/3?notice=position-created")
	roster := gm1.get("/gm/1/players")
	retireForms := regexp.MustCompile(`action="/gm/1/players/(\d+)/retire"`).FindAllStringSubmatch(roster.body, -1)
	if len(retireForms) != 2 {
		t.Fatalf("expected 2 player retire forms, got %v", retireForms)
	}
	morganMemID := retireForms[1][1] // alphabetical: Casey, Morgan
	gm1.post("/gm/1/positions/3/assign", "membership_id", morganMemID).
		want(t, http.StatusOK, "/gm/1/positions/3?notice=position-assigned")

	// Create and open Turn 17.
	gm1.post("/gm/1/turns/new", "label", "17", "deadline", "2027-12-04T18:00").
		want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-created")
	gm1.post("/gm/1/turns/1/open").
		want(t, http.StatusOK, "/gm/1?notice=turn-opened")

	// Before upload: Morgan sees Awaiting orders; GM sees 0 of 3 positions submitted.
	morgan.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Awaiting orders")
	gm1.get("/dashboard").want(t, http.StatusOK, "/dashboard", "0 of 3 positions submitted orders")
	morgan.get("/games/1").want(t, http.StatusOK, "/games/1", "104 — Westmarch", "105 — Black Company", "Upload your order files", "No orders submitted yet.")

	// Morgan uploads orders-17.txt and notes.html for position 104 (position_id=1).
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": "1"}, "files", []uploadFile{
		{name: "orders-17.txt", data: "move 104 north\n"},
		{name: "notes.html", data: "<html><body><script>alert(1)</script></body></html>"},
	}).want(t, http.StatusOK, "/games/1?notice=orders-uploaded",
		"Your orders have been received.", "orders-17.txt", "notes.html", "Orders submitted")

	// Dashboard reflects 1 of 2 positions for Morgan, 1 of 3 for GM1.
	morgan.get("/dashboard").want(t, http.StatusOK, "/dashboard", "1 of 2 positions submitted")
	gm1.get("/dashboard").want(t, http.StatusOK, "/dashboard", "1 of 3 positions submitted orders")

	// Morgan uploads for second position 105 (position_id=3) -> dashboard shows Orders submitted.
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "3", "turn_id": "1"}, "files", []uploadFile{
		{name: "black-orders.txt", data: "hold\n"},
	}).want(t, http.StatusOK, "/games/1?notice=orders-uploaded", "black-orders.txt")
	morgan.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Orders submitted")

	// Morgan downloads orders-17.txt and notes.html; HTML must be isolated as octet-stream attachment.
	txtDL := morgan.get("/games/1/orders/1/download")
	txtDL.want(t, http.StatusOK, "/games/1/orders/1/download", "move 104 north\n")
	if disp := txtDL.header.Get("Content-Disposition"); !strings.Contains(disp, "attachment") || !strings.Contains(disp, "orders-17.txt") {
		t.Errorf("Content-Disposition = %q", disp)
	}
	if csp := txtDL.header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("download CSP = %q, want sandbox", csp)
	}

	htmlDL := morgan.get("/games/1/orders/2/download")
	htmlDL.want(t, http.StatusOK, "/games/1/orders/2/download", "<script>alert(1)</script>")
	if ct := htmlDL.header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("HTML download Content-Type = %q, want application/octet-stream", ct)
	}
	if disp := htmlDL.header.Get("Content-Disposition"); !strings.Contains(disp, "attachment") {
		t.Errorf("HTML download Content-Disposition = %q, want attachment", disp)
	}

	// Authorization boundaries: admin, gm2, and Casey cannot download/delete/upload Morgan's orders.
	for _, b := range []*browser{adminB, gm2, casey} {
		b.get("/games/1/orders/1/download").want(t, http.StatusForbidden, "/games/1/orders/1/download")
		b.get("/games/1/orders/1/delete").want(t, http.StatusForbidden, "/games/1/orders/1/delete")
		b.post("/games/1/orders/1/delete").want(t, http.StatusForbidden, "/games/1/orders/1/delete")
		b.get("/gm/1/turns/1/positions/1").want(t, http.StatusForbidden, "/gm/1/turns/1/positions/1")
		b.get("/gm/1/files/1/download").want(t, http.StatusForbidden, "/gm/1/files/1/download")
	}
	// Cross-site upload POST is refused.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url+"/games/1/orders", strings.NewReader(""))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	morgan.do(req).want(t, http.StatusForbidden, "/games/1/orders", "came from another site")

	// Morgan replaces orders-17.txt -> version 2.
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": "1"}, "files", []uploadFile{
		{name: "orders-17.txt", data: "move 104 east\n"},
	}).want(t, http.StatusOK, "/games/1?notice=orders-replaced", "Earlier versions with the same filename were replaced.", "(v2)")
	morgan.get("/games/1/orders/4/download").want(t, http.StatusOK, "/games/1/orders/4/download", "move 104 east\n")
	// Replaced v1 is no longer downloadable by player.
	morgan.get("/games/1/orders/1/download").want(t, http.StatusNotFound, "/games/1/orders/1/download")

	// Morgan deletes notes.html (file_id=2) via confirm page + POST.
	morgan.get("/games/1/orders/2/delete").
		want(t, http.StatusOK, "/games/1/orders/2/delete", "Remove notes.html?", "104 — Westmarch")
	morgan.post("/games/1/orders/2/delete").
		want(t, http.StatusOK, "/games/1?notice=order-deleted", "removed from your current submission")
	if strings.Contains(morgan.get("/games/1").body, "notes.html") {
		t.Error("deleted order file still shown on player game page")
	}

	// Oversized file returns 413 and leaves existing files intact.
	s.srv.fileSvc.SetMaxFileBytes(64)
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": "1"}, "files", []uploadFile{
		{name: "orders-17.txt", data: strings.Repeat("Z", 128)},
	}).want(t, http.StatusRequestEntityTooLarge, "/games/1/orders", "exceeds the maximum allowed size", "Existing files have not been changed")
	morgan.get("/games/1/orders/4/download").want(t, http.StatusOK, "/games/1/orders/4/download", "move 104 east\n")
	s.srv.fileSvc.SetMaxFileBytes(files.DefaultMaxFileBytes)

	// GM inspects position 104's submission: sees current v2 and previous v1 + deleted notes.html,
	// and can download both current and previous versions.
	gm1.get("/gm/1").want(t, http.StatusOK, "/gm/1", "/gm/1/turns/1/positions/1", "View files")
	gm1.get("/gm/1/turns/1/positions/1").
		want(t, http.StatusOK, "/gm/1/turns/1/positions/1", "Current files", "orders-17.txt", "(v2)", "Previous versions", "notes.html")
	gm1.get("/gm/1/files/4/download").want(t, http.StatusOK, "/gm/1/files/4/download", "move 104 east\n")
	gm1.get("/gm/1/files/1/download").want(t, http.StatusOK, "/gm/1/files/1/download", "move 104 north\n")

	// GM locks Turn 17: orders become immutable to player, still downloadable, and marked Present at lock.
	gm1.post("/gm/1/turns/1/lock").want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-locked")
	gm1.get("/gm/1/turns/1/positions/1").want(t, http.StatusOK, "/gm/1/turns/1/positions/1", "Present at lock")

	lockedPage := morgan.get("/games/1")
	lockedPage.want(t, http.StatusOK, "/games/1", "Turn 17", "Locked", "orders-17.txt")
	if strings.Contains(lockedPage.body, "Upload orders") || strings.Contains(lockedPage.body, "/delete") {
		t.Error("locked turn page still exposes upload or delete controls")
	}
	morgan.get("/games/1/orders/4/download").want(t, http.StatusOK, "/games/1/orders/4/download", "move 104 east\n")
	morgan.post("/games/1/orders/4/delete").want(t, http.StatusUnprocessableEntity, "/games/1/orders/4/delete", "cannot be deleted")
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": "1"}, "files", []uploadFile{
		{name: "late.txt", data: "nope"},
	}).want(t, http.StatusUnprocessableEntity, "/games/1/orders", "No turn is currently open")

	// Retire Morgan: retired view shows historical orders and keeps read-only download working.
	gm1.post("/gm/1/players/"+morganMemID+"/retire").want(t, http.StatusOK, "/gm/1/players?notice=player-retired")
	morgan.get("/games/1").want(t, http.StatusOK, "/games/1", "Retired · read only", "Your historical orders", "orders-17.txt", "black-orders.txt")
	morgan.get("/games/1/orders/4/download").want(t, http.StatusOK, "/games/1/orders/4/download", "move 104 east\n")
}

func makeTestReportZIP(t *testing.T, entries map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestGMFilesExportImportPublishCorrectEndToEnd(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	gm1 := s.signUp("gm1@example.com", "GM One", "gm1 password", false)
	gm2 := s.signUp("gm2@example.com", "GM Two", "gm2 password", false)
	morgan := s.signUp("morgan@example.com", "Morgan", "morgan pass", false)
	casey := s.signUp("casey@example.com", "Casey", "casey pass", false)

	// Setup two games and assign separate GMs.
	adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "olympia-g4").
		want(t, http.StatusOK, "/admin/games/1?notice=game-created")
	adminB.post("/admin/games/new", "name", "T'Nyc — Alpha", "slug", "tnyc-alpha").
		want(t, http.StatusOK, "/admin/games/2?notice=game-created")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm2@example.com", "game_id", "2").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")

	// Invite Morgan (pos 104) and Casey (pos 106).
	inv1 := gm1.post("/gm/1/players/invite", "email", "morgan@example.com", "identifier", "104", "display_name", "Westmarch", "days", "7")
	morgan.post("/invitations/accept", "token", tokenOf(t, inv1.body)).
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")
	inv2 := gm1.post("/gm/1/players/invite", "email", "casey@example.com", "identifier", "106", "display_name", "Silver League", "days", "7")
	casey.post("/invitations/accept", "token", tokenOf(t, inv2.body)).
		want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")

	// Create and open Turn 17, Morgan uploads orders, GM locks Turn 17.
	gm1.post("/gm/1/turns/new", "label", "17").want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-created")
	gm1.post("/gm/1/turns/1/open").want(t, http.StatusOK, "/gm/1?notice=turn-opened")
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": "1"}, "files", []uploadFile{
		{name: "orders-17.txt", data: "move 104 north\n"},
	}).want(t, http.StatusOK, "/games/1?notice=orders-uploaded")
	gm1.post("/gm/1/turns/1/lock").want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-locked")

	// Scoped roles: admin, gm2, and players are forbidden from GM export/import/staged routes.
	for _, b := range []*browser{adminB, gm2, morgan} {
		b.get("/gm/1/turns/1/export").want(t, http.StatusForbidden, "/gm/1/turns/1/export")
		b.get("/gm/1/turns/1/export/download").want(t, http.StatusForbidden, "/gm/1/turns/1/export/download")
		b.get("/gm/1/turns/1/import").want(t, http.StatusForbidden, "/gm/1/turns/1/import")
		b.get("/gm/1/turns/1/staged").want(t, http.StatusForbidden, "/gm/1/turns/1/staged")
	}

	// GM previews and downloads the bulk order ZIP export.
	gm1.get("/gm/1/turns/1/export").
		want(t, http.StatusOK, "/gm/1/turns/1/export", "olympia-g4-turn-001-orders.zip", "olympia-g4-turn-001/orders/104/orders-17.txt", "olympia-g4-turn-001/manifest.json")
	zipResp := gm1.get("/gm/1/turns/1/export/download")
	if zipResp.status != http.StatusOK || zipResp.header.Get("Content-Type") != "application/zip" {
		t.Fatalf("export download status=%d ct=%q", zipResp.status, zipResp.header.Get("Content-Type"))
	}
	zr, err := zip.NewReader(strings.NewReader(zipResp.body), int64(len(zipResp.body)))
	if err != nil {
		t.Fatalf("invalid export zip: %v", err)
	}
	var gotOrders, gotManifest string
	for _, zf := range zr.File {
		rc, _ := zf.Open()
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		switch zf.Name {
		case "olympia-g4-turn-001/orders/104/orders-17.txt":
			gotOrders = string(b)
		case "olympia-g4-turn-001/manifest.json":
			gotManifest = string(b)
		}
	}
	if gotOrders != "move 104 north\n" {
		t.Errorf("exported orders = %q", gotOrders)
	}
	var mf files.ExportManifest
	if err := json.Unmarshal([]byte(gotManifest), &mf); err != nil || mf.TurnLabel != "17" || len(mf.Positions) != 2 {
		t.Errorf("exported manifest = %q, err=%v", gotManifest, err)
	}

	// GM uploads an invalid report ZIP -> 422 Nothing imported.
	badZIP := makeTestReportZIP(t, map[string]string{
		"reports/999/report.txt": "bad pos",
	})
	gm1.get("/gm/1/turns/1/import").want(t, http.StatusOK, "/gm/1/turns/1/import", "Import report ZIP archive", "Stage individual report files")
	gm1.postFiles("/gm/1/turns/1/import/zip", nil, "archive", []uploadFile{
		{name: "bad.zip", data: badZIP},
	}).want(t, http.StatusUnprocessableEntity, "/gm/1/turns/1/import/zip", "Nothing imported", "reports/999/report.txt", "Unknown position")

	// GM uploads a valid report ZIP -> preview page, then confirm.
	goodZIP := makeTestReportZIP(t, map[string]string{
		"olympia-g4-turn-017/reports/104/report-17.txt":  "westmarch report v1",
		"olympia-g4-turn-017/reports/106/report-17.html": "<html><script>evil()</script></html>",
		"olympia-g4-turn-017/shared/newsletter-17.txt":   "turn 17 news",
	})
	previewPage := gm1.postFiles("/gm/1/turns/1/import/zip", nil, "archive", []uploadFile{
		{name: "reports.zip", data: goodZIP},
	})
	previewPage.want(t, http.StatusOK, "/gm/1/turns/1/import/zip",
		"Validation passed", "104 — Westmarch", "106 — Silver League", "All game members", "Confirm import")

	tokMatch := regexp.MustCompile(`name="import_token" value="([0-9a-f]{32})"`).FindStringSubmatch(previewPage.body)
	if tokMatch == nil {
		t.Fatal("missing import_token on preview page")
	}

	// Confirm stages the reports privately; players still cannot see them.
	gm1.post("/gm/1/turns/1/import/confirm", "import_token", tokMatch[1]).
		want(t, http.StatusOK, "/gm/1/turns/1/staged?notice=reports-imported",
			"Reports have been staged.", "Not visible to players", "report-17.txt", "report-17.html", "newsletter-17.txt")

	// Stage one extra individual shared file, then remove it.
	stagedPage := gm1.postFiles("/gm/1/turns/1/import/file", map[string]string{"position_id": "shared"}, "files", []uploadFile{
		{name: "temp-note.txt", data: "scratch"},
	})
	stagedPage.want(t, http.StatusOK, "/gm/1/turns/1/staged?notice=reports-staged", "temp-note.txt")
	delMatch := regexp.MustCompile(`action="/gm/1/turns/1/staged/(\d+)/delete"`).FindAllStringSubmatch(stagedPage.body, -1)
	if len(delMatch) != 4 {
		t.Fatalf("expected 4 staged reports, got %v", delMatch)
	}
	// Sorted: private (104, 106), then shared (newsletter-17.txt, temp-note.txt) -> last one is temp-note.txt.
	gm1.post("/gm/1/turns/1/staged/"+delMatch[3][1]+"/delete").
		want(t, http.StatusOK, "/gm/1/turns/1/staged?notice=staged-removed", "The staged report has been removed.")

	// Before publish: Morgan sees no reports and cannot download staged file IDs.
	if strings.Contains(morgan.get("/games/1").body, "Latest reports") {
		t.Error("staged reports leaked onto player game page before publication")
	}
	morgan.get("/games/1/reports/"+delMatch[0][1]+"/download").want(t, http.StatusNotFound, "/games/1/reports/"+delMatch[0][1]+"/download")

	// Publish Turn 17 and atomically open Turn 2!
	gm1.get("/gm/1/turns/1/publish").want(t, http.StatusOK, "/gm/1/turns/1/publish", "2 recipients", "3 staged reports", "2 private, 1 shared")
	gm1.post("/gm/1/turns/1/publish", "open_next", "1").
		want(t, http.StatusOK, "/gm/1?notice=turn-published-next", "Turn 2", "Accepting orders")

	// Morgan sees Turn 17 reports on /dashboard and /games/1 alongside new open Turn 2!
	morgan.get("/dashboard").want(t, http.StatusOK, "/dashboard", "Turn 17 reports available", "Awaiting orders")
	morganGame := morgan.get("/games/1")
	morganGame.want(t, http.StatusOK, "/games/1", "Turn 2", "Latest reports · Turn 17", "report-17.txt", "newsletter-17.txt")
	if strings.Contains(morganGame.body, "report-17.html") {
		t.Error("Casey's private report leaked onto Morgan's game page")
	}

	// Download checks: Morgan gets own report + shared report, refused on Casey's private report.
	morganReportID, caseyReportID, sharedReportID := delMatch[0][1], delMatch[1][1], delMatch[2][1]
	morgan.get("/games/1/reports/"+morganReportID+"/download").
		want(t, http.StatusOK, "/games/1/reports/"+morganReportID+"/download", "westmarch report v1")
	morgan.get("/games/1/reports/"+sharedReportID+"/download").
		want(t, http.StatusOK, "/games/1/reports/"+sharedReportID+"/download", "turn 17 news")
	morgan.get("/games/1/reports/"+caseyReportID+"/download").
		want(t, http.StatusForbidden, "/games/1/reports/"+caseyReportID+"/download")
	adminB.get("/games/1/reports/"+sharedReportID+"/download").
		want(t, http.StatusForbidden, "/games/1/reports/"+sharedReportID+"/download")

	// Casey downloads HTML private report -> isolated as application/octet-stream attachment + sandbox CSP.
	htmlDL := casey.get("/games/1/reports/" + caseyReportID + "/download")
	htmlDL.want(t, http.StatusOK, "/games/1/reports/"+caseyReportID+"/download", "<script>evil()</script>")
	if ct := htmlDL.header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("HTML report Content-Type = %q, want application/octet-stream", ct)
	}
	if csp := htmlDL.header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("HTML report CSP = %q, want sandbox", csp)
	}

	// GM publishes a versioned correction on Morgan's report.
	gm1.get("/gm/1/turns/1/reports/"+morganReportID+"/correct").
		want(t, http.StatusOK, "/gm/1/turns/1/reports/"+morganReportID+"/correct", "Versioned replacement", "report-17.txt")
	gm1.postFiles("/gm/1/turns/1/reports/"+morganReportID+"/correct", map[string]string{"reason": "   "}, "file", []uploadFile{
		{name: "fix.txt", data: "westmarch report v2"},
	}).want(t, http.StatusUnprocessableEntity, "/gm/1/turns/1/reports/"+morganReportID+"/correct", "A reason for the correction is required.")

	correctedTurn := gm1.postFiles("/gm/1/turns/1/reports/"+morganReportID+"/correct",
		map[string]string{"reason": "Fixed battle summary"}, "file", []uploadFile{
			{name: "fix.txt", data: "westmarch report v2"},
		})
	correctedTurn.want(t, http.StatusOK, "/gm/1/turns/1?notice=report-corrected",
		"The corrected report has been published as a new version.",
		"(v2)", "Fixed battle summary", "Superseded report versions")

	// Morgan now sees & downloads v2, and old v1 returns 404 for Morgan while GM can still download it.
	morganAfter := morgan.get("/games/1")
	morganAfter.want(t, http.StatusOK, "/games/1", "report-17.txt", "(v2)")
	newRepMatch := regexp.MustCompile(`href="/games/1/reports/(\d+)/download"`).FindStringSubmatch(morganAfter.body)
	if newRepMatch == nil {
		t.Fatal("missing corrected report download link on player page")
	}
	morgan.get("/games/1/reports/"+newRepMatch[1]+"/download").
		want(t, http.StatusOK, "/games/1/reports/"+newRepMatch[1]+"/download", "westmarch report v2")
	morgan.get("/games/1/reports/"+morganReportID+"/download").
		want(t, http.StatusNotFound, "/games/1/reports/"+morganReportID+"/download")
	gm1.get("/gm/1/files/"+morganReportID+"/download").
		want(t, http.StatusOK, "/gm/1/files/"+morganReportID+"/download", "westmarch report v1")
}

func TestHistoryResourcesAndArchivesEndToEnd(t *testing.T) {
	s := newSite(t)
	adminB := s.signUp("admin@example.com", "Admin", "admin password", true)
	gm1 := s.signUp("gm1@example.com", "GM One", "gm1 password", false)
	gm2 := s.signUp("gm2@example.com", "GM Two", "gm2 password", false)
	morgan := s.signUp("morgan@example.com", "Morgan", "morgan pass", false)
	casey := s.signUp("casey@example.com", "Casey", "casey pass", false)

	// Setup two games and assign GMs.
	adminB.post("/admin/games/new", "name", "Olympia — G4", "slug", "olympia-g4").
		want(t, http.StatusOK, "/admin/games/1?notice=game-created")
	adminB.post("/admin/games/new", "name", "T'Nyc — Alpha", "slug", "tnyc-alpha").
		want(t, http.StatusOK, "/admin/games/2?notice=game-created")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm1@example.com", "game_id", "1").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")
	adminB.post("/admin/roles/gamemasters/assign", "email", "gm2@example.com", "game_id", "2").
		want(t, http.StatusOK, "/admin/roles?notice=gm-assigned")

	// Invite Morgan (104) and Casey (106).
	inv1 := gm1.post("/gm/1/players/invite", "email", "morgan@example.com", "identifier", "104", "display_name", "Westmarch", "days", "7")
	morgan.post("/invitations/accept", "token", tokenOf(t, inv1.body)).want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")
	inv2 := gm1.post("/gm/1/players/invite", "email", "casey@example.com", "identifier", "106", "display_name", "Silver League", "days", "7")
	casey.post("/invitations/accept", "token", tokenOf(t, inv2.body)).want(t, http.StatusOK, "/dashboard?notice=invitation-accepted")

	// Scoped access: admin and gm2 are denied game 1 content, resources, and history routes.
	for _, b := range []*browser{adminB, gm2} {
		b.get("/gm/1/content").want(t, http.StatusForbidden, "/gm/1/content")
		b.get("/gm/1/history/download").want(t, http.StatusForbidden, "/gm/1/history/download")
		b.get("/games/1/history").want(t, http.StatusForbidden, "/games/1/history")
		b.get("/games/1/history/archive").want(t, http.StatusForbidden, "/games/1/history/archive")
		b.get("/games/1/resources").want(t, http.StatusForbidden, "/games/1/resources")
	}
	morgan.get("/gm/1/content").want(t, http.StatusForbidden, "/gm/1/content")

	// GM uploads shared resources (with replacement) and private working files.
	gm1.get("/gm/1/content").want(t, http.StatusOK, "/gm/1/content", "Shared resources", "GM working files")
	gm1.postFiles("/gm/1/content/resources", nil, "files", []uploadFile{
		{name: "rules.txt", data: "rules v1"},
		{name: "guide.html", data: "<html><script>x()</script></html>"},
	}).want(t, http.StatusOK, "/gm/1/content?notice=resource-uploaded", "rules.txt", "guide.html")
	gm1.postFiles("/gm/1/content/resources", nil, "files", []uploadFile{
		{name: "rules.txt", data: "rules v2"},
	}).want(t, http.StatusOK, "/gm/1/content?notice=resource-replaced", "rules.txt", "(v2)")
	workPage := gm1.postFiles("/gm/1/content/working", nil, "files", []uploadFile{
		{name: "gm-notes.txt", data: "private gm notes"},
	})
	workPage.want(t, http.StatusOK, "/gm/1/content?notice=working-uploaded", "gm-notes.txt")
	workIDMatch := regexp.MustCompile(`action="/gm/1/content/working/(\d+)/delete"`).FindStringSubmatch(workPage.body)
	if workIDMatch == nil {
		t.Fatal("missing working file delete form")
	}
	gmWorkingID := workIDMatch[1]

	// Player views /games/1/resources: sees rules.txt (v2) and guide.html, NEVER gm-notes.txt.
	pRes := morgan.get("/games/1/resources")
	pRes.want(t, http.StatusOK, "/games/1/resources", "Rules and reference", "rules.txt", "(v2)", "guide.html")
	if strings.Contains(pRes.body, "gm-notes.txt") {
		t.Error("GM working file leaked onto player resources page")
	}
	resLinks := regexp.MustCompile(`href="/games/1/resources/(\d+)/download"`).FindAllStringSubmatch(pRes.body, -1)
	if len(resLinks) != 2 {
		t.Fatalf("expected 2 resource download links, got %v", resLinks)
	}
	// Sorted alphabetically: guide.html first, rules.txt second.
	htmlRes := morgan.get("/games/1/resources/" + resLinks[0][1] + "/download")
	htmlRes.want(t, http.StatusOK, "/games/1/resources/"+resLinks[0][1]+"/download", "<script>x()</script>")
	if ct := htmlRes.header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("HTML resource Content-Type = %q, want application/octet-stream", ct)
	}
	morgan.get("/games/1/resources/"+resLinks[1][1]+"/download").
		want(t, http.StatusOK, "/games/1/resources/"+resLinks[1][1]+"/download", "rules v2")
	morgan.get("/games/1/resources/"+gmWorkingID+"/download").
		want(t, http.StatusNotFound, "/games/1/resources/"+gmWorkingID+"/download")

	// Run Turn 17 through open -> orders -> lock -> report staging -> publish + open Turn 2.
	gm1.post("/gm/1/turns/new", "label", "17").want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-created")
	gm1.post("/gm/1/turns/1/open").want(t, http.StatusOK, "/gm/1?notice=turn-opened")
	morgan.postFiles("/games/1/orders", map[string]string{"position_id": "1", "turn_id": "1"}, "files", []uploadFile{
		{name: "orders-17.txt", data: "morgan orders 17"},
	}).want(t, http.StatusOK, "/games/1?notice=orders-uploaded")
	casey.postFiles("/games/1/orders", map[string]string{"position_id": "2", "turn_id": "1"}, "files", []uploadFile{
		{name: "orders-17.txt", data: "casey orders 17"},
	}).want(t, http.StatusOK, "/games/1?notice=orders-uploaded")
	gm1.post("/gm/1/turns/1/lock").want(t, http.StatusOK, "/gm/1/turns/1?notice=turn-locked")

	repZIP := makeTestReportZIP(t, map[string]string{
		"reports/104/report-17.txt": "morgan report 17",
		"reports/106/report-17.txt": "casey report 17",
		"shared/newsletter-17.txt":  "shared news 17",
	})
	prev := gm1.postFiles("/gm/1/turns/1/import/zip", nil, "archive", []uploadFile{{name: "r.zip", data: repZIP}})
	tok := regexp.MustCompile(`name="import_token" value="([0-9a-f]{32})"`).FindStringSubmatch(prev.body)[1]
	gm1.post("/gm/1/turns/1/import/confirm", "import_token", tok).
		want(t, http.StatusOK, "/gm/1/turns/1/staged?notice=reports-imported")
	gm1.post("/gm/1/turns/1/publish", "open_next", "1").
		want(t, http.StatusOK, "/gm/1?notice=turn-published-next")

	// Player browses Turn history and Turn 17 detail, hides a file, verifies GM archive retains it, then restores.
	morgan.get("/games/1/history").want(t, http.StatusOK, "/games/1/history", "Turn 17", "1 file", "2 files", "Download complete history")
	turnHist := morgan.get("/games/1/history/1")
	turnHist.want(t, http.StatusOK, "/games/1/history/1", "Submitted orders", "orders-17.txt", "Processed", "report-17.txt", "newsletter-17.txt")
	hideForms := regexp.MustCompile(`action="/games/1/history/1/files/(\d+)/hide"`).FindAllStringSubmatch(turnHist.body, -1)
	if len(hideForms) != 2 {
		t.Fatalf("expected 2 hideable files (1 order + 1 private report), got %v", hideForms)
	}
	morgan.post("/games/1/history/1/files/"+hideForms[0][1]+"/hide").
		want(t, http.StatusOK, "/games/1/history/1?notice=file-hidden", "1 file is hidden from your listing", "Restore hidden files")

	// GM single-turn archive STILL includes the player-hidden order AND all positions' reports.
	gmTurnZIP := gm1.get("/gm/1/turns/1/download")
	if gmTurnZIP.status != http.StatusOK || gmTurnZIP.header.Get("Content-Type") != "application/zip" {
		t.Fatalf("GM turn archive status=%d ct=%q", gmTurnZIP.status, gmTurnZIP.header.Get("Content-Type"))
	}
	gmZR, err := zip.NewReader(strings.NewReader(gmTurnZIP.body), int64(len(gmTurnZIP.body)))
	if err != nil {
		t.Fatalf("GM turn archive invalid zip: %v", err)
	}
	gmTurnNames := make(map[string]bool)
	for _, zf := range gmZR.File {
		gmTurnNames[zf.Name] = true
	}
	for _, want := range []string{
		"olympia-g4-turn-001/manifest.json",
		"olympia-g4-turn-001/orders/104/orders-17.txt",
		"olympia-g4-turn-001/orders/106/orders-17.txt",
		"olympia-g4-turn-001/reports/104/report-17.txt",
		"olympia-g4-turn-001/reports/106/report-17.txt",
		"olympia-g4-turn-001/shared/newsletter-17.txt",
	} {
		if !gmTurnNames[want] {
			t.Errorf("GM turn archive missing %q", want)
		}
	}

	// Player restores hidden files and downloads both single-turn and complete history ZIPs.
	morgan.post("/games/1/history/1/unhide").
		want(t, http.StatusOK, "/games/1/history/1?notice=file-unhidden", "orders-17.txt")

	pHistZIP := morgan.get("/games/1/history/archive")
	if pHistZIP.status != http.StatusOK || pHistZIP.header.Get("Content-Type") != "application/zip" {
		t.Fatalf("player history archive status=%d ct=%q", pHistZIP.status, pHistZIP.header.Get("Content-Type"))
	}
	pZR, err := zip.NewReader(strings.NewReader(pHistZIP.body), int64(len(pHistZIP.body)))
	if err != nil {
		t.Fatalf("player history invalid zip: %v", err)
	}
	pNames := make(map[string]bool)
	for _, zf := range pZR.File {
		pNames[zf.Name] = true
	}
	for _, want := range []string{
		"olympia-g4-history/manifest.json",
		"olympia-g4-history/resources/rules.txt",
		"olympia-g4-history/turn-001/orders/104/orders-17.txt",
		"olympia-g4-history/turn-001/reports/104/report-17.txt",
		"olympia-g4-history/turn-001/shared/newsletter-17.txt",
	} {
		if !pNames[want] {
			t.Errorf("player history archive missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"olympia-g4-history/gm_working/gm-notes.txt",
		"olympia-g4-history/turn-001/orders/106/orders-17.txt",
		"olympia-g4-history/turn-001/reports/106/report-17.txt",
	} {
		if pNames[forbidden] {
			t.Errorf("player history archive leaked %q", forbidden)
		}
	}

	// GM complete history archive includes gm_working, resources, and all positions' turns.
	gmHistZIP := gm1.get("/gm/1/history/download")
	if gmHistZIP.status != http.StatusOK || gmHistZIP.header.Get("Content-Type") != "application/zip" {
		t.Fatalf("GM history archive status=%d ct=%q", gmHistZIP.status, gmHistZIP.header.Get("Content-Type"))
	}
	gmHistZR, err := zip.NewReader(strings.NewReader(gmHistZIP.body), int64(len(gmHistZIP.body)))
	if err != nil {
		t.Fatalf("GM history invalid zip: %v", err)
	}
	gmHistNames := make(map[string]bool)
	for _, zf := range gmHistZR.File {
		gmHistNames[zf.Name] = true
	}
	for _, want := range []string{
		"olympia-g4-history/manifest.json",
		"olympia-g4-history/resources/rules.txt",
		"olympia-g4-history/gm_working/gm-notes.txt",
		"olympia-g4-history/turn-001/reports/106/report-17.txt",
	} {
		if !gmHistNames[want] {
			t.Errorf("GM history archive missing %q", want)
		}
	}
}

func TestOnlyLoginAllowsPasswordManagers(t *testing.T) {
	paths, err := fs.Glob(assets, "templates/pages/*.gohtml")
	if err != nil {
		t.Fatal(err)
	}
	inputTag := regexp.MustCompile(`<input\b[^>]*>`)
	typeAttr := regexp.MustCompile(`\btype="([^"]+)"`)
	required := []string{
		`autocomplete="off"`,
		`data-1p-ignore`,
		`data-lpignore="true"`,
		`data-bwignore="true"`,
		`data-protonpass-ignore="true"`,
		`data-form-type="other"`,
	}

	for _, path := range paths {
		raw, err := fs.ReadFile(assets, path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if path == "templates/pages/login.gohtml" {
			if !strings.Contains(text, `autocomplete="username"`) || !strings.Contains(text, `autocomplete="current-password"`) {
				t.Errorf("%s: login page should allow password managers", path)
			}
			continue
		}
		for _, tag := range inputTag.FindAllString(text, -1) {
			if m := typeAttr.FindStringSubmatch(tag); m != nil && (m[1] == "hidden" || m[1] == "checkbox" || m[1] == "radio" || m[1] == "file" || m[1] == "submit") {
				continue
			}
			for _, attr := range required {
				if !strings.Contains(tag, attr) {
					t.Errorf("%s: input %s missing %s", path, tag, attr)
				}
			}
		}
	}
}

func TestOperationsAuditStorageSettingsAndCLI(t *testing.T) {
	s := newSite(t)
	ctx := t.Context()

	// Bootstrap admin and a non-admin GM/player.
	adminB := s.browser()
	adminTok := s.invite("ops-admin@example.com", true)
	p := adminB.post("/invitations/accept",
		"token", adminTok, "display_name", "Ops Admin", "password", "password123", "confirm", "password123")
	if p.status != http.StatusOK || !strings.HasPrefix(p.path, "/dashboard") {
		t.Fatalf("admin accept = %d %s", p.status, p.path)
	}

	gmB := s.browser()
	gmTok := s.invite("ops-gm@example.com", false)
	p = gmB.post("/invitations/accept",
		"token", gmTok, "display_name", "Ops GM", "password", "password123", "confirm", "password123")
	if p.status != http.StatusOK {
		t.Fatalf("gm accept = %d %s", p.status, p.path)
	}

	// Non-admin is forbidden from operational admin routes.
	for _, path := range []string{"/admin/storage", "/admin/audit", "/admin/audit/export", "/admin/settings"} {
		if r := gmB.get(path); r.status != http.StatusForbidden {
			t.Errorf("non-admin GET %s = %d, want 403", path, r.status)
		}
	}
	if r := gmB.post("/admin/storage/purge"); r.status != http.StatusForbidden {
		t.Errorf("non-admin POST /admin/storage/purge = %d, want 403", r.status)
	}

	// Create a game and assign GM.
	p = adminB.post("/admin/games/new", "name", "Westmarch", "slug", "westmarch")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=game-created") {
		t.Fatalf("create game = %d %s", p.status, p.path)
	}
	p = adminB.post("/admin/roles/gamemasters/assign", "game_id", "1", "email", "ops-gm@example.com")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=gm-assigned") {
		t.Fatalf("assign gm = %d %s", p.status, p.path)
	}

	// GM uploads a resource, replaces it (leaving soft-deleted v1), and we verify /admin/storage.
	p = gmB.postFiles("/gm/1/content/resources", nil, "files", []uploadFile{
		{name: "rules.txt", data: strings.Repeat("a", 60)},
	})
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=resource-uploaded") {
		t.Fatalf("upload resource v1 = %d %s", p.status, p.path)
	}
	p = gmB.postFiles("/gm/1/content/resources", nil, "files", []uploadFile{
		{name: "rules.txt", data: strings.Repeat("b", 40)},
	})
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=resource-replaced") {
		t.Fatalf("upload resource v2 = %d %s", p.status, p.path)
	}

	// Admin overview shows storage card and link to audit log.
	ov := adminB.get("/admin")
	if ov.status != http.StatusOK || !strings.Contains(ov.body, "100 B") || !strings.Contains(ov.body, "/admin/audit") {
		t.Fatalf("admin overview missing storage/audit: %d", ov.status)
	}

	// Admin storage page shows usage, updates defaults (retention=0 days), sets per-game quota, and purges.
	st := adminB.get("/admin/storage")
	if st.status != http.StatusOK || !strings.Contains(st.body, "Westmarch") || !strings.Contains(st.body, "100 B") {
		t.Fatalf("admin storage = %d", st.status)
	}
	p = adminB.post("/admin/storage/defaults",
		"max_upload_mb", "25", "default_game_quota_mb", "2048", "deleted_file_retention_days", "0")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=storage-defaults-saved") {
		t.Fatalf("save storage defaults = %d %s", p.status, p.path)
	}
	p = adminB.post("/admin/storage/games/1/quota", "quota_mb", "100")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=game-quota-saved") {
		t.Fatalf("save game quota = %d %s", p.status, p.path)
	}
	p = adminB.post("/admin/storage/purge")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=storage-purged") {
		t.Fatalf("purge storage = %d %s", p.status, p.path)
	}
	// Purged v1 file (id=1) returns 410 Gone when GM tries to download it.
	dlPurged := gmB.get("/gm/1/files/1/download")
	if dlPurged.status != http.StatusGone {
		t.Errorf("download purged file = %d, want 410", dlPurged.status)
	}

	// Tighten game quota in DB to 50 bytes (40 bytes currently used) and verify GM upload > 10 bytes is rejected.
	if err := s.srv.db.Tx(ctx, func(conn *sqlite.Conn) error {
		return store.Exec(conn, `UPDATE games SET quota_bytes = 50 WHERE id = 1`)
	}); err != nil {
		t.Fatal(err)
	}
	p = gmB.postFiles("/gm/1/content/resources", nil, "files", []uploadFile{
		{name: "big.txt", data: strings.Repeat("z", 20)},
	})
	if p.status != http.StatusUnprocessableEntity || !strings.Contains(p.body, "storage quota") {
		t.Fatalf("over-quota upload = %d, want 422 with quota error", p.status)
	}

	// Admin site settings: update site name & invitation defaults; confirm site name renders everywhere.
	setPage := adminB.get("/admin/settings")
	if setPage.status != http.StatusOK || !strings.Contains(setPage.body, "mg.example.com") {
		t.Fatalf("admin settings = %d", setPage.status)
	}
	p = adminB.post("/admin/settings",
		"site_name", "Olympia Post Office",
		"invitation_lifetime_days", "14",
		"reset_lifetime_minutes", "90")
	if p.status != http.StatusOK || !strings.Contains(p.path, "notice=site-settings-saved") {
		t.Fatalf("save site settings = %d %s", p.status, p.path)
	}
	if !strings.Contains(p.body, "Olympia Post Office") {
		t.Errorf("updated site name not shown in layout")
	}
	invPage := adminB.get("/admin/invitations")
	if !strings.Contains(invPage.body, `value="14"`) {
		t.Errorf("admin invitations page did not adopt new default invitation lifetime 14")
	}

	// Admin audit log: list, filter, CSV export, JSON export.
	au := adminB.get("/admin/audit")
	if au.status != http.StatusOK || !strings.Contains(au.body, "Site settings updated") || !strings.Contains(au.body, "Deleted files purged") {
		t.Fatalf("admin audit = %d", au.status)
	}
	auFiltered := adminB.get("/admin/audit?action=storage.")
	if auFiltered.status != http.StatusOK || !strings.Contains(auFiltered.body, "<code>storage.purge</code>") || strings.Contains(auFiltered.body, "<code>settings.update</code>") {
		t.Fatalf("filtered audit failed: %d", auFiltered.status)
	}

	csvResp := adminB.get("/admin/audit/export?format=csv&action=storage.")
	if csvResp.status != http.StatusOK || !strings.HasPrefix(csvResp.header.Get("Content-Type"), "text/csv") {
		t.Fatalf("audit csv export = %d %s", csvResp.status, csvResp.header.Get("Content-Type"))
	}
	rows, err := csv.NewReader(strings.NewReader(csvResp.body)).ReadAll()
	if err != nil || len(rows) < 4 {
		t.Fatalf("audit csv rows = %d, err = %v", len(rows), err)
	}

	jsonResp := adminB.get("/admin/audit/export?format=json&action=settings.")
	if jsonResp.status != http.StatusOK || !strings.HasPrefix(jsonResp.header.Get("Content-Type"), "application/json") {
		t.Fatalf("audit json export = %d %s", jsonResp.status, jsonResp.header.Get("Content-Type"))
	}
	var exported []map[string]any
	if err := json.Unmarshal([]byte(jsonResp.body), &exported); err != nil || len(exported) != 1 {
		t.Fatalf("audit json decode = %v, len=%d", err, len(exported))
	}

	// CLI commands: backup, verify-backup, restore, purge.
	backupDir := t.TempDir()
	outArchive := filepath.Join(backupDir, "test-backup.tar.gz")
	if err := backupCmd(ctx, config{filesDir: s.filesDir}, s.srv.db, []string{"-out", outArchive}); err != nil {
		t.Fatalf("backupCmd: %v", err)
	}
	if err := verifyBackupCmd(ctx, []string{"-file", outArchive}); err != nil {
		t.Fatalf("verifyBackupCmd: %v", err)
	}
	restoreCfg := config{
		database: filepath.Join(t.TempDir(), "restored.db"),
		filesDir: filepath.Join(t.TempDir(), "restored-files"),
	}
	if err := restoreCmd(ctx, restoreCfg, []string{"-file", outArchive}); err != nil {
		t.Fatalf("restoreCmd: %v", err)
	}
	if err := purgeCmd(ctx, config{filesDir: s.filesDir}, s.srv.db, []string{"-dry-run"}); err != nil {
		t.Errorf("purgeCmd -dry-run: %v", err)
	}
}

func TestNoInlineStylesOrScripts(t *testing.T) {
	paths, err := fs.Glob(assets, "templates/**/*.gohtml")
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, "templates/layout.gohtml")
	scriptTag := regexp.MustCompile(`<script\b([^>]*)>([\s\S]*?)</script>`)
	for _, path := range paths {
		raw, err := fs.ReadFile(assets, path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		lower := strings.ToLower(text)
		if strings.Contains(lower, " style=") || strings.Contains(lower, "<style") {
			t.Errorf("%s contains inline style forbidden by CSP", path)
		}
		for _, m := range scriptTag.FindAllStringSubmatch(lower, -1) {
			attrs, body := m[1], strings.TrimSpace(m[2])
			if body != "" || !strings.Contains(attrs, `src="/static/`) {
				t.Errorf("%s contains inline or non-self script forbidden by CSP", path)
			}
		}
	}
}
