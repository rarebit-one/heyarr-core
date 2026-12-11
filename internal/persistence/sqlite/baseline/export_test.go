package baseline

import (
	"context"
	"database/sql"
)

// SetAfterFabricStamp installs a hook that runs between the two chains'
// stamps inside the adoption transaction, for the rollback test, and
// returns a function restoring the previous one.
func SetAfterFabricStamp(hook func(*sql.Tx) error) (restore func()) {
	prev := afterFabricStamp
	afterFabricStamp = hook
	return func() { afterFabricStamp = prev }
}

// CountInformational runs the rehearsal's informational counts over the
// tables in present, so a test can drive them with a context of its choice.
func CountInformational(ctx context.Context, q *sql.DB, present []string) (BeforeReport, error) {
	var b BeforeReport
	err := countInformational(ctx, q, present, &b)
	return b, err
}
