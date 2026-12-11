// Package ui embeds the web UI's static files.
package ui

import "embed"

// Static holds ui/static.
//
//go:embed all:static
var Static embed.FS
