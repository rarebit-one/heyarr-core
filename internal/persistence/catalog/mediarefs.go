package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
)

// What "a media record references this blob" means, once, for everything that
// asks (#958): release intent, GC's checks at reclaim and unlink, the integrity
// read and the restricted-read check, all in the shared ledger (corestore),
// which asks it through Media below. A blob is media when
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

// MediaReferences is the transaction form of the definition above, and
// Media's ReferencedTx: whether a media record references blobHash, read
// inside tx, so it sees that transaction's writes. Every table it reads is in
// every database this catalog opens; on one without them it fails, and every
// caller fails closed on that.
func MediaReferences(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	var referenced bool
	if err := tx.QueryRowContext(ctx, mediaReferencesQuery, blobHash).Scan(&referenced); err != nil {
		return false, fmt.Errorf("catalog: reading the media references: %w", err)
	}
	return referenced, nil
}

// mediaCountTemplate counts the media records that keep a blob's bytes, for
// the integrity read's reference count: its assets and the ready thumbnails it
// is. A scanned library file is media (above) but keeps no CAS bytes, so it is
// not counted; the read uses the definition above to keep its release hidden.
const mediaCountTemplate = `((SELECT count(*) FROM assets a WHERE a.blob_hash = {blob})
	+ (SELECT count(*) FROM derived_thumbnails dt WHERE dt.thumb_hash = {blob} AND dt.status = 'ready'))`

// Media is heyarr's corestore.Media: the definition above in both forms, and
// the media rows a reclaim or a lost blob changes. catalog.New builds the
// ledger with it, so release intent and GC on a media node weigh assets,
// scanned library files and thumbnails. It holds no state.
type Media struct{}

var _ corestore.Media = Media{}

// ReferencedTx is MediaReferences.
func (Media) ReferencedTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	return MediaReferences(ctx, tx, blobHash)
}

// ReferencedSQL is the definition over the SQL expression blob.
func (Media) ReferencedSQL(blob string) string { return mediaReferencedSQL(blob) }

// ReferenceCountSQL counts blob's assets and the ready thumbnails it is.
func (Media) ReferenceCountSQL(blob string) string {
	return strings.ReplaceAll(mediaCountTemplate, "{blob}", blob)
}

// ReclaimedTx removes the derived thumbnails of a reclaimed source blob
// (ADR-0109), emitting thumbnail.deleted per row, in the reclaim's
// transaction.
func (Media) ReclaimedTx(ctx context.Context, tx *sql.Tx, log *events.Log, blobHash string) ([]events.Event, error) {
	return deleteThumbnailsForSource(ctx, tx, log, blobHash)
}

// MissingTx marks the assets a missing blob backed missing, emitting
// asset.missing per asset newly marked, in MarkMissing's transaction.
func (Media) MissingTx(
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
