// Package migrations embeds the SQL migration files so that the binary
// applies the schema without needing the source tree next to it.
package migrations

import "embed"

// FS holds every *.sql file in this directory, applied in filename order.
//
//go:embed *.sql
var FS embed.FS
