// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dotenv_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/mdhender/pbem/internal/dotenv"
)

func TestLoadInvalidEnvironment(t *testing.T) {
	loader := dotenv.New(fstest.MapFS{})
	for _, tc := range []struct {
		env  string
		want error
	}{
		{"", dotenv.ErrMissingEnvironment},
		{"staging", dotenv.ErrUnknownEnvironment},
		{"Development", dotenv.ErrUnknownEnvironment},
	} {
		t.Run(tc.env, func(t *testing.T) {
			if err := loader.Load(tc.env); !errors.Is(err, tc.want) {
				t.Fatalf("Load(%q) = %v, want %v", tc.env, err, tc.want)
			}
		})
	}
}

func TestLoadPrecedence(t *testing.T) {
	for _, env := range []string{"development", "test", "production", "agent"} {
		t.Run(env, func(t *testing.T) {
			for _, key := range []string{"DOTENV_TEST_PROCESS", "DOTENV_TEST_EMPTY", "DOTENV_TEST_ENV_LOCAL", "DOTENV_TEST_LOCAL", "DOTENV_TEST_ENV", "DOTENV_TEST_BASE"} {
				// Register restoration before removing any inherited value.
				t.Setenv(key, "")
				if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("DOTENV_TEST_PROCESS", "process")
			t.Setenv("DOTENV_TEST_EMPTY", "")

			fsys := fstest.MapFS{}
			for path, data := range map[string]string{
				".env." + env + ".local": "DOTENV_TEST_PROCESS=file\nDOTENV_TEST_EMPTY=file\nDOTENV_TEST_ENV_LOCAL=env-local\n",
				".env.local":             "DOTENV_TEST_ENV_LOCAL=local\nDOTENV_TEST_LOCAL=local\n",
				".env." + env:            "DOTENV_TEST_ENV_LOCAL=env\nDOTENV_TEST_LOCAL=env\nDOTENV_TEST_ENV=env\n",
				".env":                   "DOTENV_TEST_ENV_LOCAL=base\nDOTENV_TEST_LOCAL=base\nDOTENV_TEST_ENV=base\nDOTENV_TEST_BASE=base\n",
			} {
				fsys[path] = &fstest.MapFile{Data: []byte(data)}
			}

			if err := dotenv.New(fsys).Load(env); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{
				"DOTENV_TEST_PROCESS":   "process",
				"DOTENV_TEST_EMPTY":     "",
				"DOTENV_TEST_ENV_LOCAL": "env-local",
				"DOTENV_TEST_LOCAL":     "local",
				"DOTENV_TEST_ENV":       "env",
				"DOTENV_TEST_BASE":      "base",
			} {
				if got, ok := os.LookupEnv(key); !ok || got != want {
					t.Errorf("%s = %q (set=%t), want %q", key, got, ok, want)
				}
			}
		})
	}
}

func TestLoadSkipsMissingAndNonRegularFiles(t *testing.T) {
	fsys := fstest.MapFS{}
	loader := dotenv.New(fsys)
	if err := loader.Load("agent"); err != nil {
		t.Fatalf("Load with no files: %v", err)
	}
	fsys[".env.agent.local"] = &fstest.MapFile{Mode: fs.ModeDir}
	t.Setenv("DOTENV_TEST_FALLBACK", "")
	if err := os.Unsetenv("DOTENV_TEST_FALLBACK"); err != nil {
		t.Fatal(err)
	}
	fsys[".env"] = &fstest.MapFile{Data: []byte("DOTENV_TEST_FALLBACK=base\n")}
	if err := loader.Load("agent"); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DOTENV_TEST_FALLBACK"); got != "base" {
		t.Fatalf("fallback = %q, want base", got)
	}
}

func TestLoadStatError(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = ".env.agent.local"
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}
	err := dotenv.Load("agent")
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("Load = %v, want wrapped ELOOP", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != path {
		t.Fatalf("Load = %v, want PathError for %s", err, path)
	}
}

func TestLoadParseError(t *testing.T) {
	const path = ".env.agent.local"
	fsys := fstest.MapFS{
		path: &fstest.MapFile{Data: []byte("BROKEN='unterminated\n")},
	}
	if err := dotenv.New(fsys).Load("agent"); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("Load = %v, want parse error identifying %s", err, path)
	}
}

func TestLoadWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DOTENV_TEST_WORKING_DIR", "")
	if err := os.Unsetenv("DOTENV_TEST_WORKING_DIR"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".env", []byte("DOTENV_TEST_WORKING_DIR=working-directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dotenv.Load("agent"); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DOTENV_TEST_WORKING_DIR"); got != "working-directory" {
		t.Fatalf("value = %q, want working-directory", got)
	}
}

type permStatFS struct{}

func (permStatFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
}

func (permStatFS) Stat(name string) (fs.FileInfo, error) {
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrPermission}
}

type permReadFS struct {
	inner fstest.MapFS
}

func (p permReadFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
}

func (p permReadFS) Stat(name string) (fs.FileInfo, error) {
	return fs.Stat(p.inner, name)
}

func TestLoadSkipsStatPermissionError(t *testing.T) {
	if err := dotenv.New(permStatFS{}).Load("production"); err != nil {
		t.Fatalf("Load on unsearchable fs = %v, want nil", err)
	}
}

func TestLoadFailsOnUnreadableExistingFile(t *testing.T) {
	const path = ".env.production.local"
	fsys := permReadFS{
		inner: fstest.MapFS{
			path: &fstest.MapFile{Data: []byte("DOTENV_TEST_SECRET=1\n")},
		},
	}
	err := dotenv.New(fsys).Load("production")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Load on unreadable file = %v, want wrapped fs.ErrPermission", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("Load error %q should identify %s", err.Error(), path)
	}
}

func TestLoadUnsearchableWorkingDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
	})
	if err := dotenv.Load("production"); err != nil {
		t.Fatalf("Load in unsearchable working directory = %v, want nil", err)
	}
}

func TestValidateEnv(t *testing.T) {
	for _, env := range []string{"development", "test", "production", "agent"} {
		if err := dotenv.ValidateEnv(env); err != nil {
			t.Errorf("ValidateEnv(%q) = %v, want nil", env, err)
		}
	}
	if err := dotenv.ValidateEnv(""); !errors.Is(err, dotenv.ErrMissingEnvironment) {
		t.Errorf("ValidateEnv(\"\") = %v, want ErrMissingEnvironment", err)
	}
	if err := dotenv.ValidateEnv("staging"); !errors.Is(err, dotenv.ErrUnknownEnvironment) {
		t.Errorf("ValidateEnv(\"staging\") = %v, want ErrUnknownEnvironment", err)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pbemd.env")
	content := "# comment\nDOTENV_TEST_FILE_EXISTING=from-file\nDOTENV_TEST_FILE_EMPTY=from-file\nDOTENV_TEST_FILE_NEW=hello world\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("DOTENV_TEST_FILE_EXISTING", "from-process")
	t.Setenv("DOTENV_TEST_FILE_EMPTY", "")
	t.Setenv("DOTENV_TEST_FILE_NEW", "")
	if err := os.Unsetenv("DOTENV_TEST_FILE_NEW"); err != nil {
		t.Fatal(err)
	}

	if err := dotenv.LoadFile(path); err != nil {
		t.Fatalf("LoadFile = %v", err)
	}
	for key, want := range map[string]string{
		"DOTENV_TEST_FILE_EXISTING": "from-process",
		"DOTENV_TEST_FILE_EMPTY":    "",
		"DOTENV_TEST_FILE_NEW":      "hello world",
	} {
		if got, ok := os.LookupEnv(key); !ok || got != want {
			t.Errorf("%s = %q (set=%t), want %q", key, got, ok, want)
		}
	}

	if err := dotenv.LoadFile(filepath.Join(dir, "missing.env")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("LoadFile missing = %v, want fs.ErrNotExist", err)
	}

	badPath := filepath.Join(dir, "broken.env")
	if err := os.WriteFile(badPath, []byte("BROKEN='unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dotenv.LoadFile(badPath); err == nil || !strings.Contains(err.Error(), badPath) {
		t.Fatalf("LoadFile broken = %v, want error identifying %s", err, badPath)
	}
}

func TestLoadOptionalFile(t *testing.T) {
	dir := t.TempDir()

	// Missing file is skipped.
	if err := dotenv.LoadOptionalFile(filepath.Join(dir, "missing.env")); err != nil {
		t.Fatalf("LoadOptionalFile missing = %v, want nil", err)
	}

	// Directory is skipped.
	if err := dotenv.LoadOptionalFile(dir); err != nil {
		t.Fatalf("LoadOptionalFile directory = %v, want nil", err)
	}

	// Regular file is loaded without overwriting process env.
	path := filepath.Join(dir, "pbemd.env")
	if err := os.WriteFile(path, []byte("DOTENV_TEST_OPT_KEY=from-opt\nDOTENV_TEST_OPT_PRESET=from-opt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOTENV_TEST_OPT_PRESET", "preset")
	t.Setenv("DOTENV_TEST_OPT_KEY", "")
	if err := os.Unsetenv("DOTENV_TEST_OPT_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := dotenv.LoadOptionalFile(path); err != nil {
		t.Fatalf("LoadOptionalFile = %v", err)
	}
	if got := os.Getenv("DOTENV_TEST_OPT_KEY"); got != "from-opt" {
		t.Errorf("DOTENV_TEST_OPT_KEY = %q, want from-opt", got)
	}
	if got := os.Getenv("DOTENV_TEST_OPT_PRESET"); got != "preset" {
		t.Errorf("DOTENV_TEST_OPT_PRESET = %q, want preset", got)
	}

	if os.Geteuid() != 0 {
		// Unsearchable parent directory is skipped.
		lockedDir := filepath.Join(dir, "locked")
		if err := os.Mkdir(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockedDir, "pbemd.env"), []byte("DOTENV_TEST_LOCKED=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })
		if err := dotenv.LoadOptionalFile(filepath.Join(lockedDir, "pbemd.env")); err != nil {
			t.Fatalf("LoadOptionalFile in unsearchable dir = %v, want nil", err)
		}

		// Unreadable file in searchable directory returns permission error.
		unreadable := filepath.Join(dir, "unreadable.env")
		if err := os.WriteFile(unreadable, []byte("DOTENV_TEST_UNREADABLE=1\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
		if err := dotenv.LoadOptionalFile(unreadable); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("LoadOptionalFile unreadable file = %v, want fs.ErrPermission", err)
		}
	}
}
