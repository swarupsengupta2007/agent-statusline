package hud

import (
	"database/sql"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite" // pure Go: keeps the binary static
)

// OpenRO opens a SQLite file read-only. It connects lazily, so a missing file
// surfaces as a query error, which callers treat as "no data".
func OpenRO(path string, busyMS int) *sql.DB {
	u := url.URL{Path: path}
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(%d)", u.EscapedPath(), busyMS))
	if err != nil {
		return nil
	}
	db.SetMaxOpenConns(1)
	return db
}
