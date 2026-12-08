package baseline

import "database/sql"

// SetAfterFabricStamp installs a hook that runs between the two chains'
// stamps inside the adoption transaction, for the rollback test, and
// returns a function restoring the previous one.
func SetAfterFabricStamp(hook func(*sql.Tx) error) (restore func()) {
	prev := afterFabricStamp
	afterFabricStamp = hook
	return func() { afterFabricStamp = prev }
}
