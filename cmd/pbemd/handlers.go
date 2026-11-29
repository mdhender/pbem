// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/turns"
)

const (
	tooManyAttempts  = "Too many attempts. Wait a few minutes and try again."
	passwordMismatch = "The two passwords do not match."
	resetRequested   = "If an eligible account exists, a reset link has been sent. It works once, for one hour."
)

// userMessage returns the text to show for an error the user can act on, and
// false for anything else, which must be logged and not shown.
func userMessage(err error) (string, bool) {
	if errors.Is(err, mail.ErrNotConfigured) {
		return "Email is not configured, so no message could be sent.", true
	}
	for _, known := range []error{
		auth.ErrInvalidCredentials, auth.ErrPasswordLength, auth.ErrWrongPassword, auth.ErrInvalidEmail,
		auth.ErrDisplayName, auth.ErrAccountExists, auth.ErrAccountSuspended, auth.ErrTooManyResets,
		auth.ErrPositionTaken, auth.ErrPositionRetired, auth.ErrGameArchived,
		auth.ErrInvitationAccepted, auth.ErrTokenLabel, auth.ErrTokenScope, auth.ErrInvalidDays,
		admin.ErrInvalidEmail, admin.ErrDisplayName, admin.ErrEmailTaken, admin.ErrInvalidStatus,
		admin.ErrCannotSuspendSelf, admin.ErrCannotRevokeSelf, admin.ErrLastAdministrator,
		admin.ErrAccountSuspended, admin.ErrAlreadyAdministrator, admin.ErrGameName,
		admin.ErrInvalidSlug, admin.ErrSlugTaken, admin.ErrGameArchived, admin.ErrAlreadyGamemaster,
		admin.ErrSiteName, admin.ErrInvitationDays, admin.ErrResetMinutes,
		admin.ErrMaxUploadMB, admin.ErrQuotaMB, admin.ErrRetentionDays,
		membership.ErrGameArchived, membership.ErrInvalidEmail, membership.ErrInvalidDays,
		membership.ErrInvalidIdentifier, membership.ErrPositionName, membership.ErrIdentifierTaken,
		membership.ErrPositionTaken, membership.ErrPositionRetired, membership.ErrInvitationPending,
		membership.ErrInvitationAccepted,
		membership.ErrInvalidStatus, membership.ErrPlayerRetired, membership.ErrAccountSuspended,
		turns.ErrGameArchived, turns.ErrInvalidLabel, turns.ErrTurnAlreadyOpen,
		turns.ErrInvalidTransition, turns.ErrTurnNotEditable,
		turns.ErrReopenReasonRequired, turns.ErrReopenReasonTooLong,
		files.ErrGameArchived, files.ErrPlayerRetired, files.ErrPositionNotHeld,
		files.ErrNoOpenTurn, files.ErrTurnNotAccepting, files.ErrDeadlinePassed,
		files.ErrNoFiles, files.ErrTooManyFiles, files.ErrTooManyActiveOrders,
		files.ErrInvalidFilename, files.ErrDuplicateFilename, files.ErrFileTooLarge,
		files.ErrOrderImmutable, files.ErrTurnNotLocked, files.ErrTurnNotPublished,
		files.ErrInvalidPosition, files.ErrArchiveTooLarge, files.ErrInvalidArchive,
		files.ErrImportNotFound, files.ErrImportConflict, files.ErrReasonRequired,
		files.ErrReasonTooLong, files.ErrFileNotHideable, files.ErrQuotaExceeded, files.ErrFilePurged,
	} {
		if errors.Is(err, known) {
			msg := known.Error()
			return strings.ToUpper(msg[:1]) + msg[1:] + ".", true
		}
	}
	return "", false
}

// ---- sign in and out ----

type loginData struct {
	Email string
	Next  string
}

func (s *server) loginForm(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if signedIn(r) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "login", "Sign in", view{Data: loginData{Next: next}})
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	email, password := r.PostFormValue("email"), r.PostFormValue("password")
	data := loginData{Email: email, Next: safeNext(r.PostFormValue("next"))}

	key := clientIP(r) + "|" + strings.ToLower(strings.TrimSpace(email))
	if s.logins.blocked(key) {
		s.render(w, r, http.StatusTooManyRequests, "login", "Sign in", view{Error: tooManyAttempts, Data: data})
		return
	}
	token, err := s.auth.Login(r.Context(), email, password, r.UserAgent())
	if errors.Is(err, auth.ErrInvalidCredentials) {
		s.logins.add(key)
		msg, _ := userMessage(err)
		s.render(w, r, http.StatusUnauthorized, "login", "Sign in", view{Error: msg, Data: data})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.logins.reset(key)
	s.setCookie(w, token)
	http.Redirect(w, r, data.Next, http.StatusSeeOther)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if cur := signedIn(r); cur != nil {
		if err := s.auth.Logout(r.Context(), cur.token); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.clearCookie(w)
	http.Redirect(w, r, "/signed-out", http.StatusSeeOther)
}

// ---- password reset ----

// requestReset always answers the same way, whether or not the address has
// an account. The mail is sent in the background so that the response time
// does not give the answer away either.
func (s *server) requestReset(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	ip := clientIP(r)
	if s.resets.blocked(ip) {
		s.render(w, r, http.StatusTooManyRequests, "reset", "Reset password", view{Error: tooManyAttempts})
		return
	}
	s.resets.add(ip)
	s.background(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		defer cancel()
		if err := s.auth.RequestPasswordReset(ctx, email, 0); err != nil {
			log.Printf("pbemd: password reset request: %v", err)
		}
	})
	s.render(w, r, http.StatusOK, "reset", "Reset password", view{Notice: resetRequested})
}

func (s *server) newPasswordForm(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if err := s.auth.CheckResetToken(r.Context(), token); errors.Is(err, auth.ErrInvalidToken) {
		s.invalidLink(w, r)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "new-password", "Choose a new password", view{Data: map[string]string{"Token": token}})
}

func (s *server) newPassword(w http.ResponseWriter, r *http.Request) {
	token, password := r.PostFormValue("token"), r.PostFormValue("password")
	ip := clientIP(r)
	if s.resetTokens.blocked(ip) {
		s.render(w, r, http.StatusTooManyRequests, "new-password", "Choose a new password",
			view{Error: tooManyAttempts, Data: map[string]string{"Token": token}})
		return
	}
	again := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity, "new-password", "Choose a new password",
			view{Error: msg, Data: map[string]string{"Token": token}})
	}
	if password != r.PostFormValue("confirm") {
		again(passwordMismatch)
		return
	}
	err := s.auth.CompleteReset(r.Context(), token, password)
	if errors.Is(err, auth.ErrInvalidToken) {
		s.resetTokens.add(ip)
		s.invalidLink(w, r)
		return
	}
	if msg, ok := userMessage(err); ok {
		again(msg)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.resetTokens.reset(ip)
	// Every session of the account was just ended, including this browser's.
	s.clearCookie(w)
	http.Redirect(w, r, "/login?notice=reset-done", http.StatusSeeOther)
}

// ---- invitations ----

type acceptData struct {
	Invitation  auth.Invitation
	Token       string
	DisplayName string
	Self        string // this page's own address, to return to after signing in
}

func (s *server) acceptForm(w http.ResponseWriter, r *http.Request) {
	s.showAccept(w, r, r.URL.Query().Get("token"), http.StatusOK, "", "")
}

// showAccept renders the acceptance page in whichever of its three forms
// applies: signed in, existing account, or new account.
func (s *server) showAccept(w http.ResponseWriter, r *http.Request, token string, status int, msg, displayName string) {
	inv, err := s.auth.LookupInvitation(r.Context(), token)
	if errors.Is(err, auth.ErrInvalidToken) {
		s.invalidLink(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, "accept-invite", "Accept invitation", view{Error: msg, Data: acceptData{
		Invitation:  inv,
		Token:       token,
		DisplayName: displayName,
		Self:        "/invitations/accept?token=" + url.QueryEscape(token),
	}})
}

func (s *server) accept(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	token := r.PostFormValue("token")
	displayName, password := r.PostFormValue("display_name"), r.PostFormValue("password")
	again := func(status int, msg string) { s.showAccept(w, r, token, status, msg, displayName) }

	inv, err := s.auth.LookupInvitation(ctx, token)
	if errors.Is(err, auth.ErrInvalidToken) {
		s.invalidLink(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	var session string
	switch cur := signedIn(r); {
	case cur != nil:
		err = s.auth.AcceptAsAccount(ctx, token, cur.account.ID)
	case inv.AccountExists:
		key := clientIP(r) + "|" + inv.Email
		if s.logins.blocked(key) {
			again(http.StatusTooManyRequests, tooManyAttempts)
			return
		}
		session, err = s.auth.AcceptWithPassword(ctx, token, password, r.UserAgent())
		if errors.Is(err, auth.ErrInvalidCredentials) {
			s.logins.add(key)
		}
	default:
		if password != r.PostFormValue("confirm") {
			again(http.StatusUnprocessableEntity, passwordMismatch)
			return
		}
		session, err = s.auth.AcceptNewAccount(ctx, token, displayName, password, r.UserAgent())
	}
	if errors.Is(err, auth.ErrInvalidToken) {
		s.invalidLink(w, r)
		return
	}
	if msg, ok := userMessage(err); ok {
		again(http.StatusUnprocessableEntity, msg)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if session != "" {
		s.setCookie(w, session)
	}
	http.Redirect(w, r, "/dashboard?notice=invitation-accepted", http.StatusSeeOther)
}

// ---- signed-in pages ----

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	list, err := s.auth.Memberships(r.Context(), signedIn(r).account.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "dashboard", "My Games", view{Data: map[string]any{"Memberships": list}})
}

func (s *server) profileForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "profile", "My account",
		view{Data: map[string]string{"DisplayName": signedIn(r).account.DisplayName}})
}

func (s *server) profile(w http.ResponseWriter, r *http.Request) {
	name := r.PostFormValue("display_name")
	err := s.auth.UpdateDisplayName(r.Context(), signedIn(r).account.ID, name)
	if msg, ok := userMessage(err); ok {
		s.render(w, r, http.StatusUnprocessableEntity, "profile", "My account",
			view{Error: msg, Data: map[string]string{"DisplayName": name}})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/account?notice=profile-saved", http.StatusSeeOther)
}

func (s *server) changePassword(w http.ResponseWriter, r *http.Request) {
	cur := signedIn(r)
	again := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity, "change-password", "Change password", view{Error: msg})
	}
	password := r.PostFormValue("password")
	if password != r.PostFormValue("confirm") {
		again(passwordMismatch)
		return
	}
	err := s.auth.ChangePassword(r.Context(), cur.account.ID, cur.sessionID, r.PostFormValue("current"), password)
	if msg, ok := userMessage(err); ok {
		again(msg)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/account?notice=password-changed", http.StatusSeeOther)
}

func (s *server) sessions(w http.ResponseWriter, r *http.Request) {
	cur := signedIn(r)
	list, err := s.auth.Sessions(r.Context(), cur.account.ID, cur.sessionID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "sessions", "Active sessions", view{Data: map[string]any{"Sessions": list}})
}

func (s *server) revokeSession(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, "That session could not be found.")
		return
	}
	if err := s.auth.RevokeSession(r.Context(), signedIn(r).account.ID, id); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/account/sessions?notice=session-revoked", http.StatusSeeOther)
}

func (s *server) revokeOtherSessions(w http.ResponseWriter, r *http.Request) {
	cur := signedIn(r)
	if err := s.auth.RevokeOtherSessions(r.Context(), cur.account.ID, cur.sessionID); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/account/sessions?notice=sessions-revoked", http.StatusSeeOther)
}

// ---- personal API tokens ----

type tokensData struct {
	Tokens []auth.APIToken
	Games  []auth.ManagedGame
	Secret string // newly created secret token; shown once
	Label  string
	GameID int64
	Days   int
}

func (s *server) showAPITokens(w http.ResponseWriter, r *http.Request, status int, v view) {
	ctx := r.Context()
	acctID := signedIn(r).account.ID
	tokens, err := s.auth.APITokens(ctx, acctID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	games, err := s.auth.ManagedGames(ctx, acctID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data, _ := v.Data.(tokensData)
	data.Tokens = tokens
	data.Games = games
	v.Data = data
	s.render(w, r, status, "account-tokens", "API tokens", v)
}

func (s *server) apiTokens(w http.ResponseWriter, r *http.Request) {
	s.showAPITokens(w, r, http.StatusOK, view{Data: tokensData{Days: 90}})
}

func (s *server) createAPIToken(w http.ResponseWriter, r *http.Request) {
	label := r.PostFormValue("label")
	var gameID int64
	if raw := strings.TrimSpace(r.PostFormValue("game_id")); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			s.showAPITokens(w, r, http.StatusUnprocessableEntity, view{
				Error: "Choose a valid game scope.",
				Data:  tokensData{Label: label, Days: 90},
			})
			return
		}
		gameID = id
	}
	days, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("days")))
	if err != nil || days < 0 || days > 365 {
		s.showAPITokens(w, r, http.StatusUnprocessableEntity, view{
			Error: "Expiration must be between 0 and 365 days.",
			Data:  tokensData{Label: label, GameID: gameID, Days: 90},
		})
		return
	}

	secret, _, err := s.auth.CreateAPIToken(r.Context(), auth.NewAPIToken{
		AccountID: signedIn(r).account.ID,
		GameID:    gameID,
		Label:     label,
		Days:      days,
	})
	if msg, ok := userMessage(err); ok {
		s.showAPITokens(w, r, http.StatusUnprocessableEntity, view{
			Error: msg,
			Data:  tokensData{Label: label, GameID: gameID, Days: days},
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.showAPITokens(w, r, http.StatusOK, view{
		Notice: "API token created. Copy it now — it will not be shown again.",
		Data:   tokensData{Secret: secret, Days: 90},
	})
}

func (s *server) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.fail(w, r, http.StatusBadRequest, "That API token could not be found.")
		return
	}
	if err := s.auth.RevokeAPIToken(r.Context(), signedIn(r).account.ID, id); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/account/tokens?notice=token-revoked", http.StatusSeeOther)
}

func (s *server) defaultInvitationDays(ctx context.Context) int {
	if s.adminSvc != nil {
		if ss, err := s.adminSvc.SiteSettings(ctx); err == nil && ss.InvitationLifetimeDays >= 1 && ss.InvitationLifetimeDays <= 30 {
			return ss.InvitationLifetimeDays
		}
	}
	return 7
}

// ---- administration ----

type invitationsData struct {
	Invitations []auth.Invitation
	MailEnabled bool
	DefaultDays int
	Email       string // the form's value, kept after an error
	Link        string // a link just created; shown once
}

func (s *server) invitations(w http.ResponseWriter, r *http.Request) {
	s.showInvitations(w, r, http.StatusOK, view{Data: invitationsData{}})
}

func (s *server) showInvitations(w http.ResponseWriter, r *http.Request, status int, v view) {
	list, err := s.auth.Invitations(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defaultDays := s.defaultInvitationDays(r.Context())
	data := v.Data.(invitationsData)
	data.Invitations, data.MailEnabled, data.DefaultDays = list, s.mailEnabled, defaultDays
	v.Data = data
	v.Tabs = adminTabs("/admin/invitations")
	s.render(w, r, status, "admin-invitations", "Invitations", v)
}

func (s *server) createInvitation(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	again := func(msg string) {
		s.showInvitations(w, r, http.StatusUnprocessableEntity, view{Error: msg, Data: invitationsData{Email: email}})
	}
	days, err := strconv.Atoi(r.PostFormValue("days"))
	if err != nil || days < 1 || days > 30 {
		again("An invitation lasts between 1 and 30 days.")
		return
	}
	in := auth.NewSiteInvitation{
		Email:     email,
		InvitedBy: signedIn(r).account.ID,
		Days:      days,
		SendEmail: s.mailEnabled && r.PostFormValue("send") != "",
	}
	if r.PostFormValue("administrator") != "" {
		in.SiteRole = auth.RoleAdministrator
	}
	link, err := s.auth.CreateSiteInvitation(r.Context(), in)
	if msg, ok := userMessage(err); ok {
		again(msg)
		return
	}
	if link == "" {
		s.serverError(w, r, err)
		return
	}
	v := view{Notice: "Invitation created.", Data: invitationsData{Link: link}}
	if err != nil {
		// The invitation exists; only the email failed.
		log.Printf("pbemd: invitation email: %v", err)
		v.Notice = ""
		v.Error = "The invitation was created, but the email could not be sent. Pass the link on yourself."
	} else if in.SendEmail {
		v.Notice = "Invitation created and emailed."
	}
	s.showInvitations(w, r, http.StatusOK, v)
}

func (s *server) revokeInvitation(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, "That invitation could not be found.")
		return
	}
	if err := s.auth.RevokeInvitation(r.Context(), id, signedIn(r).account.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/invitations?notice=invitation-revoked", http.StatusSeeOther)
}

func (s *server) reissueInvitation(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.fail(w, r, http.StatusBadRequest, "That invitation could not be found.")
		return
	}
	link, err := s.auth.ReissueInvitation(r.Context(), id, signedIn(r).account.ID, s.mailEnabled)
	if errors.Is(err, auth.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if msg, ok := userMessage(err); ok {
		s.showInvitations(w, r, http.StatusUnprocessableEntity, view{Error: msg, Data: invitationsData{}})
		return
	}
	if link == "" {
		s.serverError(w, r, err)
		return
	}
	v := view{Notice: "Invitation reissued.", Data: invitationsData{Link: link}}
	if err != nil {
		log.Printf("pbemd: reissue invitation email: %v", err)
		v.Notice = ""
		v.Error = "The invitation was reissued, but the email could not be sent. Pass the link on yourself."
	} else if s.mailEnabled {
		v.Notice = "Invitation reissued and emailed."
	}
	s.showInvitations(w, r, http.StatusOK, v)
}
