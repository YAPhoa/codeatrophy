// Package skills embeds the companion skills, so that the MCP server can
// serve them to clients that support the skills extension.
package skills

import "embed"

// FS holds each skill as a folder at its root, named for the skill:
// codeatrophy/SKILL.md and the files beside it.
//
//go:embed codeatrophy
var FS embed.FS
