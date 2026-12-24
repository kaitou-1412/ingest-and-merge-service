// Package data embeds the synthetic exports loaded at startup and by replay.
package data

import "embed"

//go:embed lakeshore/*.json northfield/*.json
var Files embed.FS
