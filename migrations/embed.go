package migrations

import "embed"

// FS holds all embedded idempotent SQL migration files.
//
//go:embed *.sql
var FS embed.FS
