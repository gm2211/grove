// Package formaltools carries the installer of Specify and its tools, and its pins, inside grove, so
// a macOS VM made from an older image is brought up to them at boot (internal/fleet/formaltools.go).
package formaltools

import "embed"

// Files is install.sh and everything it reads.
//
//go:embed install.sh pins/*.env npm/package.json npm/package-lock.json
var Files embed.FS
