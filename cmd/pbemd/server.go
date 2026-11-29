// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/store"
	"github.com/mdhender/pbem/internal/turns"
)

//go:embed templates static
var assets embed.FS

// sessionCookie holds the session token. The token is the only thing in it.
const sessionCookie = "pbem_session"

// maxFormBytes bounds the body of every form post in this milestone.
const maxFormBytes = 64 << 10

// notices are the messages a redirect may ask the next page to show, keyed by
// the ?notice= value. Only these fixed strings are ever displayed.
var notices = map[string]string{
	"reset-done":          "Your password has been changed. Sign in with the new password.",
	"password-changed":    "Your password has been changed. Your other sessions were signed out.",
	"profile-saved":       "Your profile has been saved.",
	"session-revoked":     "That session has been signed out.",
	"sessions-revoked":    "Your other sessions have been signed out.",
	"invitation-accepted": "Invitation accepted.",
	"invitation-revoked":  "The invitation has been revoked.",
	"account-saved":       "Account changes have been saved.",
	"account-suspended":   "The account has been suspended and its active sessions have been signed out.",
	"reset-sent":          "A password reset link has been emailed to the account.",
	"game-created":        "The game has been created.",
	"game-saved":          "Game changes have been saved.",
	"admin-granted":       "Site administrator role granted.",
	"admin-revoked":       "Site administrator role revoked.",
	"gm-assigned":         "Gamemaster assigned.",
	"gm-revoked":          "Gamemaster role revoked.",
	"position-created":    "The position has been created.",
	"position-saved":      "Position changes have been saved.",
	"position-retired":    "The position has been retired, its current assignment ended, and any pending invitation revoked.",
	"position-assigned":   "Position control has been updated.",
	"position-unassigned": "The position is now unassigned.",
	"player-retired":      "The player has been retired. Their current position assignments were ended, and their history remains read-only.",
	"player-reactivated":  "The player membership has been reactivated.",
	"turn-created":        "The turn has been created as a draft.",
	"turn-saved":          "Turn changes have been saved.",
	"turn-opened":         "The turn is now open and accepting orders.",
	"turn-locked":         "The turn has been locked. Player orders are now frozen.",
	"turn-reopened":       "The turn has been reopened. This action was recorded in the audit log.",
	"turn-published":      "Turn results have been published.",
	"turn-published-next": "Turn results have been published and the next turn is now open.",
	"turn-archived":       "The turn has been archived.",
	"settings-saved":      "Game settings have been saved.",
	"orders-uploaded":     "Your orders have been received.",
	"orders-replaced":     "Your orders have been updated. Earlier versions with the same filename were replaced.",
	"order-deleted":       "The order file has been removed from your current submission.",
	"reports-imported":    "Reports have been staged. Players cannot see them until you publish the turn.",
	"reports-staged":      "Report files have been staged. Players cannot see them until you publish the turn.",
	"staged-removed":      "The staged report has been removed.",
	"import-cancelled":    "The pending report import was cancelled. No files were staged.",
	"report-corrected":    "The corrected report has been published as a new version.",
	"resource-uploaded":   "Game resources have been uploaded.",
	"resource-replaced":   "Game resources have been updated. Earlier files with the same name were replaced.",
	"resource-deleted":    "The game resource has been removed.",
	"working-uploaded":    "GM working files have been uploaded.",
	"working-replaced":    "GM working files have been updated. Earlier files with the same name were replaced.",
	"working-deleted":     "The GM working file has been removed.",
	"file-hidden":              "The file has been hidden from your listing. The gamemaster's historical record is unchanged.",
	"file-unhidden":            "Hidden files for this turn have been restored to your listing.",
	"storage-defaults-saved":   "Storage and retention defaults have been saved.",
	"game-quota-saved":         "Game storage quota has been updated.",
	"storage-purged":           "Expired soft-deleted files have been purged from disk.",
	"storage-nothing-to-purge": "No soft-deleted files were past the retention period.",
	"site-settings-saved":      "Site settings have been saved.",
	"token-revoked":            "The API token has been revoked.",
}

type tab struct {
	Label  string
	Path   string
	Active bool
}

func adminTabs(activePath string) []tab {
	tabs := []tab{
		{Label: "Overview", Path: "/admin"},
		{Label: "Accounts", Path: "/admin/accounts"},
		{Label: "Games", Path: "/admin/games"},
		{Label: "Roles", Path: "/admin/roles"},
		{Label: "Invitations", Path: "/admin/invitations"},
		{Label: "Storage", Path: "/admin/storage"},
		{Label: "Audit", Path: "/admin/audit"},
		{Label: "Settings", Path: "/admin/settings"},
	}
	for i := range tabs {
		tabs[i].Active = tabs[i].Path == activePath
	}
	return tabs
}

// view is the data passed to every template.
type view struct {
	Title    string
	SiteName string
	Version  string
	Account  *auth.Account // nil when signed out
	Tabs     []tab
	Notice   string
	Error    string
	Data     any
}

type options struct {
	db          *store.Store
	auth        *auth.Service
	adminSvc    *admin.Service
	memberSvc   *membership.Service
	turnSvc     *turns.Service
	fileSvc     *files.Service
	version     string
	secure      bool // the public URL is https, so cookies are marked Secure
	mailEnabled bool
	emailInfo   emailInfo
	publicURL   string
}

type server struct {
	options
	handler   http.Handler
	templates map[string]*template.Template
	logins       *limiter // failed sign-ins, by client and email address
	resets       *limiter // reset requests, by client
	resetTokens  *limiter // invalid password-reset token submissions, by client
	apiAuthFails *limiter // failed /api/v1/ Bearer auth attempts, by client

	// background runs work that must not delay the response. Tests replace
	// it to run the work inline.
	background func(func())
}

// current is the signed-in state of a request.
type current struct {
	account   auth.Account
	sessionID int64
	token     string
}

type currentKey struct{}

// signedIn returns the request's session, or nil when signed out.
func signedIn(r *http.Request) *current {
	cur, _ := r.Context().Value(currentKey{}).(*current)
	return cur
}

func newServer(opts options) (*server, error) {
	s := &server{
		options:    opts,
		templates:  make(map[string]*template.Template),
		logins:       newLimiter(5, 15*time.Minute),
		resets:       newLimiter(10, 15*time.Minute),
		resetTokens:  newLimiter(10, 15*time.Minute),
		apiAuthFails: newLimiter(20, 15*time.Minute),
		background: func(fn func()) { go fn() },
	}

	layout, err := template.New("layout.gohtml").
		Funcs(template.FuncMap{
			"when":      formatTime,
			"whenInput": formatTimeInput,
			"bytes":     formatBytes,
			"join":      strings.Join,
		}).
		ParseFS(assets, "templates/layout.gohtml")
	if err != nil {
		return nil, err
	}
	pages, err := fs.Glob(assets, "templates/pages/*.gohtml")
	if err != nil {
		return nil, err
	}
	for _, path := range pages {
		t, err := template.Must(layout.Clone()).ParseFS(assets, path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		name := strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ".gohtml")
		s.templates[name] = t
	}

	static, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /{$}", s.index)

	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /signed-out", s.page("signed-out", "Signed out"))
	mux.HandleFunc("GET /password/reset", s.page("reset", "Reset password"))
	mux.HandleFunc("POST /password/reset", s.requestReset)
	mux.HandleFunc("GET /password/new", s.newPasswordForm)
	mux.HandleFunc("POST /password/new", s.newPassword)
	mux.HandleFunc("GET /invitations/accept", s.acceptForm)
	mux.HandleFunc("POST /invitations/accept", s.accept)

	mux.HandleFunc("GET /dashboard", s.account(s.dashboard))
	mux.HandleFunc("GET /account", s.account(s.profileForm))
	mux.HandleFunc("POST /account", s.account(s.profile))
	mux.HandleFunc("GET /account/password", s.account(s.page("change-password", "Change password")))
	mux.HandleFunc("POST /account/password", s.account(s.changePassword))
	mux.HandleFunc("GET /account/sessions", s.account(s.sessions))
	mux.HandleFunc("POST /account/sessions/revoke", s.account(s.revokeSession))
	mux.HandleFunc("POST /account/sessions/revoke-others", s.account(s.revokeOtherSessions))
	mux.HandleFunc("GET /account/tokens", s.account(s.apiTokens))
	mux.HandleFunc("POST /account/tokens", s.account(s.createAPIToken))
	mux.HandleFunc("POST /account/tokens/revoke", s.account(s.revokeAPIToken))

	mux.HandleFunc("GET /admin", s.admin(s.adminOverview))
	mux.HandleFunc("GET /admin/accounts", s.admin(s.adminAccounts))
	mux.HandleFunc("GET /admin/accounts/{id}", s.admin(s.adminAccountForm))
	mux.HandleFunc("POST /admin/accounts/{id}", s.admin(s.adminAccountUpdate))
	mux.HandleFunc("GET /admin/accounts/{id}/reset", s.admin(s.adminAccountResetForm))
	mux.HandleFunc("POST /admin/accounts/{id}/reset", s.admin(s.adminAccountReset))
	mux.HandleFunc("GET /admin/games", s.admin(s.adminGames))
	mux.HandleFunc("GET /admin/games/new", s.admin(s.adminGameNewForm))
	mux.HandleFunc("POST /admin/games/new", s.admin(s.adminGameCreate))
	mux.HandleFunc("GET /admin/games/{id}", s.admin(s.adminGameForm))
	mux.HandleFunc("POST /admin/games/{id}", s.admin(s.adminGameUpdate))
	mux.HandleFunc("GET /admin/roles", s.admin(s.adminRoles))
	mux.HandleFunc("POST /admin/roles/administrators/grant", s.admin(s.adminGrantAdmin))
	mux.HandleFunc("POST /admin/roles/administrators/revoke", s.admin(s.adminRevokeAdmin))
	mux.HandleFunc("POST /admin/roles/gamemasters/assign", s.admin(s.adminAssignGM))
	mux.HandleFunc("POST /admin/roles/gamemasters/revoke", s.admin(s.adminRevokeGM))
	mux.HandleFunc("GET /admin/invitations", s.admin(s.invitations))
	mux.HandleFunc("POST /admin/invitations", s.admin(s.createInvitation))
	mux.HandleFunc("POST /admin/invitations/revoke", s.admin(s.revokeInvitation))
	mux.HandleFunc("POST /admin/invitations/reissue", s.admin(s.reissueInvitation))
	mux.HandleFunc("GET /admin/storage", s.admin(s.adminStorage))
	mux.HandleFunc("POST /admin/storage/defaults", s.admin(s.adminStorageDefaults))
	mux.HandleFunc("POST /admin/storage/games/{id}/quota", s.admin(s.adminGameQuota))
	mux.HandleFunc("POST /admin/storage/purge", s.admin(s.adminStoragePurge))
	mux.HandleFunc("GET /admin/audit", s.admin(s.adminAudit))
	mux.HandleFunc("GET /admin/audit/export", s.admin(s.adminAuditExport))
	mux.HandleFunc("GET /admin/settings", s.admin(s.adminSettings))
	mux.HandleFunc("POST /admin/settings", s.admin(s.adminSettingsUpdate))

	mux.HandleFunc("GET /games/{id}", s.account(s.playerGame))
	mux.HandleFunc("POST /games/{id}/orders", s.account(s.playerUploadOrders))
	mux.HandleFunc("GET /games/{id}/orders/{fileID}/download", s.account(s.playerDownloadOrder))
	mux.HandleFunc("GET /games/{id}/orders/{fileID}/delete", s.account(s.playerDeleteOrderForm))
	mux.HandleFunc("POST /games/{id}/orders/{fileID}/delete", s.account(s.playerDeleteOrder))
	mux.HandleFunc("GET /games/{id}/reports/{fileID}/download", s.account(s.playerDownloadReport))
	mux.HandleFunc("GET /games/{id}/history", s.account(s.playerHistory))
	mux.HandleFunc("GET /games/{id}/history/archive", s.account(s.playerHistoryArchiveDownload))
	mux.HandleFunc("GET /games/{id}/history/{turnID}", s.account(s.playerHistoryTurn))
	mux.HandleFunc("GET /games/{id}/history/{turnID}/archive", s.account(s.playerTurnArchiveDownload))
	mux.HandleFunc("POST /games/{id}/history/{turnID}/files/{fileID}/hide", s.account(s.playerHideFile))
	mux.HandleFunc("POST /games/{id}/history/{turnID}/unhide", s.account(s.playerUnhideTurnFiles))
	mux.HandleFunc("GET /games/{id}/resources", s.account(s.playerResources))
	mux.HandleFunc("GET /games/{id}/resources/{fileID}/download", s.account(s.playerDownloadResource))

	mux.HandleFunc("GET /gm/{id}", s.account(s.gmDashboard))
	mux.HandleFunc("GET /gm/{id}/history/download", s.account(s.gmHistoryArchiveDownload))
	mux.HandleFunc("GET /gm/{id}/content", s.account(s.gmContent))
	mux.HandleFunc("POST /gm/{id}/content/resources", s.account(s.gmUploadResources))
	mux.HandleFunc("POST /gm/{id}/content/resources/{fileID}/delete", s.account(s.gmDeleteResource))
	mux.HandleFunc("POST /gm/{id}/content/working", s.account(s.gmUploadWorking))
	mux.HandleFunc("POST /gm/{id}/content/working/{fileID}/delete", s.account(s.gmDeleteWorking))
	mux.HandleFunc("GET /gm/{id}/turns", s.account(s.gmTurns))
	mux.HandleFunc("GET /gm/{id}/turns/new", s.account(s.gmTurnNewForm))
	mux.HandleFunc("POST /gm/{id}/turns/new", s.account(s.gmTurnCreate))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}", s.account(s.gmTurnDetail))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}", s.account(s.gmTurnUpdate))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/download", s.account(s.gmTurnArchiveDownload))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/positions/{posID}", s.account(s.gmSubmissionDetail))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/export", s.account(s.gmExportOrders))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/export/download", s.account(s.gmExportOrdersDownload))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/import", s.account(s.gmImportReportsForm))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/import/zip", s.account(s.gmImportReportsZIP))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/import/confirm", s.account(s.gmImportReportsConfirm))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/import/cancel", s.account(s.gmImportReportsCancel))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/import/file", s.account(s.gmStageReportFiles))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/staged", s.account(s.gmStagedReports))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/staged/{fileID}/delete", s.account(s.gmDeleteStagedReport))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/reports/{fileID}/correct", s.account(s.gmCorrectReportForm))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/reports/{fileID}/correct", s.account(s.gmCorrectReport))
	mux.HandleFunc("GET /gm/{id}/files/{fileID}/download", s.account(s.gmDownloadFile))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/open", s.account(s.gmTurnOpen))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/lock", s.account(s.gmTurnLockForm))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/lock", s.account(s.gmTurnLock))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/reopen", s.account(s.gmTurnReopenForm))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/reopen", s.account(s.gmTurnReopen))
	mux.HandleFunc("GET /gm/{id}/turns/{turnID}/publish", s.account(s.gmTurnPublishForm))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/publish", s.account(s.gmTurnPublish))
	mux.HandleFunc("POST /gm/{id}/turns/{turnID}/archive", s.account(s.gmTurnArchive))
	mux.HandleFunc("GET /gm/{id}/settings", s.account(s.gmSettingsForm))
	mux.HandleFunc("POST /gm/{id}/settings", s.account(s.gmSettingsUpdate))
	mux.HandleFunc("GET /gm/{id}/players", s.account(s.gmPlayers))
	mux.HandleFunc("GET /gm/{id}/players/invite", s.account(s.gmInviteForm))
	mux.HandleFunc("POST /gm/{id}/players/invite", s.account(s.gmInviteCreate))
	mux.HandleFunc("POST /gm/{id}/invitations/revoke", s.account(s.gmRevokeInvitation))
	mux.HandleFunc("POST /gm/{id}/invitations/reissue", s.account(s.gmReissueInvitation))
	mux.HandleFunc("GET /gm/{id}/positions/new", s.account(s.gmPositionNewForm))
	mux.HandleFunc("POST /gm/{id}/positions/new", s.account(s.gmPositionCreate))
	mux.HandleFunc("GET /gm/{id}/positions/{posID}", s.account(s.gmPositionForm))
	mux.HandleFunc("POST /gm/{id}/positions/{posID}", s.account(s.gmPositionUpdate))
	mux.HandleFunc("POST /gm/{id}/positions/{posID}/assign", s.account(s.gmPositionAssign))
	mux.HandleFunc("POST /gm/{id}/players/{memberID}/retire", s.account(s.gmPlayerRetire))
	mux.HandleFunc("POST /gm/{id}/players/{memberID}/reactivate", s.account(s.gmPlayerReactivate))

	// Authenticated HTTP API v1 (Bearer API token only; never session cookies).
	mux.HandleFunc("GET /api/v1/whoami", s.apiAuth(s.apiWhoAmI))
	mux.HandleFunc("GET /api/v1/games", s.apiAuth(s.apiGames))
	mux.HandleFunc("GET /api/v1/games/{game}/turns", s.apiAuth(s.apiTurns))
	mux.HandleFunc("POST /api/v1/games/{game}/turns", s.apiAuth(s.apiTurnCreate))
	mux.HandleFunc("GET /api/v1/games/{game}/turns/{turn}", s.apiAuth(s.apiTurnDetail))
	mux.HandleFunc("POST /api/v1/games/{game}/turns/{turn}/open", s.apiAuth(s.apiTurnOpen))
	mux.HandleFunc("POST /api/v1/games/{game}/turns/{turn}/lock", s.apiAuth(s.apiTurnLock))
	mux.HandleFunc("POST /api/v1/games/{game}/turns/{turn}/reopen", s.apiAuth(s.apiTurnReopen))
	mux.HandleFunc("GET /api/v1/games/{game}/turns/{turn}/orders.zip", s.apiAuth(s.apiExportOrders))
	mux.HandleFunc("POST /api/v1/games/{game}/turns/{turn}/reports/import", s.apiAuth(s.apiImportReports))
	mux.HandleFunc("POST /api/v1/games/{game}/turns/{turn}/publish", s.apiAuth(s.apiTurnPublish))
	mux.HandleFunc("POST /api/v1/games/{game}/turns/{turn}/archive", s.apiAuth(s.apiTurnArchive))

	mux.HandleFunc("/", s.notFound)

	// Outermost first: headers on every response, then the cross-origin
	// check on every unsafe request, then the session lookup.
	csrf := http.NewCrossOriginProtection()
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.fail(w, r, http.StatusForbidden, "The request came from another site and was refused.")
	}))
	s.handler = s.headers(csrf.Handler(s.loadSession(mux)))
	return s, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// headers sets the security headers. Pages are never cached, because almost
// all of them depend on who is signed in, and never send a referrer, because
// invitation and reset links carry their token in the URL.
func (s *server) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		r.Body = http.MaxBytesReader(w, r.Body, s.requestBodyLimit(r))
		next.ServeHTTP(w, r)
	})
}

func (s *server) requestBodyLimit(r *http.Request) int64 {
	if r.Method != http.MethodPost {
		return maxFormBytes
	}
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/games/") && strings.HasSuffix(p, "/orders"):
		if s.fileSvc != nil {
			return s.fileSvc.EffectiveMaxRequestBytes(r.Context())
		}
		return files.DefaultMaxFileBytes*files.DefaultMaxFilesPerUpload + (1 << 20)
	case strings.HasPrefix(p, "/gm/") && strings.HasSuffix(p, "/import/zip"):
		if s.fileSvc != nil {
			return s.fileSvc.MaxArchiveRequestBytes()
		}
		return files.DefaultMaxArchiveBytes + (1 << 20)
	case strings.HasPrefix(p, "/api/v1/games/") && strings.HasSuffix(p, "/reports/import"):
		if s.fileSvc != nil {
			return s.fileSvc.MaxArchiveRequestBytes()
		}
		return files.DefaultMaxArchiveBytes + (1 << 20)
	case strings.HasPrefix(p, "/gm/") && strings.HasSuffix(p, "/import/file"):
		if s.fileSvc != nil {
			return s.fileSvc.EffectiveMaxRequestBytes(r.Context())
		}
		return files.DefaultMaxFileBytes*files.DefaultMaxFilesPerUpload + (1 << 20)
	case strings.HasPrefix(p, "/gm/") && (strings.HasSuffix(p, "/content/resources") || strings.HasSuffix(p, "/content/working")):
		if s.fileSvc != nil {
			return s.fileSvc.EffectiveMaxRequestBytes(r.Context())
		}
		return files.DefaultMaxFileBytes*files.DefaultMaxFilesPerUpload + (1 << 20)
	case strings.HasPrefix(p, "/gm/") && strings.HasSuffix(p, "/correct"):
		if s.fileSvc != nil {
			return s.fileSvc.EffectiveMaxFileBytes(r.Context()) + (1 << 20)
		}
		return files.DefaultMaxFileBytes + (1 << 20)
	default:
		return maxFormBytes
	}
}

// loadSession resolves the session cookie and attaches the account to the
// request. A cookie that no longer names a live session is cleared.
func (s *server) loadSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err != nil || c.Value == "" || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		acct, sessionID, err := s.auth.Authenticate(r.Context(), c.Value)
		switch {
		case errors.Is(err, auth.ErrNotFound):
			s.clearCookie(w)
		case err != nil:
			s.serverError(w, r, err)
			return
		default:
			cur := &current{account: acct, sessionID: sessionID, token: c.Value}
			r = r.WithContext(context.WithValue(r.Context(), currentKey{}, cur))
		}
		next.ServeHTTP(w, r)
	})
}

// account wraps a handler that needs a signed-in account. Signed-out visitors
// are sent to the sign-in page and brought back afterwards.
func (s *server) account(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if signedIn(r) == nil {
			target := "/login"
			if r.Method == http.MethodGet {
				target += "?next=" + template.URLQueryEscaper(r.URL.RequestURI())
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// admin wraps a handler that needs the site administrator role.
func (s *server) admin(next http.HandlerFunc) http.HandlerFunc {
	return s.account(func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(r).account.Admin {
			s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
			return
		}
		next(w, r)
	})
}

func (s *server) setCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(auth.SessionLifetime / time.Second),
		HttpOnly: true,
		Secure:   s.secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *server) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *server) siteName(ctx context.Context) string {
	if s.adminSvc != nil {
		if ss, err := s.adminSvc.SiteSettings(ctx); err == nil && ss.SiteName != "" {
			return ss.SiteName
		}
	}
	return "PBeM Exchange"
}

// render writes a page. It fills in the title, site name, version, account and
// notice; the caller supplies Error and Data.
func (s *server) render(w http.ResponseWriter, r *http.Request, status int, name, title string, v view) {
	v.Title, v.SiteName, v.Version = title, s.siteName(r.Context()), s.version
	if cur := signedIn(r); cur != nil {
		v.Account = &cur.account
	}
	if v.Notice == "" {
		v.Notice = notices[r.URL.Query().Get("notice")]
	}
	// Render to a buffer so a template error cannot leave a half-written page.
	var buf bytes.Buffer
	if err := s.templates[name].Execute(&buf, v); err != nil {
		log.Printf("pbemd: render %s: %v", name, err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// page returns a handler for a page that needs no data.
func (s *server) page(name, title string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.render(w, r, http.StatusOK, name, title, view{})
	}
}

// fail renders the generic error page with a message safe to show.
func (s *server) fail(w http.ResponseWriter, r *http.Request, status int, message string) {
	s.render(w, r, status, "error", http.StatusText(status), view{Data: map[string]string{"Message": message}})
}

// serverError logs err and shows a message that reveals nothing about it.
func (s *server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("pbemd: %s %s: %v", r.Method, r.URL.Path, err)
	s.fail(w, r, http.StatusInternalServerError, "Something went wrong on our side. Please try again.")
}

func (s *server) notFound(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusNotFound, "not-found", "Page not found", view{})
}

func (s *server) invalidLink(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusGone, "invalid-link", "Invitation or reset link unavailable", view{})
}

// index sends visitors to where they most likely want to be.
func (s *server) index(w http.ResponseWriter, r *http.Request) {
	if signedIn(r) != nil {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// healthz reports whether the server can reach its database.
func (s *server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if err := s.db.Ping(ctx); err != nil {
		log.Printf("pbemd: healthz: %v", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintf(w, "ok %s\n", s.version)
}

// safeNext returns next if it is a path on this site, and "/dashboard"
// otherwise, so that sign-in can never redirect to another site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return "/dashboard"
	}
	return next
}

// clientIP returns the address the request came from. Behind the reverse
// proxy every connection comes from loopback, so the proxy's
// X-Forwarded-For entry is used; from anywhere else that header is ignored,
// because the client controls it.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if _, last, ok := strings.CutLast(r.Header.Get("X-Forwarded-For"), ","); ok {
			return strings.TrimSpace(last)
		} else if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); fwd != "" {
			return fwd
		}
	}
	return host
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.UTC().Format("Jan 2, 2006 15:04 UTC")
}

func formatTimeInput(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04")
}

func formatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.2f GB", float64(n)/(1024*1024*1024))
	}
}
