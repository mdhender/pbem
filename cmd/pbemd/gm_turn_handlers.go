// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/turns"
)

func (s *server) turnFail(w http.ResponseWriter, r *http.Request, err error) bool {
	if errors.Is(err, turns.ErrForbidden) {
		s.render(w, r, http.StatusForbidden, "forbidden", "Access denied", view{})
		return true
	}
	if errors.Is(err, turns.ErrNotFound) {
		s.notFound(w, r)
		return true
	}
	if err != nil {
		s.serverError(w, r, err)
		return true
	}
	return false
}

// parseDeadlineUTC parses an optional HTML datetime-local (or RFC3339) string
// as a UTC timestamp. Empty input returns the zero time.
func parseDeadlineUTC(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, true
	}
	for _, layout := range []string{
		"2006-01-02T15:04",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04",
		"2006-01-02 15:04:05",
		time.RFC3339,
	} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ---- GM turn dashboard ----

func (s *server) gmDashboard(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	dash, err := s.turnSvc.Dashboard(r.Context(), signedIn(r).account.ID, gameID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-dashboard", "Manage "+dash.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d", gameID)),
		Data: dash,
	})
}

// ---- GM turn list & creation ----

func (s *server) gmTurns(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	list, err := s.turnSvc.Turns(r.Context(), signedIn(r).account.ID, gameID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-turns", "Turns · "+list.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: list,
	})
}

type turnNewData struct {
	Game         turns.Game
	NextSequence int64
	HasOpenTurn  bool
	Label        string
	Deadline     string
}

func (s *server) gmTurnNewForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	game, nextSeq, hasOpen, err := s.turnSvc.NextTurnInfo(r.Context(), signedIn(r).account.ID, gameID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-turn-new", "Create turn · "+game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: turnNewData{
			Game:         game,
			NextSequence: nextSeq,
			HasOpenTurn:  hasOpen,
			Label:        strconv.FormatInt(nextSeq, 10),
		},
	})
}

func (s *server) gmTurnCreate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	game, nextSeq, hasOpen, err := s.turnSvc.NextTurnInfo(r.Context(), signedIn(r).account.ID, gameID)
	if s.turnFail(w, r, err) {
		return
	}
	label := r.PostFormValue("label")
	rawDeadline := r.PostFormValue("deadline")
	again := func(msg string) {
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-new", "Create turn · "+game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data: turnNewData{
				Game:         game,
				NextSequence: nextSeq,
				HasOpenTurn:  hasOpen,
				Label:        label,
				Deadline:     rawDeadline,
			},
		})
	}
	deadline, validDeadline := parseDeadlineUTC(rawDeadline)
	if !validDeadline {
		again("Enter a valid UTC deadline, or leave it blank.")
		return
	}
	created, err := s.turnSvc.CreateTurn(r.Context(), signedIn(r).account.ID, gameID, turns.TurnInput{
		Label:      label,
		DeadlineAt: deadline,
	})
	if msg, known := userMessage(err); known {
		again(msg)
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=turn-created", gameID, created.ID), http.StatusSeeOther)
}

// ---- GM turn detail & update ----

type turnDetailData struct {
	turns.TurnDetail
	LabelInput    string
	DeadlineInput string
	Reports       files.TurnReportsView
}

func (s *server) newTurnDetailData(r *http.Request, detail turns.TurnDetail) (turnDetailData, error) {
	d := turnDetailData{
		TurnDetail:    detail,
		LabelInput:    detail.Turn.Label,
		DeadlineInput: formatTimeInput(detail.Turn.DeadlineAt),
	}
	if s.fileSvc != nil && (detail.Turn.IsPublished() || detail.Turn.IsArchived()) {
		rep, err := s.fileSvc.TurnReports(r.Context(), signedIn(r).account.ID, detail.Game.ID, detail.Turn.ID)
		if err != nil {
			return turnDetailData{}, err
		}
		d.Reports = rep
	}
	return d, nil
}

func (s *server) gmTurnDetail(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.turnFail(w, r, err) {
		return
	}
	data, err := s.newTurnDetailData(r, detail)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "gm-turn-detail", "Turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: data,
	})
}

func (s *server) gmTurnUpdate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.turnFail(w, r, err) {
		return
	}
	label := r.PostFormValue("label")
	rawDeadline := r.PostFormValue("deadline")
	again := func(msg string) {
		d, _ := s.newTurnDetailData(r, detail)
		d.LabelInput = label
		d.DeadlineInput = rawDeadline
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-detail", "Turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  d,
		})
	}
	deadline, validDeadline := parseDeadlineUTC(rawDeadline)
	if !validDeadline {
		again("Enter a valid UTC deadline, or leave it blank.")
		return
	}
	err = s.turnSvc.UpdateTurn(r.Context(), signedIn(r).account.ID, gameID, turnID, turns.TurnInput{
		Label:      label,
		DeadlineAt: deadline,
	})
	if msg, known := userMessage(err); known {
		again(msg)
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=turn-saved", gameID, turnID), http.StatusSeeOther)
}

// ---- GM turn lifecycle transitions ----

func (s *server) gmTurnOpen(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.turnSvc.OpenTurn(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if msg, known := userMessage(err); known {
		detail, derr := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.turnFail(w, r, derr) {
			return
		}
		d, _ := s.newTurnDetailData(r, detail)
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-detail", "Turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  d,
		})
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d?notice=turn-opened", gameID), http.StatusSeeOther)
}

func (s *server) gmTurnLockForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-turn-lock", "Lock turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: detail,
	})
}

func (s *server) gmTurnLock(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.turnSvc.LockTurn(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if msg, known := userMessage(err); known {
		detail, derr := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.turnFail(w, r, derr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-lock", "Lock turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  detail,
		})
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=turn-locked", gameID, turnID), http.StatusSeeOther)
}

type turnReopenData struct {
	turns.TurnDetail
	Reason string
}

func (s *server) gmTurnReopenForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-turn-reopen", "Reopen turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: turnReopenData{TurnDetail: detail},
	})
}

func (s *server) gmTurnReopen(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	reason := r.PostFormValue("reason")
	err := s.turnSvc.ReopenTurn(r.Context(), signedIn(r).account.ID, gameID, turnID, reason)
	if msg, known := userMessage(err); known {
		detail, derr := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.turnFail(w, r, derr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-reopen", "Reopen turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  turnReopenData{TurnDetail: detail, Reason: reason},
		})
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=turn-reopened", gameID, turnID), http.StatusSeeOther)
}

func (s *server) gmTurnPublishForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	detail, err := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-turn-publish", "Publish turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
		Data: detail,
	})
}

func (s *server) gmTurnPublish(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	openNext := r.PostFormValue("open_next") != ""
	res, err := s.turnSvc.PublishTurn(r.Context(), signedIn(r).account.ID, gameID, turnID, openNext)
	if msg, known := userMessage(err); known {
		detail, derr := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.turnFail(w, r, derr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-publish", "Publish turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  detail,
		})
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	if res.OpenedTurn != nil {
		http.Redirect(w, r, fmt.Sprintf("/gm/%d?notice=turn-published-next", gameID), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=turn-published", gameID, turnID), http.StatusSeeOther)
}

func (s *server) gmTurnArchive(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	turnID, ok := parseNamedID(r, "turnID")
	if !ok {
		s.notFound(w, r)
		return
	}
	err := s.turnSvc.ArchiveTurn(r.Context(), signedIn(r).account.ID, gameID, turnID)
	if msg, known := userMessage(err); known {
		detail, derr := s.turnSvc.TurnByID(r.Context(), signedIn(r).account.ID, gameID, turnID)
		if s.turnFail(w, r, derr) {
			return
		}
		d, _ := s.newTurnDetailData(r, detail)
		s.render(w, r, http.StatusUnprocessableEntity, "gm-turn-detail", "Turn "+detail.Turn.Label+" · "+detail.Game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/turns", gameID)),
			Error: msg,
			Data:  d,
		})
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/turns/%d?notice=turn-archived", gameID, turnID), http.StatusSeeOther)
}

// ---- GM game settings ----

func (s *server) gmSettingsForm(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	game, err := s.turnSvc.GameSettings(r.Context(), signedIn(r).account.ID, gameID)
	if s.turnFail(w, r, err) {
		return
	}
	s.render(w, r, http.StatusOK, "gm-settings", "Settings · "+game.Name, view{
		Tabs: gmTabs(gameID, fmt.Sprintf("/gm/%d/settings", gameID)),
		Data: game,
	})
}

func (s *server) gmSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	gameID, ok := parsePathID(r)
	if !ok {
		s.notFound(w, r)
		return
	}
	acceptLate := r.PostFormValue("accept_late_orders") != ""
	err := s.turnSvc.UpdateGameSettings(r.Context(), signedIn(r).account.ID, gameID, acceptLate)
	if msg, known := userMessage(err); known {
		game, gerr := s.turnSvc.GameSettings(r.Context(), signedIn(r).account.ID, gameID)
		if s.turnFail(w, r, gerr) {
			return
		}
		s.render(w, r, http.StatusUnprocessableEntity, "gm-settings", "Settings · "+game.Name, view{
			Tabs:  gmTabs(gameID, fmt.Sprintf("/gm/%d/settings", gameID)),
			Error: msg,
			Data:  game,
		})
		return
	}
	if s.turnFail(w, r, err) {
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/gm/%d/settings?notice=settings-saved", gameID), http.StatusSeeOther)
}
