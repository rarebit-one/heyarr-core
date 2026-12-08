// Command genbaseline writes the fabric and personal chains' baseline
// migrations (#975, ADR-0131) from a database the legacy chain brings to its
// head in a temporary directory.
//
// It is invoked by scripts/gen.sh, which CI runs before asserting that
// nothing generated has drifted, so a hand edit to a baseline, or a legacy
// migration that changes an owned table without the baseline following, is
// caught there as well as by the package's golden test.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite/baseline"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: genbaseline <baseline-package-directory>")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintf(os.Stderr, "genbaseline: %v\n", err)
		os.Exit(1)
	}
}

func run(out string) error {
	tmp, err := os.MkdirTemp("", "heyarr-genbaseline-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(tmp, "legacy.db")})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := sqlite.Migrate(ctx, db); err != nil {
		return err
	}
	files, err := baseline.Render(ctx, db.Reader())
	if err != nil {
		return err
	}
	for name, content := range files {
		path := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { // #nosec G703 -- the developer's own output directory, under a fixed file name
			return err
		}
		if err := os.WriteFile(path, content, 0o600); err != nil { // #nosec G703 -- the developer's own output directory, under a fixed file name
			return err
		}
	}
	return nil
}
