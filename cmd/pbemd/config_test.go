// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/mdhender/pbem"
	"github.com/mdhender/pbem/internal/dotenv"
)

func clearPBEMEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"PBEM_ENV",
		"PBEM_ENV_FILE",
		"PBEM_HOST",
		"PBEM_PORT",
		"PBEM_DATABASE",
		"PBEM_FILES_DIR",
		"PBEM_PUBLIC_URL",
	} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func withDefaultProductionEnvFile(t *testing.T, path string) {
	t.Helper()
	prev := defaultProductionEnvFile
	defaultProductionEnvFile = path
	t.Cleanup(func() {
		defaultProductionEnvFile = prev
	})
}

func TestLoadConfigProductionFallback(t *testing.T) {
	clearPBEMEnv(t)
	etcDir := t.TempDir()
	envPath := filepath.Join(etcDir, "pbemd.env")
	if err := os.WriteFile(envPath, []byte(
		"PBEM_ENV=production\n"+
			"PBEM_HOST=127.0.0.1\n"+
			"PBEM_PORT=19001\n"+
			"PBEM_DATABASE=/var/lib/pbem/pbem.db\n"+
			"PBEM_FILES_DIR=/var/lib/pbem/files\n"+
			"PBEM_PUBLIC_URL=https://pbem.example.com\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	withDefaultProductionEnvFile(t, envPath)

	// Run from an empty working directory with no .env* files.
	workDir := t.TempDir()
	t.Chdir(workDir)

	cfg, err := loadConfig([]string{"-env", "production", "invite", "-email", "admin@example.com", "-admin"})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.env != "production" {
		t.Errorf("env = %q, want production", cfg.env)
	}
	if cfg.host != "127.0.0.1" {
		t.Errorf("host = %q, want 127.0.0.1", cfg.host)
	}
	if cfg.port != 19001 {
		t.Errorf("port = %d, want 19001", cfg.port)
	}
	if cfg.database != "/var/lib/pbem/pbem.db" {
		t.Errorf("database = %q, want /var/lib/pbem/pbem.db", cfg.database)
	}
	if cfg.filesDir != "/var/lib/pbem/files" {
		t.Errorf("filesDir = %q, want /var/lib/pbem/files", cfg.filesDir)
	}
	if cfg.publicURL != "https://pbem.example.com" {
		t.Errorf("publicURL = %q, want https://pbem.example.com", cfg.publicURL)
	}
}

func TestLoadConfigProductionFallbackFromUnsearchableCWD(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	clearPBEMEnv(t)
	etcDir := t.TempDir()
	envPath := filepath.Join(etcDir, "pbemd.env")
	if err := os.WriteFile(envPath, []byte(
		"PBEM_DATABASE=/var/lib/pbem/pbem.db\n"+
			"PBEM_PUBLIC_URL=https://pbem.example.com\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	withDefaultProductionEnvFile(t, envPath)

	lockedDir := t.TempDir()
	t.Chdir(lockedDir)
	if err := os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

	cfg, err := loadConfig([]string{"-env", "production", "invite"})
	if err != nil {
		t.Fatalf("loadConfig from unsearchable CWD = %v", err)
	}
	if cfg.database != "/var/lib/pbem/pbem.db" {
		t.Errorf("database = %q, want /var/lib/pbem/pbem.db", cfg.database)
	}
	if cfg.publicURL != "https://pbem.example.com" {
		t.Errorf("publicURL = %q, want https://pbem.example.com", cfg.publicURL)
	}
}

func TestLoadConfigDoesNotLoadProductionFallbackForOtherEnvs(t *testing.T) {
	clearPBEMEnv(t)
	etcDir := t.TempDir()
	envPath := filepath.Join(etcDir, "pbemd.env")
	if err := os.WriteFile(envPath, []byte("PBEM_DATABASE=/var/lib/pbem/prod.db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withDefaultProductionEnvFile(t, envPath)
	t.Chdir(t.TempDir())

	cfg, err := loadConfig([]string{"-env", "development"})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.database != "pbem.db" {
		t.Errorf("database = %q, want pbem.db (production fallback must not load for development)", cfg.database)
	}
}

func TestLoadConfigPrecedenceWithProductionFallback(t *testing.T) {
	clearPBEMEnv(t)
	etcDir := t.TempDir()
	envPath := filepath.Join(etcDir, "pbemd.env")
	if err := os.WriteFile(envPath, []byte(
		"PBEM_HOST=10.0.0.1\n"+
			"PBEM_PORT=19001\n"+
			"PBEM_DATABASE=/etc-fallback/pbem.db\n"+
			"PBEM_PUBLIC_URL=https://fallback.example.com\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	withDefaultProductionEnvFile(t, envPath)

	workDir := t.TempDir()
	t.Chdir(workDir)
	if err := os.WriteFile(filepath.Join(workDir, ".env.production"), []byte(
		"PBEM_PORT=19002\n"+
			"PBEM_DATABASE=/cwd/pbem.db\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	// Process env beats CWD .env and /etc/pbem/pbemd.env; CLI flag beats process env.
	t.Setenv("PBEM_PORT", "19003")
	t.Setenv("PBEM_HOST", "127.0.0.2")

	cfg, err := loadConfig([]string{"-env", "production", "-host", "127.0.0.9"})
	if err != nil {
		t.Fatalf("loadConfig = %v", err)
	}
	if cfg.host != "127.0.0.9" {
		t.Errorf("host = %q, want 127.0.0.9 (flag wins)", cfg.host)
	}
	if cfg.port != 19003 {
		t.Errorf("port = %d, want 19003 (process env wins)", cfg.port)
	}
	if cfg.database != "/cwd/pbem.db" {
		t.Errorf("database = %q, want /cwd/pbem.db (CWD .env.production beats fallback)", cfg.database)
	}
	if cfg.publicURL != "https://fallback.example.com" {
		t.Errorf("publicURL = %q, want https://fallback.example.com (from fallback)", cfg.publicURL)
	}
}

func TestLoadConfigExplicitEnvFile(t *testing.T) {
	clearPBEMEnv(t)
	withDefaultProductionEnvFile(t, "")

	dir := t.TempDir()
	t.Chdir(dir)
	// CWD .env files must be ignored when -env-file is specified.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PBEM_DATABASE=/cwd/wrong.db\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	explicit := filepath.Join(dir, "custom.env")
	if err := os.WriteFile(explicit, []byte(
		"PBEM_ENV=production\n"+
			"PBEM_DATABASE=/custom/pbem.db\n"+
			"PBEM_PUBLIC_URL=https://custom.example.com\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig([]string{"-env-file", explicit})
	if err != nil {
		t.Fatalf("loadConfig -env-file = %v", err)
	}
	if cfg.env != "production" {
		t.Errorf("env = %q, want production (read from -env-file)", cfg.env)
	}
	if cfg.database != "/custom/pbem.db" {
		t.Errorf("database = %q, want /custom/pbem.db", cfg.database)
	}
	if cfg.publicURL != "https://custom.example.com" {
		t.Errorf("publicURL = %q, want https://custom.example.com", cfg.publicURL)
	}

	// Missing explicit -env-file must fail.
	clearPBEMEnv(t)
	if _, err := loadConfig([]string{"-env-file", filepath.Join(dir, "missing.env")}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("loadConfig missing -env-file = %v, want fs.ErrNotExist", err)
	}

	// Invalid PBEM_ENV inside explicit -env-file must fail.
	clearPBEMEnv(t)
	badEnv := filepath.Join(dir, "bad.env")
	if err := os.WriteFile(badEnv, []byte("PBEM_ENV=staging\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig([]string{"-env-file", badEnv}); !errors.Is(err, dotenv.ErrUnknownEnvironment) {
		t.Fatalf("loadConfig invalid env in -env-file = %v, want ErrUnknownEnvironment", err)
	}

	// PBEM_ENV_FILE environment variable works the same way.
	clearPBEMEnv(t)
	t.Setenv("PBEM_ENV_FILE", explicit)
	cfg, err = loadConfig(nil)
	if err != nil {
		t.Fatalf("loadConfig PBEM_ENV_FILE = %v", err)
	}
	if cfg.env != "production" || cfg.database != "/custom/pbem.db" {
		t.Errorf("got env=%q db=%q, want production and /custom/pbem.db", cfg.env, cfg.database)
	}
}

func TestVersionFlagAndCommand(t *testing.T) {
	clearPBEMEnv(t)
	// Version must not load env files or validate ports/environments.
	t.Setenv("PBEM_PORT", "not-a-port")
	t.Setenv("PBEM_ENV_FILE", filepath.Join(t.TempDir(), "does-not-exist.env"))

	want := "pbemd " + pbem.Version().String() + "\n"
	for _, args := range [][]string{
		{"-version"},
		{"version"},
		{"-env", "production", "version"},
		{"-env", "production", "-version"},
	} {
		var buf bytes.Buffer
		if err := runArgs(args, &buf); err != nil {
			t.Errorf("runArgs(%v) = %v, want nil", args, err)
			continue
		}
		if buf.String() != want {
			t.Errorf("runArgs(%v) printed %q, want %q", args, buf.String(), want)
		}
	}

	var buf bytes.Buffer
	if err := runArgs([]string{"version", "extra"}, &buf); err == nil {
		t.Fatalf("runArgs([version extra]) = nil, want usage error")
	}
}
