package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
)

// Release intent for vault blobs (#779, ADR-0114) is decided in the shared
// ledger (corestore), in the transaction that removed a pin or a taken
// placement. What it cannot know is this catalog's: the media records that keep
// a blob. MediaReferences (mediarefs.go) is that half, handed to the ledger when
// the catalog builds it, so library media is never released. GC's own checks
// below ask the same definition, and stay here with the reclaim they guard.

// Why a release was cleared, as blob.release_cleared names it, when a sweep
// finds a released blob referenced again.
const wantedByReference = "referenced"

// wantedAtReclaim is the reclaim transaction's own check that a tracked blob
// is still garbage (#779), independent of which evidence row sorts last:
//
//   - nothing may reach it: no placement pin, no taken placement and no media
//     reference (MediaReferences: an asset, a scanned library file or a ready
//     thumbnail). Placement pins have no foreign key, so without this a pin
//     added after the sweep read the blob would not stop the delete. An asset
//     is refused here too, gracefully and with this attempt's evidence
//     withdrawn; ON DELETE RESTRICT stays the backstop beneath it;
//   - if THIS attempt's evidence (recorded at stamp) is the `released` basis,
//     the release and the grace-window mark it recorded must both still be
//     exactly current. A blob wanted and released again since is a new
//     generation (a new released_at, and its mark reset), even if another
//     sweep has already marked it again, and it gets its own full window.
func wantedAtReclaim(ctx context.Context, tx *sql.Tx, blobHash, stamp string) (bool, error) {
	var wanted, reliedOnRelease bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM placement_pins WHERE blob_hash = ?)
		    OR EXISTS (SELECT 1 FROM peer_placements WHERE blob_hash = ?),
		       EXISTS (SELECT 1 FROM durability_evidence
		                WHERE blob_hash = ? AND basis = 'released' AND recorded_at = ?)`,
		blobHash, blobHash, blobHash, stamp).Scan(&wanted, &reliedOnRelease); err != nil {
		return false, fmt.Errorf("catalog: checking %s is still garbage before reclaiming it: %w", blobHash, err)
	}
	if !wanted {
		media, err := MediaReferences(ctx, tx, blobHash)
		if err != nil {
			return false, fmt.Errorf("catalog: checking %s is still garbage before reclaiming it: %w", blobHash, err)
		}
		wanted = media
	}
	if wanted || !reliedOnRelease {
		return wanted, nil
	}

	var observedRelease, observedMark, released, since sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT e.released_at, e.unreferenced_since, r.released_at, b.unreferenced_since
		  FROM durability_evidence e
		  LEFT JOIN blob_releases r ON r.blob_hash = e.blob_hash
		  LEFT JOIN blobs b ON b.hash = e.blob_hash
		 WHERE e.blob_hash = ? AND e.basis = 'released' AND e.recorded_at = ?
		 ORDER BY e.id DESC LIMIT 1`, blobHash, stamp).Scan(&observedRelease, &observedMark, &released, &since)
	if err != nil {
		return false, fmt.Errorf("catalog: reading the release generation of %s: %w", blobHash, err)
	}
	same := func(a, b sql.NullString) bool {
		if !a.Valid || !b.Valid {
			return false
		}
		ta, errA := time.Parse(timestampFormat, a.String)
		tb, errB := time.Parse(timestampFormat, b.String)
		return errA == nil && errB == nil && ta.Equal(tb)
	}
	// Anything but the exact generation this attempt decided on is wanted:
	// no release any more, a mark gone NULL, a newer release, a newer mark.
	// Unreadable is not evidence either, so it refuses too.
	return !same(observedRelease, released) || !same(observedMark, since), nil
}

// GuardUnlink runs unlink under the write lock (the writer connection takes it
// up front, _txlock=immediate, so pin and placement writes from any process
// wait), after checking that nothing references blobHash: no blobs row, pin,
// taken placement or media reference. An unreadable check unlinks nothing. See
// integrity.Catalog.GuardUnlink.
func (c *Catalog) GuardUnlink(ctx context.Context, h hashing.Hash, unlink func() error) error {
	hash := h.String()
	wanted := false
	err := c.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM blobs WHERE hash = ?)
			    OR EXISTS (SELECT 1 FROM placement_pins WHERE blob_hash = ?)
			    OR EXISTS (SELECT 1 FROM peer_placements WHERE blob_hash = ?)`,
			hash, hash, hash).Scan(&wanted); err != nil {
			return fmt.Errorf("catalog: checking %s is unreferenced before unlinking it: %w", hash, err)
		}
		if !wanted {
			media, err := MediaReferences(ctx, tx, hash)
			if err != nil {
				return fmt.Errorf("catalog: checking %s is unreferenced before unlinking it: %w", hash, err)
			}
			wanted = media
		}
		if wanted {
			return nil
		}
		return unlink()
	})
	if err != nil {
		return err
	}
	if wanted {
		return fmt.Errorf("catalog: not unlinking %s: %w", hash, integrity.ErrWantedAgain)
	}
	return nil
}
