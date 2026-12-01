// Package ddl embeds the ClickHouse schema of the showback engine.
package ddl

import "embed"

// FS holds the ordered DDL statements (one statement per file, applied by
// filename order). The `{{database}}` token is replaced at apply time.
//
//go:embed *.sql
var FS embed.FS
