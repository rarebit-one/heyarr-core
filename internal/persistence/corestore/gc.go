package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/events"
)

// Garbage collection and integrity over the ledger (ADR-0018, #779): the
// integrity.Catalog the fabric's collector and checker run on. It left the
// media catalog (#975) so a ledger built without it can run GC. Everything
// here reads the neutral tables (blobs, replicas, pins, taken placements,
// releases, durability evidence, quarantine); what media has to say about a
// blob is the store's Media, asked in the same query or transaction.

var _ integrity.Catalog = (*Store)(nil)

// Why a release was cleared, as blob.release_cleared names it, when a sweep
// finds a released blob referenced again.
const wantedByReference = "referenced"

// Blobs lists every blob with its reference count and grace-window mark.
//
// The reference count is computed rather than stored. A denormalised counter is
// faster and is exactly the kind of thing that drifts silently: one missed
// decrement and garbage collection deletes content somebody is still using,
// irreversibly and with no error anywhere. The count is read from the rows that
// hold the references (pins, taken placements, and the media records the
// store's Media counts; see blobRecordsQuery), which are the only things that
// can be right. On a media node those media lookups are index scans
// (assets_by_blob for assets).
//
// Under a no-media claim it first probes for media rows, so a dry run's counts
// fail closed on a database where "no media" is false.
func (c *Store) Blobs(ctx context.Context) ([]integrity.Blob, error) {
	if err := c.probeNoMediaRead(ctx); err != nil {
		return nil, err
	}
	rows, err := c.db.Reader().QueryContext(ctx, c.blobRecordsQuery+` ORDER BY b.hash`)
	if err != nil {
		return nil, fmt.Errorf("catalog: listing blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []integrity.Blob
	for rows.Next() {
		b, err := scanBlob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: listing blobs: %w", err)
	}
	return out, nil
}

// Blob reads one blob's integrity record.
func (c *Store) Blob(ctx context.Context, h hashing.Hash) (integrity.Blob, error) {
	if err := c.probeNoMediaRead(ctx); err != nil {
		return integrity.Blob{}, err
	}
	row := c.db.Reader().QueryRowContext(ctx, c.blobRecordsQuery+` WHERE b.hash = ?`, h.String())
	b, err := scanBlob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return integrity.Blob{}, fmt.Errorf("%w: %s", integrity.ErrUnknownBlob, h)
	}
	return b, err
}

// blobRecordsQuery is the integrity read for Blobs and Blob over media: each
// blob's reference count, its grace-window mark, its release, and whether a
// media record reaches it (Media.ReferencedSQL, the check release intent makes
// in its transaction). New builds it once per store.
//
// The count is placement pins, taken placements and the media records that
// keep a blob's bytes (Media.ReferenceCountSQL: on a media node, assets and
// ready thumbnails). A scanned library file is not counted: it is media without
// being a reference that keeps CAS bytes, and GC's reclaim refuses it on its
// own. What it does do is hide a release: see scanBlob.
func blobRecordsQuery(media Media) string {
	return `
		SELECT b.hash, b.size, b.unreferenced_since,
		       (SELECT count(*) FROM placement_pins p WHERE p.blob_hash = b.hash)
		       + (SELECT count(*) FROM peer_placements pp WHERE pp.blob_hash = b.hash)
		       + ` + media.ReferenceCountSQL("b.hash") + `,
		       ` + media.ReferencedSQL("b.hash") + `,
		       r.released_at, r.cause
		FROM blobs b
		LEFT JOIN blob_releases r ON r.blob_hash = b.hash`
}

// rowScanner is what a *sql.Row and a *sql.Rows have in common. It is not
// called `scanner`: this package imports internal/scanner (M1-12), and a local
// type of that name shadows the package for the whole file.
type rowScanner interface{ Scan(dest ...any) error }

func scanBlob(s rowScanner) (integrity.Blob, error) {
	var (
		raw, since      sql.NullString
		released, cause sql.NullString
		size            int64
		refs            int
		media           bool
	)
	if err := s.Scan(&raw, &size, &since, &refs, &media, &released, &cause); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return integrity.Blob{}, err
		}
		return integrity.Blob{}, fmt.Errorf("catalog: reading a blob: %w", err)
	}
	h, err := hashing.Parse(raw.String)
	if err != nil {
		// The schema's CHECK constraint makes this unreachable through any
		// path Heyarr writes. If it happens, someone edited the database by
		// hand, and inventing a hash to carry on with would be worse.
		return integrity.Blob{}, fmt.Errorf("catalog: blob %q is not a valid hash: %w", raw.String, err)
	}
	b := integrity.Blob{Hash: h, Size: size, References: refs}
	if since.Valid {
		if t, err := time.Parse(timestampFormat, since.String); err == nil {
			b.UnreferencedSince = t
		}
	}
	// Library media is never released, whatever row says so: a release is
	// not read for an unreferenced blob a media record reaches (in practice a
	// scanned library file, the one media record the count leaves out). A
	// referenced blob shows its release, so the sweep that finds it referenced
	// clears it (#779) rather than leaving it to stand again later.
	if released.Valid && (refs > 0 || !media) {
		if t, err := time.Parse(timestampFormat, released.String); err == nil {
			b.ReleasedAt, b.ReleaseCause = t, cause.String
		}
	}
	return b, nil
}

// SelfPinnedHashes returns the set of blob hashes pinned to this peer by a
// placement pin (ADR-0096, #719), or taken from a sibling (ADR-0114), which is
// this node's own desire in the same way. GC uses these to spare pinned-but-untracked
// bytes from the orphan sweep: a vault blob uploaded before #659 had a pin but
// no blobs row, and GC previously reclaimed its bytes as an orphan.
func (c *Store) SelfPinnedHashes(ctx context.Context) (map[string]struct{}, error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT p.blob_hash FROM placement_pins p
		 INNER JOIN peers s ON s.id = p.peer_id AND s.is_self = 1
		 UNION
		 SELECT pp.blob_hash FROM peer_placements pp`)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading self-pinned hashes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]struct{}{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("catalog: reading self-pinned hash: %w", err)
		}
		out[h] = struct{}{}
	}
	return out, rows.Err()
}

// Known reports which of these hashes still have a blobs row.
func (c *Store) Known(ctx context.Context, hashes []hashing.Hash) (map[string]bool, error) {
	out := make(map[string]bool, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}
	// One statement per hash rather than a generated IN list: the caller is a
	// garbage collector about to unlink bytes, the set is small by the time it
	// gets here, and an assembled IN clause is the shape that turns into an
	// injection the day somebody reuses this helper for a wider input.
	stmt, err := c.db.Reader().PrepareContext(ctx, `SELECT 1 FROM blobs WHERE hash = ?`)
	if err != nil {
		return nil, fmt.Errorf("catalog: checking known blobs: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, h := range hashes {
		var one int
		err := stmt.QueryRowContext(ctx, h.String()).Scan(&one)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			out[h.String()] = false
		case err != nil:
			return nil, fmt.Errorf("catalog: checking known blob %s: %w", h, err)
		default:
			out[h.String()] = true
		}
	}
	return out, nil
}

// MarkVerified stamps a successful verification on this peer's replica.
//
// A replica that was corrupt or missing and now verifies is a state transition
// and emits replica.present. One that was already present is not: a deep fsck
// over a healthy library would otherwise emit one event per blob, which is a
// hundred thousand records of nothing having happened.
func (c *Store) MarkVerified(ctx context.Context, h hashing.Hash, at time.Time) error {
	peerID, err := c.SelfPeer(ctx)
	if err != nil {
		return err
	}
	stamp := at.UTC().Format(timestampFormat)

	var pending []events.Event
	err = c.db.InTx(ctx, func(tx *sql.Tx) error {
		previous, size, err := replicaState(ctx, tx, h.String(), peerID)
		if err != nil {
			return err
		}
		if size == 0 {
			if err := tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash = ?`, h.String()).
				Scan(&size); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("catalog: reading blob size for %s: %w", h, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, verified_at, updated_at)
			VALUES (?, ?, 'present', ?, ?, ?)
			ON CONFLICT (blob_hash, peer_id) DO UPDATE SET
				state = 'present', bytes_present = excluded.bytes_present,
				verified_at = excluded.verified_at, updated_at = excluded.updated_at`,
			h.String(), peerID, size, stamp, stamp); err != nil {
			return fmt.Errorf("catalog: stamping verification of %s: %w", h, err)
		}
		if previous == "present" {
			return nil
		}
		ev, err := c.events.EmitTx(ctx, tx, events.TypeReplicaPresent, "blob", h.String(), map[string]any{
			"peer_id":       peerID,
			"bytes_present": size,
			"previous":      previous,
			"verified":      true,
		})
		if err != nil {
			return err
		}
		pending = append(pending, ev)
		return nil
	})
	if err != nil {
		return err
	}
	c.events.Publish(pending...)
	return nil
}

// MarkCorrupt records a failed verification and appends the quarantine ledger
// entry.
//
// The ledger is the difference between quarantine and a shrug. ADR-0018 keeps
// the bytes because they are evidence — frequently evidence that an external
// tool rewrote the operator's own file through a shared inode (#43) — and
// evidence nobody can date, explain or locate is not evidence.
func (c *Store) MarkCorrupt(ctx context.Context, corruption integrity.Corruption, at time.Time) error {
	peerID, err := c.SelfPeer(ctx)
	if err != nil {
		return err
	}
	stamp := at.UTC().Format(timestampFormat)
	hash := corruption.Hash.String()

	var pending []events.Event
	err = c.db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, updated_at)
			VALUES (?, ?, 'corrupt', 0, ?)
			ON CONFLICT (blob_hash, peer_id) DO UPDATE SET
				state = 'corrupt', bytes_present = 0, updated_at = excluded.updated_at`,
			hash, peerID, stamp); err != nil {
			return fmt.Errorf("catalog: marking %s corrupt: %w", hash, err)
		}

		var actual any
		if !corruption.Actual.IsZero() {
			actual = corruption.Actual.String()
		}
		reason := corruption.Detail
		if reason == "" {
			reason = "hash mismatch on verification"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO quarantine (id, blob_hash, peer_id, path, reason, actual_hash, size, detail, quarantined_at)
			VALUES (?, ?, ?, ?, 'hash_mismatch', ?, ?, ?, ?)`,
			uuid.Must(uuid.NewV7()).String(), hash, peerID, corruption.Path,
			actual, corruption.Size, reason, stamp); err != nil {
			return fmt.Errorf("catalog: recording quarantine of %s: %w", hash, err)
		}

		ev, err := c.events.EmitTx(ctx, tx, events.TypeReplicaCorrupt, "blob", hash, map[string]any{
			"peer_id":         peerID,
			"expected":        hash,
			"actual":          corruption.Actual.String(),
			"size":            corruption.Size,
			"quarantine_path": corruption.Path,
			"detail":          reason,
		})
		if err != nil {
			return err
		}
		pending = append(pending, ev)
		return nil
	})
	if err != nil {
		return err
	}
	c.events.Publish(pending...)
	c.log.Warn("blob quarantined", "blob_hash", hash, "actual", corruption.Actual.String(),
		"path", corruption.Path, "detail", corruption.Detail)
	return nil
}

// MarkMissing records that this peer does not hold a blob's bytes, and has the
// media side mark what they backed missing (Media.MissingTx: on a media node,
// the assets that referenced them).
//
// The asset half matters more than the replica half: replicas.state is what
// Milestone 4's placement reads, but assets.missing_since is what tells a user
// the film they think they own is not there.
func (c *Store) MarkMissing(ctx context.Context, h hashing.Hash, at time.Time) error {
	peerID, err := c.SelfPeer(ctx)
	if err != nil {
		return err
	}
	stamp := at.UTC().Format(timestampFormat)
	hash := h.String()

	var pending []events.Event
	err = c.db.InTx(ctx, func(tx *sql.Tx) error {
		previous, _, err := replicaState(ctx, tx, hash, peerID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, updated_at)
			VALUES (?, ?, 'missing', 0, ?)
			ON CONFLICT (blob_hash, peer_id) DO UPDATE SET
				state = 'missing', bytes_present = 0, updated_at = excluded.updated_at`,
			hash, peerID, stamp); err != nil {
			return fmt.Errorf("catalog: marking replica of %s missing: %w", hash, err)
		}

		if previous != "missing" {
			ev, err := c.events.EmitTx(ctx, tx, events.TypeReplicaMissing, "blob", hash, map[string]any{
				"peer_id":  peerID,
				"previous": previous,
			})
			if err != nil {
				return err
			}
			pending = append(pending, ev)
		}
		// The media half: the records these bytes backed (on a media node,
		// its assets) are marked missing in this transaction, their events
		// after the replica's.
		evs, err := c.mediaMissingTx(ctx, tx, hash, peerID, stamp)
		if err != nil {
			return err
		}
		pending = append(pending, evs...)
		return nil
	})
	if err != nil {
		return err
	}
	c.events.Publish(pending...)
	return nil
}

// sweepBatch bounds how many blobs one grace-window transaction touches (#910).
//
// A sweep can mark or clear a whole library at once, and as one transaction
// that held the write lock for as long as it took — long enough for a server
// running beside `heyarr gc`, or the gc beside it, to give up waiting. Each
// row's update is independent and idempotent, so committing in batches changes
// nothing a re-run would not already converge on.
const sweepBatch = 500

// MarkUnreferenced starts the grace window for blobs with no referencing asset.
//
// It deliberately writes nothing but a timestamp. This is the pass that decides
// what garbage collection will be allowed to delete a week from now, and the
// only safe thing for it to do today is say so.
func (c *Store) MarkUnreferenced(ctx context.Context, hashes []hashing.Hash, at time.Time) error {
	if len(hashes) == 0 {
		return nil
	}
	stamp := at.UTC().Format(timestampFormat)
	for batch := range slices.Chunk(hashes, sweepBatch) {
		if err := c.db.InTx(ctx, func(tx *sql.Tx) error {
			for _, h := range batch {
				// The WHERE clause is what makes a re-run idempotent: a second
				// sweep must not restart a window that is already half spent,
				// and must not shorten one either.
				if _, err := tx.ExecContext(ctx,
					`UPDATE blobs SET unreferenced_since = ? WHERE hash = ? AND unreferenced_since IS NULL`,
					stamp, h.String()); err != nil {
					return fmt.Errorf("catalog: marking %s unreferenced: %w", h, err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// ClearUnreferenced ends the grace window for blobs that regained a reference,
// and any release intent they carried (#779).
func (c *Store) ClearUnreferenced(ctx context.Context, hashes []hashing.Hash) error {
	if len(hashes) == 0 {
		return nil
	}
	for batch := range slices.Chunk(hashes, sweepBatch) {
		var pending []events.Event
		err := c.db.InTx(ctx, func(tx *sql.Tx) error {
			pending = nil
			for _, h := range batch {
				if _, err := tx.ExecContext(ctx,
					`UPDATE blobs SET unreferenced_since = NULL WHERE hash = ?`, h.String()); err != nil {
					return fmt.Errorf("catalog: clearing the grace window on %s: %w", h, err)
				}
				evs, err := c.ClearReleaseTx(ctx, tx, h.String(), wantedByReference)
				if err != nil {
					return err
				}
				pending = append(pending, evs...)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			c.events.Publish(pending...)
		}
	}
	return nil
}

// Reclaim removes the catalog's record of a blob and emits blob.reclaimed.
//
// A tracked blob is re-checked first, in this transaction (wantedAtReclaim): a
// pin, a taken placement or a media record that reaches it, an asset included,
// refuses the reclaim as wanted again (#779, #958). Beneath that check,
// assets.blob_hash is ON DELETE RESTRICT, so a blob any asset still points at
// cannot be removed here however wrong the check or the caller's arithmetic
// was: the database refuses and the bytes stay. That backstop is deliberate:
// every other bug in this system costs a re-run, and this one costs the
// operator their content.
func (c *Store) Reclaim(ctx context.Context, h hashing.Hash, size int64, tracked bool, at time.Time) error {
	hash := h.String()
	stamp := at.UTC().Format(timestampFormat)

	var (
		pending     []events.Event
		wantedAgain bool
	)
	err := c.db.InTx(ctx, func(tx *sql.Tx) error {
		pending, wantedAgain = nil, false
		if tracked {
			// The blob is revalidated here, in the transaction that deletes
			// it (#779): wanted again since the sweep read it (a pin or taken
			// placement came back, which nothing else in this transaction
			// would notice), or relied on a release that no longer stands.
			// This attempt's evidence goes with the refusal, so it cannot
			// vouch for a later delete.
			wanted, err := c.wantedAtReclaim(ctx, tx, hash, stamp)
			if err != nil {
				return err
			}
			if wanted {
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM durability_evidence WHERE blob_hash = ? AND recorded_at = ?`, hash, stamp); err != nil {
					return fmt.Errorf("catalog: withdrawing the evidence for %s: %w", hash, err)
				}
				wantedAgain = true
				return nil
			}
			// Defence in depth for ADR-0018's SECOND precondition, mirroring
			// what ON DELETE RESTRICT does for the first (M4-12).
			//
			// The collector evaluates the placement precondition and records
			// what it established, before this call, into a table with no
			// foreign key to `blobs` (00028). If no such row exists then
			// nothing established that these bytes survive anywhere else, and
			// this DELETE is the one that takes the last copy. The database
			// cannot express that as a constraint — the evidence deliberately
			// does not reference the row being deleted — so it is expressed
			// here, at the same seam, for the same reason: a garbage collector
			// that deletes the only copy has destroyed user data with no way
			// back, and it is worth being told twice.
			//
			// Untracked bytes are exempt by construction: they have no `blobs`
			// row, so they are nobody's replica and there is no placement
			// policy for them to satisfy. Their guard is the non-vacuity check
			// on the sweep instead.
			ok, err := hasDurabilityEvidence(ctx, tx, hash)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("catalog: refusing to reclaim %s — nothing recorded that these "+
					"bytes exist anywhere else, and a full peer that garbage-collects the only "+
					"surviving copy has failed at the one thing it exists to do. The placement "+
					"precondition is evaluated and its evidence written before this call "+
					"(ADR-0018, migration 00028)", hash)
			}
			// The media rows derived from this source go with it
			// (Media.ReclaimedTx: on a media node its derived thumbnails,
			// ADR-0109). Their thumb_hash loses its only reference and will be
			// collected by the normal GC grace-window sweep.
			derivedEvs, err := c.mediaReclaimedTx(ctx, tx, hash)
			if err != nil {
				return err
			}
			pending = append(pending, derivedEvs...)
			res, err := tx.ExecContext(ctx, `DELETE FROM blobs WHERE hash = ?`, hash)
			if err != nil {
				return fmt.Errorf("catalog: refusing to reclaim %s — the database rejected the "+
					"delete, which for this table means an asset references it although the "+
					"check above found none (assets.blob_hash is ON DELETE RESTRICT, the "+
					"backstop): %w", hash, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("catalog: reclaiming %s: %w", hash, err)
			}
			if n == 0 {
				// Already gone. Another sweep got there first, which is an
				// ordinary outcome for an idempotent job (ADR-0008).
				return nil
			}
			// The release went with the bytes; a later re-upload of the same
			// hash starts wanted, not released (#779). blob.reclaimed says so.
			if _, err := DeleteReleaseTx(ctx, tx, hash); err != nil {
				return err
			}
		}
		ev, err := c.events.EmitTx(ctx, tx, events.TypeBlobReclaimed, "blob", hash, map[string]any{
			"size":         size,
			"tracked":      tracked,
			"reclaimed_at": stamp,
		})
		if err != nil {
			return err
		}
		pending = append(pending, ev)
		return nil
	})
	if err != nil {
		return err
	}
	if wantedAgain {
		return fmt.Errorf("catalog: not reclaiming %s: %w", hash, integrity.ErrWantedAgain)
	}
	c.events.Publish(pending...)
	return nil
}

// replicaState reads this peer's replica row, reporting "" when there is none.
func replicaState(ctx context.Context, tx *sql.Tx, hash, peerID string) (string, int64, error) {
	var (
		state string
		bytes int64
	)
	err := tx.QueryRowContext(ctx,
		`SELECT state, bytes_present FROM replicas WHERE blob_hash = ? AND peer_id = ?`,
		hash, peerID).Scan(&state, &bytes)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", 0, nil
	case err != nil:
		return "", 0, fmt.Errorf("catalog: reading the replica of %s: %w", hash, err)
	}
	return state, bytes, nil
}

// wantedAtReclaim is the reclaim transaction's own check that a tracked blob
// is still garbage (#779), independent of which evidence row sorts last:
//
//   - nothing may reach it: no placement pin, no taken placement and no media
//     reference (Media.ReferencedTx: on a media node, an asset, a scanned
//     library file or a ready thumbnail). Placement pins have no foreign key, so without this a pin
//     added after the sweep read the blob would not stop the delete. An asset
//     is refused here too, gracefully and with this attempt's evidence
//     withdrawn; ON DELETE RESTRICT stays the backstop beneath it;
//   - if THIS attempt's evidence (recorded at stamp) is the `released` basis,
//     the release and the grace-window mark it recorded must both still be
//     exactly current. A blob wanted and released again since is a new
//     generation (a new released_at, and its mark reset), even if another
//     sweep has already marked it again, and it gets its own full window.
func (c *Store) wantedAtReclaim(ctx context.Context, tx *sql.Tx, blobHash, stamp string) (bool, error) {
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
		media, err := c.mediaReferencedTx(ctx, tx, blobHash)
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
func (c *Store) GuardUnlink(ctx context.Context, h hashing.Hash, unlink func() error) error {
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
			media, err := c.mediaReferencedTx(ctx, tx, hash)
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
