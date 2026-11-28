// Copyright (c) 2026 Michael D Henderson.
// SPDX-License-Identifier: MIT

package pbem

import (
	"github.com/maloquacious/semver"
)

var (
	version = semver.Version{
		Major:      0,
		Minor:      10,
		Patch:      0,
		PreRelease: "alpha",
	}
)

func Version() semver.Version {
	return version
}
