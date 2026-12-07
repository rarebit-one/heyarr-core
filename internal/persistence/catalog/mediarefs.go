package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// What "a media record references this blob" means, once, for everything that
// asks (#958): release intent (corestore, through MediaReferences), GC's checks
// at reclaim and unlink (wantedAtReclaim, GuardUnlink), the integrity read
// (Blobs, Blob) and the restricted-read check (corestore's IsVaultBlob). A blob
// is media when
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

// MediaReferences is the media catalog's corestore.MediaReferences, and GC's
// check at reclaim and unlink: whether a media record (above) references
// blobHash, read inside tx, so it sees that transaction's writes. Every table
// it reads is in every database this catalog opens; on one without them it
// fails, and every caller fails closed on that.
func MediaReferences(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	var referenced bool
	if err := tx.QueryRowContext(ctx, mediaReferencesQuery, blobHash).Scan(&referenced); err != nil {
		return false, fmt.Errorf("catalog: reading the media references: %w", err)
	}
	return referenced, nil
}
