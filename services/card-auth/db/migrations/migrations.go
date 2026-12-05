// Package migrations embeds card-auth's goose migrations so tests can apply them without a CLI.
package migrations

import "embed"

// FS holds the *.sql migration files.
//
//go:embed *.sql
var FS embed.FS
