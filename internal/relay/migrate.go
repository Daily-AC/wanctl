package relay

import (
	"database/sql"
	"embed"
	"io/fs"

	"wanctl/internal/relay/migrate"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

func runMigrations(db *sql.DB, files fs.FS) error {
	return migrate.Run(db, files)
}
