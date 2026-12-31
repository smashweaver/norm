// Package version reports the norm compiler version.
//
// It intentionally imports only the Go standard library so that the version
// package never introduces a runtime dependency, and generated application
// files never depend on it.
package version

import (
	"runtime/debug"
	"strings"
)

// Module is the canonical Go module path for the norm compiler.
const Module = "github.com/smashweaver/norm"

// Default is the pre-release version reported for untagged local builds.
const Default = "0.1.0-alpha"

// Version is the build-time override target. Set it at build time with:
//
//	go build -ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.1" ./cmd/norm
var Version = Default

// String returns the resolved version: an explicit build-time override wins,
// then a tagged module version from runtime/debug.ReadBuildInfo, then Default.
func String() string {
	return resolve(Version, debug.ReadBuildInfo)
}

// resolve turns a configured override plus embedded build information into the
// reported version string. Whitespace-only or default configured values fall
// back to the embedded module version when it is not "(devel)", and otherwise
// to Default.
func resolve(configured string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	configured = strings.TrimSpace(configured)
	if configured != "" && configured != Default {
		return trimLeadingV(configured)
	}
	if readBuildInfo != nil {
		if info, ok := readBuildInfo(); ok && info != nil {
			mv := strings.TrimSpace(info.Main.Version)
			if mv != "" && mv != "(devel)" {
				return trimLeadingV(mv)
			}
		}
	}
	return Default
}

// trimLeadingV strips a leading "v" only when it prefixes a semantic version
// (a "v" followed by an ASCII digit), preserving custom labels like
// "verify-local".
func trimLeadingV(s string) string {
	if len(s) >= 2 && s[0] == 'v' && s[1] >= '0' && s[1] <= '9' {
		return s[1:]
	}
	return s
}
