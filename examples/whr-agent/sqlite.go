package whragent

import (
	"fmt"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/webhookrelay/agent-server-harness/sessionstore"
)

// OpenSQLite opens a local session store, so a single-machine host gets
// resumable conversations without running a database.
//
// sessionstore takes any *gorm.DB, and a backend that already holds one passes
// it straight in — same pool, same logging, same transactions. This helper
// exists for the CLI and for anyone trying the agent out; production is
// sessionstore.OpenPostgres or the host's own handle.
//
// The path is a file. ":memory:" works and is what tests use, but the point of
// a store is surviving a restart, so a file is the useful choice.
func OpenSQLite(path string) (*sessionstore.Store, error) {
	if path == "" {
		return nil, fmt.Errorf("whragent: a database path is required")
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		// gorm's default logger prints every statement at info; the agent's own
		// output is what an operator is reading.
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("whragent: opening %s: %w", path, err)
	}
	store, err := sessionstore.New(db)
	if err != nil {
		return nil, fmt.Errorf("whragent: preparing the session store in %s: %w", path, err)
	}
	return store, nil
}
