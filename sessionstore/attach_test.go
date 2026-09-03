package sessionstore_test

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/sessionstore"
)

func openDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	return db
}

// A host that migrates Models itself gets a working store from Attach without
// the store running a second AutoMigrate behind its back.
func TestAttachUsesTablesTheHostMigrated(t *testing.T) {
	db := openDB(t)
	require.NoError(t, db.AutoMigrate(sessionstore.Models()...))

	store, err := sessionstore.Attach(db)
	require.NoError(t, err)

	ctx := t.Context()
	require.NoError(t, store.SaveTurn(ctx, "s1", history(), harness.StopCauseComplete, harness.UsageTotals{}))
	got, found, err := store.History(ctx, "s1")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Len(t, got, len(history()))
}

// Attach must not migrate: on an empty database the first write fails, which
// is the signal a host wants when its migrator has not run.
func TestAttachDoesNotMigrate(t *testing.T) {
	db := openDB(t)
	store, err := sessionstore.Attach(db)
	require.NoError(t, err)
	assert.Error(t, store.SaveTurn(t.Context(), "s1", history(), harness.StopCauseComplete, harness.UsageTotals{}))
	assert.False(t, db.Migrator().HasTable(&sessionstore.SessionRecord{}))
}

func TestAttachRejectsNilDB(t *testing.T) {
	_, err := sessionstore.Attach(nil)
	assert.Error(t, err)
}

// Models is the whole schema: New migrates exactly these tables and nothing
// else, so a host that migrates Models sees the same database New would make.
func TestModelsCoverEverythingNewMigrates(t *testing.T) {
	viaNew := openDB(t)
	_, err := sessionstore.New(viaNew)
	require.NoError(t, err)
	viaModels := openDB(t)
	require.NoError(t, viaModels.AutoMigrate(sessionstore.Models()...))

	tables := func(db *gorm.DB) []string {
		got, err := db.Migrator().GetTables()
		require.NoError(t, err)
		return got
	}
	assert.ElementsMatch(t, tables(viaNew), tables(viaModels))
}
