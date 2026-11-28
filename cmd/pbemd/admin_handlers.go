// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/mail"
)

func parsePathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// ---- overview ----

func (s *server) adminOverview(w http.ResponseWriter, r *http.Request) {
	ov, err := s.adminSvc.Overview(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin", "Site administration", view{
		Tabs: adminTabs("/admin"),
		Data: ov,
	})
}

// ---- accounts ----

type accountsData struct {
	Accounts []admin.Account
	Query    string
}

func (s *server) adminAccounts(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	list, err := s.adminSvc.Accounts(r.Context(), query)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin-accounts", "Accounts", view{
		Tabs: adminTabs("/admin/accounts"),
		Data: accountsData{Accounts: list, Query: query},
	})
}

type accountEditData struct {
	Account     admin.Account
	Memberships []admin.AccountMembership
	Self        bool
}

func (s *server) adminAccountForm(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	acct, memberships, err := s.adminSvc.AccountByID(r.Context(), id)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin-account-edit", "Manage account", view{
		Tabs: adminTabs("/admin/accounts"),
		Data: accountEditData{
			Account:     acct,
			Memberships: memberships,
			Self:        acct.ID == signedIn(r).account.ID,
		},
	})
}

func (s *server) adminAccountUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	curAcct, memberships, err := s.adminSvc.AccountByID(r.Context(), id)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	in := admin.UpdateAccountInput{
		ID:          id,
		Email:       r.PostFormValue("email"),
		DisplayName: r.PostFormValue("display_name"),
		Status:      r.PostFormValue("status"),
	}
	err = s.adminSvc.UpdateAccount(r.Context(), signedIn(r).account.ID, in)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if msg, ok := userMessage(err); ok {
		curAcct.Email = in.Email
		curAcct.DisplayName = in.DisplayName
		curAcct.Status = in.Status
		s.render(w, r, http.StatusUnprocessableEntity, "admin-account-edit", "Manage account", view{
			Tabs:  adminTabs("/admin/accounts"),
			Error: msg,
			Data: accountEditData{
				Account:     curAcct,
				Memberships: memberships,
				Self:        curAcct.ID == signedIn(r).account.ID,
			},
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	notice := "account-saved"
	if curAcct.Active() && in.Status == "suspended" {
		notice = "account-suspended"
	}
	http.Redirect(w, r, fmt.Sprintf("/admin/accounts/%d?notice=%s", id, notice), http.StatusSeeOther)
}

type adminResetData struct {
	Account     admin.Account
	MailEnabled bool
}

func (s *server) adminAccountResetForm(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	acct, _, err := s.adminSvc.AccountByID(r.Context(), id)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin-reset", "Initiate password reset", view{
		Tabs: adminTabs("/admin/accounts"),
		Data: adminResetData{Account: acct, MailEnabled: s.mailEnabled},
	})
}

func (s *server) adminAccountReset(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	acct, _, err := s.adminSvc.AccountByID(r.Context(), id)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	err = s.auth.RequestPasswordReset(r.Context(), acct.Email, signedIn(r).account.ID)
	if err == nil {
		http.Redirect(w, r, fmt.Sprintf("/admin/accounts/%d?notice=reset-sent", id), http.StatusSeeOther)
		return
	}
	if errors.Is(err, auth.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	status := http.StatusUnprocessableEntity
	msg, known := userMessage(err)
	if errors.Is(err, mail.ErrNotConfigured) {
		status = http.StatusServiceUnavailable
	} else if !known {
		log.Printf("pbemd: admin password reset for account %d: %v", id, err)
		status = http.StatusServiceUnavailable
		msg = "The password reset email could not be sent. Please try again later."
	}
	s.render(w, r, status, "admin-reset", "Initiate password reset", view{
		Tabs:  adminTabs("/admin/accounts"),
		Error: msg,
		Data:  adminResetData{Account: acct, MailEnabled: s.mailEnabled},
	})
}

// ---- games ----

func (s *server) adminGames(w http.ResponseWriter, r *http.Request) {
	list, err := s.adminSvc.Games(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin-games", "Games", view{
		Tabs: adminTabs("/admin/games"),
		Data: map[string]any{"Games": list},
	})
}

type gameEditData struct {
	Game        admin.Game
	Gamemasters []admin.Gamemaster
	New         bool
}

func (s *server) adminGameNewForm(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "admin-game-edit", "Create game", view{
		Tabs: adminTabs("/admin/games"),
		Data: gameEditData{New: true},
	})
}

func (s *server) adminGameCreate(w http.ResponseWriter, r *http.Request) {
	in := admin.GameInput{
		Name:             r.PostFormValue("name"),
		Slug:             r.PostFormValue("slug"),
		AcceptLateOrders: r.PostFormValue("accept_late_orders") != "",
	}
	id, err := s.adminSvc.CreateGame(r.Context(), signedIn(r).account.ID, in)
	if msg, ok := userMessage(err); ok {
		s.render(w, r, http.StatusUnprocessableEntity, "admin-game-edit", "Create game", view{
			Tabs:  adminTabs("/admin/games"),
			Error: msg,
			Data: gameEditData{
				New: true,
				Game: admin.Game{
					Name:             in.Name,
					Slug:             in.Slug,
					AcceptLateOrders: in.AcceptLateOrders,
				},
			},
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/admin/games/%d?notice=game-created", id), http.StatusSeeOther)
}

func (s *server) adminGameForm(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	game, gms, err := s.adminSvc.GameByID(r.Context(), id)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin-game-edit", "Manage game", view{
		Tabs: adminTabs("/admin/games"),
		Data: gameEditData{Game: game, Gamemasters: gms},
	})
}

func (s *server) adminGameUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	curGame, gms, err := s.adminSvc.GameByID(r.Context(), id)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}

	in := admin.GameInput{
		Name:             r.PostFormValue("name"),
		Slug:             r.PostFormValue("slug"),
		AcceptLateOrders: r.PostFormValue("accept_late_orders") != "",
		Status:           r.PostFormValue("status"),
	}
	err = s.adminSvc.UpdateGame(r.Context(), signedIn(r).account.ID, id, in)
	if errors.Is(err, admin.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if msg, ok := userMessage(err); ok {
		curGame.Name = in.Name
		curGame.Slug = in.Slug
		curGame.AcceptLateOrders = in.AcceptLateOrders
		curGame.Status = in.Status
		s.render(w, r, http.StatusUnprocessableEntity, "admin-game-edit", "Manage game", view{
			Tabs:  adminTabs("/admin/games"),
			Error: msg,
			Data:  gameEditData{Game: curGame, Gamemasters: gms},
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/admin/games/%d?notice=game-saved", id), http.StatusSeeOther)
}

// ---- roles ----

type rolesData struct {
	Administrators []admin.Administrator
	Gamemasters    []admin.Gamemaster
	Games          []admin.Game
	CurrentID      int64
	AdminEmail     string
	GMEmail        string
	SelectedGameID int64
}

func (s *server) showRoles(w http.ResponseWriter, r *http.Request, status int, v view) {
	ctx := r.Context()
	admins, err := s.adminSvc.Administrators(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	gms, err := s.adminSvc.Gamemasters(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	games, err := s.adminSvc.ActiveGames(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	data, _ := v.Data.(rolesData)
	data.Administrators = admins
	data.Gamemasters = gms
	data.Games = games
	data.CurrentID = signedIn(r).account.ID
	v.Data = data
	v.Tabs = adminTabs("/admin/roles")
	s.render(w, r, status, "admin-roles", "Role management", v)
}

func (s *server) adminRoles(w http.ResponseWriter, r *http.Request) {
	var selectedGame int64
	if raw := r.URL.Query().Get("game"); raw != "" {
		selectedGame, _ = strconv.ParseInt(raw, 10, 64)
	}
	s.showRoles(w, r, http.StatusOK, view{Data: rolesData{SelectedGameID: selectedGame}})
}

func (s *server) adminGrantAdmin(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	err := s.adminSvc.GrantAdministrator(r.Context(), signedIn(r).account.ID, email)
	if errors.Is(err, admin.ErrNotFound) {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: "No account exists with that email address.",
			Data:  rolesData{AdminEmail: email},
		})
		return
	}
	if msg, ok := userMessage(err); ok {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: msg,
			Data:  rolesData{AdminEmail: email},
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/roles?notice=admin-granted", http.StatusSeeOther)
}

func (s *server) adminRevokeAdmin(w http.ResponseWriter, r *http.Request) {
	targetID, err := strconv.ParseInt(r.PostFormValue("account_id"), 10, 64)
	if err != nil || targetID <= 0 {
		s.fail(w, r, http.StatusBadRequest, "That account could not be found.")
		return
	}
	err = s.adminSvc.RevokeAdministrator(r.Context(), signedIn(r).account.ID, targetID)
	if errors.Is(err, admin.ErrNotFound) {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: "That account is not a site administrator.",
		})
		return
	}
	if msg, ok := userMessage(err); ok {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{Error: msg})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/roles?notice=admin-revoked", http.StatusSeeOther)
}

func (s *server) adminAssignGM(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	gameID, err := strconv.ParseInt(r.PostFormValue("game_id"), 10, 64)
	if err != nil || gameID <= 0 {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: "Choose a game.",
			Data:  rolesData{GMEmail: email},
		})
		return
	}
	err = s.adminSvc.AssignGamemaster(r.Context(), signedIn(r).account.ID, gameID, email)
	if errors.Is(err, admin.ErrNotFound) {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: "That account or game could not be found.",
			Data:  rolesData{GMEmail: email, SelectedGameID: gameID},
		})
		return
	}
	if msg, ok := userMessage(err); ok {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: msg,
			Data:  rolesData{GMEmail: email, SelectedGameID: gameID},
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/roles?notice=gm-assigned", http.StatusSeeOther)
}

func (s *server) adminRevokeGM(w http.ResponseWriter, r *http.Request) {
	membershipID, err := strconv.ParseInt(r.PostFormValue("membership_id"), 10, 64)
	if err != nil || membershipID <= 0 {
		s.fail(w, r, http.StatusBadRequest, "That gamemaster assignment could not be found.")
		return
	}
	err = s.adminSvc.RevokeGamemaster(r.Context(), signedIn(r).account.ID, membershipID)
	if errors.Is(err, admin.ErrNotFound) {
		s.showRoles(w, r, http.StatusUnprocessableEntity, view{
			Error: "That gamemaster assignment is no longer active.",
		})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/roles?notice=gm-revoked", http.StatusSeeOther)
}
