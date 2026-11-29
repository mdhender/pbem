// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command pbemd is the PBeM Exchange server.
//
//	pbemd [flags]                                  serve the site
//	pbemd [flags] invite -email ADDR [-admin]      create a site invitation and print its link
//	pbemd [flags] backup [-out FILE | -dir DIR] [-keep N]  create a consistent database + files backup
//	pbemd [flags] verify-backup -file FILE         verify a backup archive's checksums and SQLite integrity
//	pbemd [flags] restore -file FILE [-force]      restore database and files from a verified backup
//	pbemd [flags] purge [-dry-run]                 purge soft-deleted files past the retention period
//	pbemd version | pbemd -version                 print the server version and exit
//
// The invite command is how the first administrator is made: no account
// exists to issue the first invitation, so the operator issues it here.
//
// Settings come from, in order of precedence: command-line flags, the process
// environment, and either the explicit -env-file (PBEM_ENV_FILE) or the .env
// files for the selected environment (see package dotenv). In the production
// environment, /etc/pbem/pbemd.env is also loaded as a fallback when present.
//
//	PBEM_ENV         development, test, production or agent (default development)
//	PBEM_ENV_FILE    path to an explicit environment file (skips .env* lookup)
//	PBEM_HOST        interface to listen on (default localhost)
//	PBEM_PORT        port to listen on (default 18443)
//	PBEM_DATABASE    path to the SQLite database (default pbem.db)
//	PBEM_FILES_DIR   directory for uploaded file contents (default <db-dir>/files)
//	PBEM_PUBLIC_URL  the URL users reach the site at, through the reverse proxy
//
// Email is sent through Mailgun when the first three of these are set, and is
// disabled otherwise:
//
//	PBEM_MAILGUN_DOMAIN           sending domain
//	PBEM_MAILGUN_API_KEY          API key
//	PBEM_MAILGUN_FROM             From header
//	PBEM_MAILGUN_API_BASE         API origin; empty for the US region
//	PBEM_MAILGUN_SANDBOX_TO_ADDR  if set, every message is redirected to this address
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mdhender/pbem"
	"github.com/mdhender/pbem/internal/admin"
	"github.com/mdhender/pbem/internal/auth"
	"github.com/mdhender/pbem/internal/backup"
	"github.com/mdhender/pbem/internal/dotenv"
	"github.com/mdhender/pbem/internal/files"
	"github.com/mdhender/pbem/internal/mail"
	"github.com/mdhender/pbem/internal/membership"
	"github.com/mdhender/pbem/internal/store"
	"github.com/mdhender/pbem/internal/turns"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

type config struct {
	env         string
	host        string
	port        int
	database    string
	filesDir    string
	publicURL   string
	showVersion bool
	args        []string // what follows the flags: empty to serve, or a command
}

// defaultProductionEnvFile is loaded as a fallback when running in the
// production environment without -env-file / PBEM_ENV_FILE.
var defaultProductionEnvFile = "/etc/pbem/pbemd.env"

// loadConfig parses the flags, loads the .env files, and resolves each
// setting. Flags default to empty so that an unset flag falls through to the
// environment.
func loadConfig(args []string) (config, error) {
	fs := flag.NewFlagSet("pbemd", flag.ContinueOnError)
	env := fs.String("env", "", "environment: development, test, production or agent (PBEM_ENV)")
	envFile := fs.String("env-file", "", "path to an environment file (PBEM_ENV_FILE)")
	host := fs.String("host", "", "interface to listen on (PBEM_HOST)")
	port := fs.String("port", "", "port to listen on (PBEM_PORT)")
	database := fs.String("db", "", "path to the SQLite database (PBEM_DATABASE)")
	filesDir := fs.String("files", "", "directory for uploaded file contents (PBEM_FILES_DIR)")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}

	cfg := config{showVersion: *showVersion, args: fs.Args()}
	if cfg.showVersion || (len(cfg.args) > 0 && cfg.args[0] == "version") {
		if !cfg.showVersion && len(cfg.args) > 1 {
			return config{}, errors.New("usage: pbemd version")
		}
		cfg.showVersion = true
		return cfg, nil
	}
	if path := cmp.Or(*envFile, os.Getenv("PBEM_ENV_FILE")); path != "" {
		if err := dotenv.LoadFile(path); err != nil {
			return config{}, fmt.Errorf("env-file: %w", err)
		}
		cfg.env = cmp.Or(*env, os.Getenv("PBEM_ENV"), "development")
		if err := dotenv.ValidateEnv(cfg.env); err != nil {
			return config{}, fmt.Errorf("environment %q: %w", cfg.env, err)
		}
	} else {
		cfg.env = cmp.Or(*env, os.Getenv("PBEM_ENV"), "development")
		if err := dotenv.Load(cfg.env); err != nil {
			return config{}, fmt.Errorf("environment %q: %w", cfg.env, err)
		}
		if cfg.env == "production" && defaultProductionEnvFile != "" {
			if err := dotenv.LoadOptionalFile(defaultProductionEnvFile); err != nil {
				return config{}, fmt.Errorf("environment %q: %w", cfg.env, err)
			}
		}
	}

	cfg.host = cmp.Or(*host, os.Getenv("PBEM_HOST"), "localhost")
	cfg.database = cmp.Or(*database, os.Getenv("PBEM_DATABASE"), "pbem.db")
	cfg.filesDir = cmp.Or(*filesDir, os.Getenv("PBEM_FILES_DIR"), filepath.Join(filepath.Dir(cfg.database), "files"))

	p, err := strconv.Atoi(cmp.Or(*port, os.Getenv("PBEM_PORT"), "18443"))
	if err != nil || p < 1 || p > 65535 {
		return config{}, fmt.Errorf("port %q: must be between 1 and 65535", cmp.Or(*port, os.Getenv("PBEM_PORT")))
	}
	cfg.port = p
	cfg.publicURL = cmp.Or(os.Getenv("PBEM_PUBLIC_URL"), "http://"+net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)))
	return cfg, nil
}

// newMailer returns the mailer the environment configures, non-secret status
// info for the admin settings page, and whether mail is enabled.
func newMailer() (mail.Mailer, emailInfo, bool) {
	m := &mail.Mailgun{
		Domain:    os.Getenv("PBEM_MAILGUN_DOMAIN"),
		APIKey:    os.Getenv("PBEM_MAILGUN_API_KEY"),
		From:      os.Getenv("PBEM_MAILGUN_FROM"),
		APIBase:   os.Getenv("PBEM_MAILGUN_API_BASE"),
		SandboxTo: os.Getenv("PBEM_MAILGUN_SANDBOX_TO_ADDR"),
	}
	info := emailInfo{
		Domain:        m.Domain,
		From:          m.From,
		APIBase:       m.APIBase,
		SandboxActive: m.SandboxTo != "",
	}
	if m.Domain == "" || m.APIKey == "" || m.From == "" {
		return mail.Disabled{}, info, false
	}
	info.Enabled = true
	return m, info, true
}

func run() error {
	return runArgs(os.Args[1:], os.Stdout)
}

func runArgs(args []string, stdout io.Writer) error {
	cfg, err := loadConfig(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if cfg.showVersion {
		_, err := fmt.Fprintf(stdout, "pbemd %s\n", pbem.Version().String())
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Offline archive commands do not open the live database first.
	if len(cfg.args) > 0 {
		switch cfg.args[0] {
		case "verify-backup":
			return verifyBackupCmd(ctx, cfg.args[1:])
		case "restore":
			return restoreCmd(ctx, cfg, cfg.args[1:])
		}
	}

	db, err := store.Open(ctx, cfg.database)
	if err != nil {
		return err
	}
	defer func() {
		if err := db.Close(); err != nil {
			log.Printf("pbemd: close database: %v", err)
		}
	}()

	mailer, mailInfo, mailEnabled := newMailer()
	svc := auth.New(db, mailer, cfg.publicURL)

	switch {
	case len(cfg.args) == 0:
		return serve(ctx, cfg, db, svc, mailer, mailInfo, mailEnabled)
	case cfg.args[0] == "invite":
		return invite(ctx, svc, mailEnabled, cfg.args[1:])
	case cfg.args[0] == "backup":
		return backupCmd(ctx, cfg, db, cfg.args[1:])
	case cfg.args[0] == "purge":
		return purgeCmd(ctx, cfg, db, cfg.args[1:])
	default:
		return fmt.Errorf("unknown command %q", cfg.args[0])
	}
}

// invite creates a site invitation and prints its link. The link is the only
// copy: it is not stored.
func invite(ctx context.Context, svc *auth.Service, mailEnabled bool, args []string) error {
	fs := flag.NewFlagSet("pbemd invite", flag.ContinueOnError)
	email := fs.String("email", "", "address to invite (required)")
	admin := fs.Bool("admin", false, "grant the site administrator role on acceptance")
	days := fs.Int("days", 0, "days until the invitation expires (default 7)")
	send := fs.Bool("send", false, "also email the invitation")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if *email == "" || fs.NArg() != 0 {
		return errors.New("usage: pbemd [flags] invite -email ADDR [-admin] [-days N] [-send]")
	}
	if *send && !mailEnabled {
		return errors.New("invite: -send needs the PBEM_MAILGUN_* settings")
	}
	in := auth.NewSiteInvitation{Email: *email, Days: *days, SendEmail: *send}
	if *admin {
		in.SiteRole = auth.RoleAdministrator
	}
	link, err := svc.CreateSiteInvitation(ctx, in)
	if link != "" {
		fmt.Println(link)
	}
	return err
}

func backupCmd(ctx context.Context, cfg config, db *store.Store, args []string) error {
	fs := flag.NewFlagSet("pbemd backup", flag.ContinueOnError)
	out := fs.String("out", "", "output archive path (mutually exclusive with -dir)")
	dir := fs.String("dir", "", "directory to write timestamped archive into")
	keep := fs.Int("keep", 0, "when -dir is set, keep only the newest N backups (0 keeps all)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if fs.NArg() != 0 || (*out == "" && *dir == "") || (*out != "" && *dir != "") {
		return errors.New("usage: pbemd [flags] backup (-out FILE | -dir DIR [-keep N])")
	}
	target := *out
	if *dir != "" {
		target = filepath.Join(*dir, backup.DefaultArchiveName(time.Now().UTC()))
	}
	m, err := backup.Create(ctx, db, cfg.filesDir, target, pbem.Version().String())
	if err != nil {
		return err
	}
	fmt.Printf("backup created: %s (db %s, %d files, %s)\n",
		target, formatBytes(m.DatabaseBytes), m.FileCount, formatBytes(m.TotalFileBytes))
	if *dir != "" && *keep > 0 {
		removed, err := backup.Prune(*dir, *keep)
		if err != nil {
			return fmt.Errorf("backup created, but prune failed: %w", err)
		}
		if len(removed) > 0 {
			fmt.Printf("pruned %d old backup(s)\n", len(removed))
		}
	}
	return nil
}

func verifyBackupCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("pbemd verify-backup", flag.ContinueOnError)
	file := fs.String("file", "", "backup archive path to verify (required)")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if *file == "" || fs.NArg() != 0 {
		return errors.New("usage: pbemd [flags] verify-backup -file FILE")
	}
	m, err := backup.Verify(ctx, *file)
	if err != nil {
		return err
	}
	fmt.Printf("backup verified: %s (created %s, version %s, db %s, %d files, %s)\n",
		*file, m.CreatedAt.UTC().Format(time.RFC3339), m.AppVersion,
		formatBytes(m.DatabaseBytes), m.FileCount, formatBytes(m.TotalFileBytes))
	return nil
}

func restoreCmd(ctx context.Context, cfg config, args []string) error {
	fs := flag.NewFlagSet("pbemd restore", flag.ContinueOnError)
	file := fs.String("file", "", "backup archive path to restore (required)")
	force := fs.Bool("force", false, "overwrite existing database and files directory")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if *file == "" || fs.NArg() != 0 {
		return errors.New("usage: pbemd [flags] restore -file FILE [-force]")
	}
	m, err := backup.Restore(ctx, *file, cfg.database, cfg.filesDir, *force)
	if err != nil {
		return err
	}
	fmt.Printf("restored %s -> db %s, files %s (%d files, %s)\n",
		*file, cfg.database, cfg.filesDir, m.FileCount, formatBytes(m.TotalFileBytes))
	return nil
}

func purgeCmd(ctx context.Context, cfg config, db *store.Store, args []string) error {
	fs := flag.NewFlagSet("pbemd purge", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "report eligible files without deleting anything")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: pbemd [flags] purge [-dry-run]")
	}
	fileSvc := files.New(db, cfg.filesDir)
	res, err := fileSvc.PurgeDeletedFiles(ctx, 0, *dryRun)
	if err != nil {
		return err
	}
	if *dryRun {
		fmt.Printf("dry run (retention %d days): %d file(s) (%s) eligible for purge\n",
			res.RetentionDays, res.PurgedFiles, formatBytes(res.ReclaimedBytes))
		return nil
	}
	fmt.Printf("purged %d file(s) (%s reclaimed, retention %d days)\n",
		res.PurgedFiles, formatBytes(res.ReclaimedBytes), res.RetentionDays)
	return nil
}

func serve(ctx context.Context, cfg config, db *store.Store, svc *auth.Service, mailer mail.Mailer, mailInfo emailInfo, mailEnabled bool) error {
	version := pbem.Version().String()
	handler, err := newServer(options{
		db:          db,
		auth:        svc,
		adminSvc:    admin.New(db),
		memberSvc:   membership.New(db, mailer, cfg.publicURL),
		turnSvc:     turns.New(db),
		fileSvc:     files.New(db, cfg.filesDir),
		version:     version,
		secure:      strings.HasPrefix(cfg.publicURL, "https://"),
		mailEnabled: mailEnabled,
		emailInfo:   mailInfo,
		publicURL:   cfg.publicURL,
	})
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Printf("pbemd %s: %s environment, database %s, files %s", version, cfg.env, cfg.database, cfg.filesDir)
	log.Printf("pbemd: listening on http://%s/, public URL %s", srv.Addr, cfg.publicURL)
	if !mailEnabled {
		log.Printf("pbemd: email is not configured; invitation and reset emails will not be sent")
	}

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
