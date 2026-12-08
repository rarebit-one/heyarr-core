// Package rehearsal is the driver for an adoption rehearsal on a copy of a
// real database (#975 Stage 1, ADR-0131). It has no code of its own: its one
// test, built only with -tags rehearsal so CI never lists it as a skip, hands
// the copy to baseline.Rehearse and writes the report.
//
// It is a package of its own so that the box running it compiles only the
// baseline package and its dependencies, not the rest of the repository:
//
//	GOMAXPROCS=1 go test -tags rehearsal -count=1 -timeout 2h -v \
//	    ./internal/persistence/sqlite/baseline/rehearsal \
//	    -args -db=/path/to/snapshot.db -work=/path/to/empty-dir
//
// The snapshot is read only (its hash is taken before and after). The
// working copy, and rehearsal-report.json beside it, go in -work, which must
// be an empty directory that is not the snapshot's own. The test fails unless
// the report says the rehearsal passed. The report is written whenever the
// rehearsal ran, pass or fail; a rehearsal that could not run (a refused
// input) writes nothing. See docs/deploy/schema-adoption-rehearsal.md.
package rehearsal
