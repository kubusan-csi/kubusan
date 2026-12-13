// SPDX-License-Identifier: Apache-2.0

// Package pluginassets embeds the built OpenShift Console plugin
// assets (issue #385).  consoleplugin/web is the webpack
// Module-Federation project that produces them; dist/ is checked in
// on purpose so the Go build and the PR pipeline need no node
// toolchain, the CI console-plugin job rebuilds it and fails on any
// diff, and the Containerfile rebuilds it again into the image with
// the release version stamped into the manifest (issue #383).
//
// The assets are served by internal/consoleplugin; nothing here
// interprets them.
package pluginassets

import (
	"embed"
	"io/fs"
)

// all: keeps the embed insensitive to any future dot- or
// underscore-prefixed build output (none today).
//
//go:embed all:web/dist
var dist embed.FS

// Dist returns the plugin asset tree rooted where the ConsolePlugin
// CR's basePath points: plugin-manifest.json at the root, the entry
// script and the chunk files next to it.
func Dist() (fs.FS, error) {
	sub, err := fs.Sub(dist, "web/dist")
	if err != nil {
		return nil, err
	}
	// Fail early (at server startup, not at first request) when the
	// manifest is missing: without it the console cannot load us.
	if _, err := fs.Stat(sub, "plugin-manifest.json"); err != nil {
		return nil, err
	}
	return sub, nil
}
