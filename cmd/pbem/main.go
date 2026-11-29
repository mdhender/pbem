// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command pbem is the command-line client for the PBeM Exchange HTTP API.
//
// It lets gamemasters and computer-moderated game engines automate turn
// processing (lock turn, download orders, import reports, publish results)
// using a personal API token created under /account/tokens.
//
//	PBEM_URL    server base URL (e.g. https://pbem.pbbgaming.com)
//	PBEM_TOKEN  personal API token (pbem_...)
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/mdhender/pbem"
	"github.com/mdhender/pbem/internal/apiclient"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "pbem: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pbem", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "server base URL (or PBEM_URL)")
	token := fs.String("token", "", "API token (or PBEM_TOKEN)")
	asJSON := fs.Bool("json", false, "output raw JSON")
	showVer := fs.Bool("version", false, "print client version and exit")
	fs.Usage = func() {
		fmt.Fprintf(stderr, `pbem %s — PBeM Exchange CLI client

Usage:
  pbem [global flags] <command> [arguments]

Global flags:
  -url URL       server base URL (or PBEM_URL)
  -token TOKEN   API token (or PBEM_TOKEN)
  -json          output raw JSON
  -version       print version and exit

Commands:
  whoami                                         show authenticated account and token scope
  games                                          list games you gamemaster
  turns <game>                                   list turns in a game
  turn status <game> [turn]                      show turn status and submissions (default: current)
  turn create <game> -label LABEL [-deadline T]  create a new draft turn (T is RFC3339)
  turn open <game> <turn>                        open a draft turn
  turn lock <game> [turn]                        lock an open turn (default: current)
  turn reopen <game> <turn> -reason TEXT         reopen a locked turn (audited)
  turn publish <game> [turn] [-open-next]        atomically publish staged reports
  turn archive <game> <turn>                     archive a published turn
  orders export <game> [turn] [-out FILE]        download bulk orders ZIP
  reports import <game> [turn] -file ZIP [-dry-run]  validate and stage a report ZIP
`, pbem.Version().String())
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVer {
		fmt.Fprintf(stdout, "pbem %s\n", pbem.Version().String())
		return nil
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return errors.New("a command is required")
	}

	client := apiclient.New(
		cmp.Or(*baseURL, os.Getenv("PBEM_URL")),
		cmp.Or(*token, os.Getenv("PBEM_TOKEN")),
	)

	printJSON := func(v any) error {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}

	switch rest[0] {
	case "whoami":
		res, err := client.WhoAmI(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		fmt.Fprintf(stdout, "Account: %s <%s>\nToken:   %s (%s…)\nScope:   %s\nServer:  %s\n",
			res.Account.DisplayName, res.Account.Email, res.Token.Label, res.Token.Prefix, res.Token.Scope, res.Version)
		return nil

	case "games":
		games, err := client.Games(ctx)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(games)
		}
		if len(games) == 0 {
			fmt.Fprintln(stdout, "No managed games.")
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "SLUG\tNAME\tCURRENT TURN\tSTATE\tSUBMISSIONS")
		for _, g := range games {
			turnLabel, state, subs := "—", "—", "—"
			if g.CurrentTurn != nil {
				turnLabel = g.CurrentTurn.Label
				state = g.CurrentTurn.State
				subs = fmt.Sprintf("%d/%d", g.SubmittedPositions, g.ExpectedPositions)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", g.Slug, g.Name, turnLabel, state, subs)
		}
		return tw.Flush()

	case "turns":
		if len(rest) != 2 {
			return errors.New("usage: pbem turns <game>")
		}
		res, err := client.Turns(ctx, rest[1])
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		if len(res.Turns) == 0 {
			fmt.Fprintf(stdout, "%s: no turns yet.\n", res.Game.Name)
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tSEQ\tLABEL\tSTATE\tDEADLINE")
		for _, t := range res.Turns {
			dl := "—"
			if t.DeadlineAt != "" {
				dl = t.DeadlineAt
			}
			fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%s\n", t.ID, t.Sequence, t.Label, t.State, dl)
		}
		return tw.Flush()

	case "turn":
		return runTurnCmd(ctx, client, rest[1:], *asJSON, stdout, stderr, printJSON)

	case "orders":
		return runOrdersCmd(ctx, client, rest[1:], *asJSON, stdout, stderr, printJSON)

	case "reports":
		return runReportsCmd(ctx, client, rest[1:], *asJSON, stdout, stderr, printJSON)

	default:
		return fmt.Errorf("unknown command %q (run 'pbem -h' for usage)", rest[0])
	}
}

func runTurnCmd(ctx context.Context, client *apiclient.Client, args []string, asJSON bool, stdout, stderr io.Writer, printJSON func(any) error) error {
	if len(args) < 2 {
		return errors.New("usage: pbem turn <status|create|open|lock|reopen|publish|archive> <game> [turn] [flags]")
	}
	sub := args[0]
	game := args[1]
	rest := args[2:]

	switch sub {
	case "status":
		turn := "current"
		if len(rest) >= 1 {
			turn = rest[0]
		}
		res, err := client.TurnDetail(ctx, game, turn)
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(res)
		}
		fmt.Fprintf(stdout, "%s · Turn %s (%s)\n", res.Game.Name, res.Turn.Label, res.Turn.State)
		if res.Turn.DeadlineAt != "" {
			fmt.Fprintf(stdout, "Deadline: %s\n", res.Turn.DeadlineAt)
		}
		fmt.Fprintf(stdout, "Orders:   %d/%d submitted (%d missing)\n",
			res.Summary.Submitted, res.Summary.ExpectedPositions, res.Summary.Missing)
		fmt.Fprintf(stdout, "Reports:  %d staged (%d private, %d shared) · %d published\n",
			res.Summary.StagedPrivate+res.Summary.StagedShared,
			res.Summary.StagedPrivate, res.Summary.StagedShared,
			res.Summary.PublishedFiles)
		if len(res.Submissions) > 0 {
			tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "\nPOSITION\tNAME\tSTATUS\tFILES")
			for _, s := range res.Submissions {
				st := "Missing"
				if s.Submitted {
					st = "Submitted"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", s.Position, s.DisplayName, st, s.FileCount)
			}
			return tw.Flush()
		}
		return nil

	case "create":
		fs := flag.NewFlagSet("pbem turn create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		label := fs.String("label", "", "turn display label (required)")
		deadline := fs.String("deadline", "", "submission deadline in RFC3339 UTC")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *label == "" {
			return errors.New("usage: pbem turn create <game> -label LABEL [-deadline RFC3339]")
		}
		t, err := client.CreateTurn(ctx, game, *label, *deadline)
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(t)
		}
		fmt.Fprintf(stdout, "created draft turn %s (id=%d, seq=%d)\n", t.Label, t.ID, t.Sequence)
		return nil

	case "open":
		if len(rest) != 1 {
			return errors.New("usage: pbem turn open <game> <turn>")
		}
		t, err := client.OpenTurn(ctx, game, rest[0])
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(t)
		}
		fmt.Fprintf(stdout, "turn %s is now %s\n", t.Label, t.State)
		return nil

	case "lock":
		turn := "current"
		if len(rest) >= 1 {
			turn = rest[0]
		}
		t, err := client.LockTurn(ctx, game, turn)
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(t)
		}
		fmt.Fprintf(stdout, "turn %s is now %s\n", t.Label, t.State)
		return nil

	case "reopen":
		if len(rest) < 1 {
			return errors.New("usage: pbem turn reopen <game> <turn> -reason TEXT")
		}
		turn := rest[0]
		fs := flag.NewFlagSet("pbem turn reopen", flag.ContinueOnError)
		fs.SetOutput(stderr)
		reason := fs.String("reason", "", "audit reason for reopening the turn (required)")
		if err := fs.Parse(rest[1:]); err != nil {
			return err
		}
		if *reason == "" {
			return errors.New("usage: pbem turn reopen <game> <turn> -reason TEXT")
		}
		t, err := client.ReopenTurn(ctx, game, turn, *reason)
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(t)
		}
		fmt.Fprintf(stdout, "turn %s reopened (%s)\n", t.Label, t.State)
		return nil

	case "publish":
		turn := "current"
		flagArgs := rest
		if len(rest) > 0 && rest[0] != "" && rest[0][0] != '-' {
			turn = rest[0]
			flagArgs = rest[1:]
		}
		fs := flag.NewFlagSet("pbem turn publish", flag.ContinueOnError)
		fs.SetOutput(stderr)
		openNext := fs.Bool("open-next", false, "also open the next turn atomically")
		if err := fs.Parse(flagArgs); err != nil {
			return err
		}
		res, err := client.PublishTurn(ctx, game, turn, *openNext)
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(res)
		}
		if res.NextTurnOpened {
			fmt.Fprintf(stdout, "published turn %s (%d reports) and opened turn %s\n",
				res.Turn.Label, res.PublishedReports, res.NextTurnLabel)
		} else {
			fmt.Fprintf(stdout, "published turn %s (%d reports)\n", res.Turn.Label, res.PublishedReports)
		}
		return nil

	case "archive":
		if len(rest) != 1 {
			return errors.New("usage: pbem turn archive <game> <turn>")
		}
		t, err := client.ArchiveTurn(ctx, game, rest[0])
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(t)
		}
		fmt.Fprintf(stdout, "turn %s is now %s\n", t.Label, t.State)
		return nil

	default:
		return fmt.Errorf("unknown turn subcommand %q", sub)
	}
}

func runOrdersCmd(ctx context.Context, client *apiclient.Client, args []string, asJSON bool, stdout, stderr io.Writer, printJSON func(any) error) error {
	if len(args) < 2 || args[0] != "export" {
		return errors.New("usage: pbem orders export <game> [turn] [-out FILE]")
	}
	game := args[1]
	turn := "current"
	flagArgs := args[2:]
	if len(flagArgs) > 0 && flagArgs[0] != "" && flagArgs[0][0] != '-' {
		turn = flagArgs[0]
		flagArgs = flagArgs[1:]
	}
	fs := flag.NewFlagSet("pbem orders export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "output ZIP file path (default: server filename)")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	written, n, err := client.ExportOrders(ctx, game, turn, *out)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(map[string]any{"path": written, "bytes": n})
	}
	fmt.Fprintf(stdout, "exported %s (%d bytes)\n", written, n)
	return nil
}

func runReportsCmd(ctx context.Context, client *apiclient.Client, args []string, asJSON bool, stdout, stderr io.Writer, printJSON func(any) error) error {
	if len(args) < 2 || args[0] != "import" {
		return errors.New("usage: pbem reports import <game> [turn] -file ARCHIVE.zip [-dry-run]")
	}
	game := args[1]
	turn := "current"
	flagArgs := args[2:]
	if len(flagArgs) > 0 && flagArgs[0] != "" && flagArgs[0][0] != '-' {
		turn = flagArgs[0]
		flagArgs = flagArgs[1:]
	}
	fs := flag.NewFlagSet("pbem reports import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", "report ZIP archive path (required)")
	dryRun := fs.Bool("dry-run", false, "validate archive without staging reports")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("usage: pbem reports import <game> [turn] -file ARCHIVE.zip [-dry-run]")
	}
	res, err := client.ImportReports(ctx, game, turn, *file, *dryRun)
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(res)
	}
	if res.DryRun {
		fmt.Fprintf(stdout, "dry run ok: matched %d/%d positions, %d private files, %d shared files\n",
			res.MatchedPositions, res.ActivePositions, res.PrivateFiles, res.SharedFiles)
	} else {
		fmt.Fprintf(stdout, "staged reports: %d recipients, %d private files, %d shared files\n",
			res.Recipients, res.PrivateFiles, res.SharedFiles)
	}
	return nil
}
