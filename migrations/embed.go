// Package migrations embeds the PostgreSQL schema migrations and the demo
// seed of org-agent.
//
// Files follow two naming schemes:
//
//   - NNNN_name.sql is a versioned migration. It is applied exactly once, in
//     version order, and must never change after it has been released: the
//     migrator stores a checksum and refuses to start when it differs.
//   - R__name.sql is a repeatable script. It is not applied by the migrator
//     but run on demand (the demo seed, see postgres.SeedDemoData) and must
//     therefore be safe to run any number of times.
package migrations

import "embed"

// FS holds every *.sql file of this directory.
//
//go:embed *.sql
var FS embed.FS

// DemoSeedFile is the name of the repeatable demo-data script in FS. It
// reads its reference day from the transaction-local setting
// org_agent.seed_today (a YYYY-MM-DD date in the organisation time zone).
const DemoSeedFile = "R__demo_data.sql"
