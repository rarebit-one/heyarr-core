package corestore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// MediaTables is the Media that answers from the shared migration chain's
// media tables (#975 option c): assets, scanned library files and derived
// thumbnails, read with neutral SQL and no media-package import. On a media
// node those tables are live (persistence/catalog's Media is this type); on a
// Mnemosyne database still on the shared chain they are legacy, empty or not,
// and this is what keeps its release intent and GC exactly as they were until
// the database has its own chain and NoMedia can be proved (#975 Stage 1).
//
// It holds no state and makes no no-media claim: it must never embed NoMedia,
// whose marker would make New refuse it on exactly the databases that need it
// (those whose media tables hold rows).
type MediaTables struct{}

var _ Media = MediaTables{}

// What "a media record references this blob" means, once, for everything that
// asks (#958): release intent, GC's checks at reclaim and unlink, the integrity
// read and the restricted-read check. A blob is media when
//
//   - an asset points at it;
//   - a scanned library file has its hash; or
//   - it is a READY derived thumbnail (ADR-0109). An undecodable row has no
//     thumbnail bytes to keep.
//
// It is written as one SQL expression over a blob hash, so a reader that runs
// outside a transaction can embed it in its own query and a writer can ask it
// inside its transaction, and the two cannot drift: change the list here and
// every caller follows.
const mediaReferencesTemplate = `(EXISTS (SELECT 1 FROM assets WHERE blob_hash = {blob})
	OR EXISTS (SELECT 1 FROM scanned_files WHERE blob_hash = {blob})
	OR EXISTS (SELECT 1 FROM derived_thumbnails WHERE thumb_hash = {blob} AND status = 'ready'))`

// mediaReferencedSQL is the definition above over the SQL expression blob: a
// column, or a parameter.
func mediaReferencedSQL(blob string) string {
	return strings.ReplaceAll(mediaReferencesTemplate, "{blob}", blob)
}

// mediaReferencesQuery asks the definition of one hash, bound once as ?1.
var mediaReferencesQuery = `SELECT ` + mediaReferencedSQL("?1")

// mediaCountTemplate counts the media records that keep a blob's bytes, for
// the integrity read's reference count: its assets and the ready thumbnails it
// is. A scanned library file is media (above) but keeps no CAS bytes, so it is
// not counted; the read uses the definition above to keep its release hidden.
const mediaCountTemplate = `((SELECT count(*) FROM assets a WHERE a.blob_hash = {blob})
	+ (SELECT count(*) FROM derived_thumbnails dt WHERE dt.thumb_hash = {blob} AND dt.status = 'ready'))`

// desiredBlobsQuery is the canonical blob set: every blob a live asset still
// accounts for.
//
// # Why assets and not the blobs table
//
// `blobs` is every blob this node has ever hashed, including ones nothing
// references any more — which is exactly what garbage collection is about to
// reclaim (ADR-0018). Replicating those would mean shipping bytes to a second
// site so that a sweep can delete them at both ends, and worse, it would race
// the sweep: a blob could be transferred and collected in either order.
//
// # Linked assets are absent by construction (ADR-0020)
//
// There is no source_class filter in this query and there must not be one. A
// linked asset has no blob — the schema's own CHECK enforces blob_hash IS NULL
// for it — so `blob_hash IS NOT NULL` excludes it as a consequence of the data
// model rather than as a rule someone remembered to write.
//
// missing_since is respected for the same reason: an asset whose bytes have
// gone is not something to go and replicate.
const desiredBlobsQuery = `
		SELECT DISTINCT blob_hash FROM assets
		 WHERE blob_hash IS NOT NULL AND missing_since IS NULL
		 ORDER BY blob_hash`

// desiredTemplate is the same predicate asked of one blob (IsBlobDesired).
const desiredTemplate = `EXISTS (SELECT 1 FROM assets WHERE blob_hash = {blob} AND missing_since IS NULL)`

// ReferencedTx is the definition above inside tx, so it sees that
// transaction's writes. Every table it reads is in every database on the
// shared chain; on one without them it fails, and every caller fails closed.
func (MediaTables) ReferencedTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	var referenced bool
	if err := tx.QueryRowContext(ctx, mediaReferencesQuery, blobHash).Scan(&referenced); err != nil {
		return false, fmt.Errorf("catalog: reading the media references: %w", err)
	}
	return referenced, nil
}

// ReferencedSQL is the definition over the SQL expression blob.
func (MediaTables) ReferencedSQL(blob string) string { return mediaReferencedSQL(blob) }

// ReferenceCountSQL counts blob's assets and the ready thumbnails it is.
func (MediaTables) ReferenceCountSQL(blob string) string {
	return strings.ReplaceAll(mediaCountTemplate, "{blob}", blob)
}

// DesiredBlobsQuery is the canonical blob set from live assets.
func (MediaTables) DesiredBlobsQuery() string { return desiredBlobsQuery }

// DesiredSQL is canonical-set membership over the SQL expression blob.
func (MediaTables) DesiredSQL(blob string) string {
	return strings.ReplaceAll(desiredTemplate, "{blob}", blob)
}

// ReclaimedTx removes the derived thumbnails of a reclaimed source blob
// (ADR-0109), emitting thumbnail.deleted per row, in the reclaim's
// transaction.
func (MediaTables) ReclaimedTx(ctx context.Context, tx *sql.Tx, log *events.Log, blobHash string) ([]events.Event, error) {
	return deleteThumbnailsForSource(ctx, tx, log, blobHash)
}

// MissingTx marks the assets a missing blob backed missing, emitting
// asset.missing per asset newly marked, in MarkMissing's transaction.
func (MediaTables) MissingTx(
	ctx context.Context, tx *sql.Tx, log *events.Log, blobHash, peerID, stamp string,
) ([]events.Event, error) {
	newlyMissing, err := assetsNewlyMissing(ctx, tx, blobHash)
	if err != nil {
		return nil, err
	}
	if len(newlyMissing) > 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE assets SET missing_since = ?, updated_at = ? WHERE blob_hash = ? AND missing_since IS NULL`,
			stamp, stamp, blobHash); err != nil {
			return nil, fmt.Errorf("catalog: marking assets of %s missing: %w", blobHash, err)
		}
	}
	var pending []events.Event
	for _, assetID := range newlyMissing {
		ev, err := log.EmitTx(ctx, tx, events.TypeAssetMissing, "asset", assetID, map[string]any{
			"blob_hash": blobHash,
			"peer_id":   peerID,
			"reason":    "bytes are not in the content store",
		})
		if err != nil {
			return nil, err
		}
		pending = append(pending, ev)
	}
	return pending, nil
}

// DeleteThumbnailsForSourceTx removes every derived_thumbnails row of
// sourceHash inside tx, emitting thumbnail.deleted per row on log, and returns
// the events for the caller to publish after the commit. It is MediaTables'
// ReclaimedTx; the media catalog's DeleteThumbnailsForSource wraps it.
func DeleteThumbnailsForSourceTx(ctx context.Context, tx *sql.Tx, log *events.Log, sourceHash string) ([]events.Event, error) {
	return deleteThumbnailsForSource(ctx, tx, log, sourceHash)
}

func deleteThumbnailsForSource(
	ctx context.Context, tx *sql.Tx, log *events.Log, sourceHash string,
) ([]events.Event, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT bucket, recipe, status, thumb_hash
		FROM derived_thumbnails
		WHERE source_hash = ?`, sourceHash)
	if err != nil {
		return nil, fmt.Errorf("catalog: querying derived thumbnails for source %s: %w", sourceHash, err)
	}
	defer func() { _ = rows.Close() }()

	type row struct {
		bucket    int
		recipe    int
		status    string
		thumbHash sql.NullString
	}
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.bucket, &r.recipe, &r.status, &r.thumbHash); err != nil {
			return nil, fmt.Errorf("catalog: reading derived thumbnails for source %s: %w", sourceHash, err)
		}
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: reading derived thumbnails for source %s: %w", sourceHash, err)
	}
	_ = rows.Close()

	if len(found) == 0 {
		return nil, nil
	}

	_, err = tx.ExecContext(ctx, `DELETE FROM derived_thumbnails WHERE source_hash = ?`, sourceHash)
	if err != nil {
		return nil, fmt.Errorf("catalog: deleting derived thumbnails for source %s: %w", sourceHash, err)
	}

	pending := make([]events.Event, 0, len(found))
	for _, r := range found {
		payload := map[string]any{
			"source_hash": sourceHash,
			"bucket":      r.bucket,
			"recipe":      r.recipe,
			"status":      r.status,
		}
		if r.thumbHash.Valid {
			payload["thumb_hash"] = r.thumbHash.String
		}
		ev, err := log.EmitTx(ctx, tx, events.TypeThumbnailDeleted, "blob", sourceHash, payload)
		if err != nil {
			return nil, fmt.Errorf("catalog: emitting thumbnail deleted event for source %s bucket %d: %w", sourceHash, r.bucket, err)
		}
		pending = append(pending, ev)
	}
	return pending, nil
}

// assetsNewlyMissing lists the assets that would transition to missing.
func assetsNewlyMissing(ctx context.Context, tx *sql.Tx, hash string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM assets WHERE blob_hash = ? AND missing_since IS NULL`, hash)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading assets of %s: %w", hash, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("catalog: reading assets of %s: %w", hash, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("catalog: reading assets of %s: %w", hash, err)
	}
	return out, nil
}
