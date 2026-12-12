package report

import (
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// SQLite's upstream WAL-reset race is fixed by these release branches.
// Report maintenance uses several connections; keep the bundled driver on a
// fixed engine. Builds opting into a system SQLite must meet the same gate.
func TestSQLiteWALResetFixAvailable(t *testing.T) {
	version, number, _ := sqlite3.Version()
	fixed := number >= 3051003 || number >= 3050007 && number < 3051000 || number >= 3044006 && number < 3045000
	if !fixed {
		t.Fatalf("SQLite %s predates the WAL-reset fix; use the declared bundled driver or a fixed system SQLite", version)
	}
}
