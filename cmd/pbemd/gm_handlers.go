// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"

	"github.com/mdhender/pbem/internal/membership"
)

func parseNamedID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (s *server) gmFail(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, membership.ErrForbidden) {
		s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
		return true
	}
	if errors.Is(err, membership.ErrNotFound) {
		s.notFound(w, r)
		return true
	}
	if err != nil {
		s.serverError(w, r, err)
		return true
	}
	return false
}

func gmTabs(gameID int64, activePath string) []tab {
	base := fmt.Sprintf("/gm/%d", gameID)
	tabs := []tab{
		{Label: "Turn dashboard", Path: base},
		{Label: "Turns", Path: base + "/turns"},
		{Label: "Players", Path: base + "/players"},
		{Label: "Invitations", Path: base + "/players/invite"},
		{Label: "Content", Path: base + "/content"},
		{Label: "Settings", Path: base + "/settings"},
	}
	for i := range tabs {
		tabs[i].Active = tabs[i].Path == activePath
	}
	return tabs
}

func playerTabs(gameID int64, activePath string) []tab {
	base := fmt.Sprintf("/games/%d", gameID)
	tabs := []tab{
		{Label: "Current turn", Path: base},
		{Label: "Turn history", Path: base + "/history"},
		{Label: "Resources", Path: base + "/resources"},
	}
	for i := range tabs {
		tabs[i].Active = tabs[i].Path == activePath
	}
	return tabs
}

// ---- GM roster ----

func (s *server) gmPlayers(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	roster, err := s.memberSvc.Roster(r.Context(), signedIn(r).account.ID, gameID)
	if s.gmFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-players", "Manage "+roster.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
		Data: roster,
	})
}

func (s *server) gmPlayerRetire(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	memberID, ok := parseNamedID(r, "memberID")
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.memberSvc.RetirePlayer(r.Context(), signedIn(r).account.ID, gameID, memberID)
	if msg, known := userMessage(err); known {
		roster, rerr := s.memberSvc.Roster(r.Context(), signedIn(r).account.ID, gameID)
		if s.gmFail(w, r, rerr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-players", "Manage "+roster.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
			Error: msg,
			Data:  roster,
		})
		return
	}
	if s.gmFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/players?notice=player-retired", gameID), http.StatusSeeOther)
}

func (s *server) gmPlayerReactivate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	memberID, ok := parseNamedID(r, "memberID")
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.memberSvc.ReactivatePlayer(r.Context(), signedIn(r).account.ID, gameID, memberID)
	if msg, known := userMessage(err); known {
		roster, rerr := s.memberSvc.Roster(r.Context(), signedIn(r).account.ID, gameID)
		if s.gmFail(w, r, rerr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-players", "Manage "+roster.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
			Error: msg,
			Data:  roster,
		})
		return
	}
	if s.gmFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/players?notice=player-reactivated", gameID), http.StatusSeeOther)
}

// ---- GM positions ----

type positionEditData struct {
	Game          membership.Game
	Position      membership.Position
	Assignments   []membership.Assignment
	ActivePlayers []membership.Player
	New           bool
}

func (s *server) gmPositionNewForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	game, err := s.memberSvc.GameForGM(r.Context(), signedIn(r).account.ID, gameID)
	if s.gmFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-position-edit", "New position · "+game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
		Data: positionEditData{Game: game, New: true},
	})
}

func (s *server) gmPositionCreate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	game, err := s.memberSvc.GameForGM(r.Context(), signedIn(r).account.ID, gameID)
	if s.gmFail(w, r, err) {
		return
	}
	in := membership.PositionInput{
		Identifier:  r.PostFormValue("identifier"),
		DisplayName: r.PostFormValue("display_name"),
	}
	posID, err := s.memberSvc.CreatePosition(r.Context(), signedIn(r).account.ID, gameID, in)
	if msg, known := userMessage(err); known {
		s.render(w, r, http.StatusUnprocessableEntity, "gm-position-edit", "New position · "+game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
			Error: msg,
			Data: positionEditData{
				Game: game,
				New:  true,
				Position: membership.Position{
					Identifier:  in.Identifier,
					DisplayName: in.DisplayName,
				},
			},
		})
		return
	}
	if s.gmFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/positions/%d?notice=position-created", gameID, posID), http.StatusSeeOther)
}

func (s *server) gmPositionForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	posID, ok := parseNamedID(r, "posID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.memberSvc.PositionByID(r.Context(), signedIn(r).account.ID, gameID, posID)
	if s.gmFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-position-edit", "Position "+detail.Position.Identifier+" · "+detail.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
		Data: positionEditData{
			Game:          detail.Game,
			Position:      detail.Position,
			Assignments:   detail.Assignments,
			ActivePlayers: detail.ActivePlayers,
		},
	})
}

func (s *server) gmPositionUpdate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	posID, ok := parseNamedID(r, "posID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.memberSvc.PositionByID(r.Context(), signedIn(r).account.ID, gameID, posID)
	if s.gmFail(w, r, err) {
		return
	}
	in := membership.PositionInput{
		Identifier:  r.PostFormValue("identifier"),
		DisplayName: r.PostFormValue("display_name"),
		Status:      r.PostFormValue("status"),
	}
	err = s.memberSvc.UpdatePosition(r.Context(), signedIn(r).account.ID, gameID, posID, in)
	if msg, known := userMessage(err); known {
		detail.Position.Identifier = in.Identifier
		detail.Position.DisplayName = in.DisplayName
		detail.Position.Status = in.Status
		s.render(w, r, http.StatusUnprocessableEntity, "gm-position-edit", "Position "+detail.Position.Identifier+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
			Error: msg,
			Data: positionEditData{
				Game:          detail.Game,
				Position:      detail.Position,
				Assignments:   detail.Assignments,
				ActivePlayers: detail.ActivePlayers,
			},
		})
		return
	}
	if s.gmFail(w, r, err) {
		return
	}
	notice := "position-saved"
	if detail.Position.Active() && in.Status == "retired" {
		notice = "position-retired"
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/positions/%d?notice=%s", gameID, posID, notice), http.StatusSeeOther)
}

func (s *server) gmPositionAssign(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	posID, ok := parseNamedID(r, "posID")
	if !ok {
		s.notFound(w, r)
		return
	}
	membershipID, err := strconv.ParseInt(r.PostFormValue("membership_id"), 10, 64)
	if err != nil || membershipID < 0 {
		s.fail(w, r, http.StatusBadRequest, "That player could not be found.")
		return
	}
	err = s.memberSvc.AssignPosition(r.Context(), signedIn(r).account.ID, gameID, posID, membershipID)
	if msg, known := userMessage(err); known {
		detail, derr := s.memberSvc.PositionByID(r.Context(), signedIn(r).account.ID, gameID, posID)
		if s.gmFail(w, r, derr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-position-edit", "Position "+detail.Position.Identifier+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/players", gameID)),
			Error: msg,
			Data: positionEditData{
				Game:          detail.Game,
				Position:      detail.Position,
				Assignments:   detail.Assignments,
				ActivePlayers: detail.ActivePlayers,
			},
		})
		return
	}
	if s.gmFail(w, r, err) {
		return
	}
	notice := "position-assigned"
	if membershipID == 0 {
		notice = "position-unassigned"
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/positions/%d?notice=%s", gameID, posID, notice), http.StatusSeeOther)
}

// ---- GM game invitations ----

type gmInvitationsData struct {
	Game        membership.Game
	Invitations []membership.Invitation
	MailEnabled bool
	Email       string
	Identifier  string
	DisplayName string
	Days        int
	Link        string // shown once after creation
}

func (s *server) showGMInvitations(w http.ResponseWriter, r *http.Request, gameID int64, status int, v view) {
	game, invs, err := s.memberSvc.Invitations(r.Context(), signedIn(r).account.ID, gameID)
	if s.gmFail(w, r, err) {
		return
	}
	data, _ := v.Data.(gmInvitationsData)
	data.Game = game
	data.Invitations = invs
	data.MailEnabled = s.mailEnabled
	if data.Days == 0 {
		data.Days = s.defaultInvitationDays(r.Context())
	}
	v.Data = data
	v.Tabs = gmTabs(gameID, fmt.Sprintf("/gm/%d/players/invite", gameID))
	s.render(w, r, status, "gm-invite", "Invite player · "+game.Name, v)
}

func (s *server) gmInviteForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	data := gmInvitationsData{Days: s.defaultInvitationDays(r.Context())}
	if rawPos := r.URL.Query().Get("position"); rawPos != "" {
		if posID, err := strconv.ParseInt(rawPos, 10, 64); err == nil && posID > 0 {
			if detail, err := s.memberSvc.PositionByID(r.Context(), signedIn(r).account.ID, gameID, posID); err == nil {
				data.Identifier = detail.Position.Identifier
				data.DisplayName = detail.Position.DisplayName
			}
		}
	}
	s.showGMInvitations(w, r, gameID, http.StatusOK, view{Data: data})
}

func (s *server) gmInviteCreate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	email := r.PostFormValue("email")
	identifier := r.PostFormValue("identifier")
	displayName := r.PostFormValue("display_name")
	days, err := strconv.Atoi(r.PostFormValue("days"))
	again := func(msg string) {
		d := days
		if d < 1 || d > 30 {
			d = s.defaultInvitationDays(r.Context())
		}
		s.showGMInvitations(w, r, gameID, http.StatusUnprocessableEntity, view{
			Error: msg,
			Data: gmInvitationsData{
				Email:       email,
				Identifier:  identifier,
				DisplayName: displayName,
				Days:        d,
			},
		})
	}
	if err != nil || days < 1 || days > 30 {
		again("An invitation lasts between 1 and 30 days.")
		return
	}

	in := membership.InvitePlayerInput{
		Email:       email,
		Identifier:  identifier,
		DisplayName: displayName,
		Days:        days,
		SendEmail:   s.mailEnabled && r.PostFormValue("send") != "",
	}
	link, err := s.memberSvc.InvitePlayer(r.Context(), signedIn(r).account.ID, gameID, in)
	if errors.Is(err, membership.ErrForbidden) {
		s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
		return
	}
	if msg, known := userMessage(err); known {
		again(msg)
		return
	}
	if link == "" {
		s.serverError(w, r, err)
		return
	}

	v := view{Notice: "Invitation created.", Data: gmInvitationsData{Link: link, Days: 7}}
	if err != nil {
		log.Printf("pbemd: game %d invitation email: %v", gameID, err)
		v.Notice = ""
		v.Error = "The invitation was created, but the email could not be sent. Pass the link on yourself."
	} else if in.SendEmail {
		v.Notice = "Invitation created and emailed."
	}
	s.showGMInvitations(w, r, gameID, http.StatusOK, v)
}

func (s *server) gmRevokeInvitation(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	invID, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil || invID <= 0 {
		s.fail(w, r, http.StatusBadRequest, "That invitation could not be found.")
		return
	}
	if err := s.memberSvc.RevokeInvitation(r.Context(), signedIn(r).account.ID, gameID, invID); s.gmFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/players/invite?notice=invitation-revoked", gameID), http.StatusSeeOther)
}

func (s *server) gmReissueInvitation(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	invID, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil || invID <= 0 {
		s.fail(w, r, http.StatusBadRequest, "That invitation could not be found.")
		return
	}
	link, err := s.memberSvc.ReissueInvitation(r.Context(), signedIn(r).account.ID, gameID, invID, s.mailEnabled)
	if msg, known := userMessage(err); known {
		s.showGMInvitations(w, r, gameID, http.StatusUnprocessableEntity, view{Error: msg})
		return
	}
	if link == "" {
		if s.gmFail(w, r, err) {
			return
		}
	}
	v := view{Notice: "Invitation reissued.", Data: gmInvitationsData{Link: link}}
	if err != nil {
		log.Printf("pbemd: gm reissue invitation email: %v", err)
		v.Notice = ""
		v.Error = "The invitation was reissued, but the email could not be sent. Pass the link on yourself."
	} else if s.mailEnabled {
		v.Notice = "Invitation reissued and emailed."
	}
	s.showGMInvitations(w, r, gameID, http.StatusOK, v)
}
