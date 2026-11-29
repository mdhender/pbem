// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dotenv wraps the joho/godotenv package to load environment files.
package dotenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/joho/godotenv"
	"github.com/mdhender/pbem/internal/cerrs"
)

const (
	ErrMissingEnvironment = cerrs.Error("missing environment")
	ErrUnknownEnvironment = cerrs.Error("unknown environment")
)

// Loader loads environment files from a filesystem into the process environment.
type Loader struct {
	fsys fs.FS
}

// New creates a loader that reads environment files from the root of fsys.
// The filesystem must not be nil.
func New(fsys fs.FS) *Loader {
	return &Loader{fsys: fsys}
}

// ValidateEnv checks that env is one of the supported environments:
// "development", "test", "production", or "agent".
func ValidateEnv(env string) error {
	if env == "" {
		return ErrMissingEnvironment
	}
	if env != "development" && env != "test" && env != "production" && env != "agent" {
		return ErrUnknownEnvironment
	}
	return nil
}

// Load loads environment files from the working directory.
// See Loader.Load for supported environments and precedence.
func Load(env string) error {
	return New(os.DirFS(".")).Load(env)
}

// LoadFile loads environment variables from a single file into the process
// environment without overwriting variables that are already set.
func LoadFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return applyBytes(path, data)
}

// LoadOptionalFile loads environment variables from path if it exists as a
// regular file in a searchable directory. Missing files, non-regular files,
// and permission errors on stat (unsearchable parent directories) are ignored;
// read errors on an existing file and parse errors are returned.
func LoadOptionalFile(path string) error {
	sb, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if !sb.Mode().IsRegular() {
		return nil
	}
	return LoadFile(path)
}

// Load uses the `joho/godotenv` parser to load environment files from the loader's filesystem.
//
// The env must be one of "development", "test", "production", or "agent".
// The "agent" environment is reserved for the coding agent's local work.
//
// Load the following files depending on `env`, with the first file having the highest precedence,
// and .env having the lowest precedence:
//
// Priority  Filename__________   .gitignore?  Secrets?  Notes_______________________________
// Highest   .env.{{env}}.local   Yes          Yes       Environment-specific local overrides
// 2nd       .env.local           Yes          Yes       Local overrides
// 3rd       .env.{{env}}         No           Never     Shared environment-specific variables
// Lowest    .env                 No           Never     Shared for all environments
//
// Load never overwrites a variable that is already set, even if it is empty.
// The real process environment always wins over every file, and the first file
// in the list below that defines a key wins over the later ones.
//
// Missing files, non-regular files, and permission errors on stat (such as when
// the process working directory cannot be searched by the current user) are
// skipped. If a file exists in a searchable directory but cannot be opened or
// parsed, Load returns an error.
//
// WARNING: we are incompatible with bkeepers/dotenv since we load `.env.local` in test.
// Read https://github.com/bkeepers/dotenv/issues/418 for the history of this decision.
func (l *Loader) Load(env string) error {
	if err := ValidateEnv(env); err != nil {
		return err
	}

	for _, path := range []string{
		".env." + env + ".local", // highest priority: .env.{{env}}.local
		".env.local",             // 2nd     priority: .env.local
		".env." + env,            // 3rd     priority: .env.{{env}}
		".env",                   // lowest  priority: .env
	} {
		// verify path exists and is a regular file
		sb, err := fs.Stat(l.fsys, path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if !sb.Mode().IsRegular() {
			continue
		}
		data, err := fs.ReadFile(l.fsys, path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := applyBytes(path, data); err != nil {
			return err
		}
	}

	return nil
}

func applyBytes(path string, data []byte) error {
	values, err := godotenv.UnmarshalBytes(data)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for key, value := range values {
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
	return nil
}
