package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
)

const (
	// AlbumJobType identifies the durable per-primary resolution job.
	AlbumJobType = "resolve_recording_album"
	// AlbumMetadataVersion scopes both immutable evidence and the cursor.
	AlbumMetadataVersion = 1
	albumBatchSize       = 10
	albumBatchLimit      = 2
)

const heldRecording = ` FROM works w JOIN editions e ON e.work_id=w.id JOIN assets a ON a.edition_id=e.id
 WHERE w.content_type='music' AND w.work_key LIKE 'music-recording:%'
 AND a.role='primary' AND a.missing_since IS NULL
 AND a.blob_hash=json_extract(w.attributes,'$.metadata_matched_blob')`

// AlbumRecordingID rechecks queued evidence before spending a lookup.
func (c *Catalog) AlbumRecordingID(ctx context.Context, e AlbumEvidence) (string, error) {
	var key string
	err := c.db.Reader().QueryRowContext(ctx, "SELECT w.work_key"+heldRecording+` AND w.id=? AND a.id=? AND a.blob_hash=?`, e.WorkID, e.SourceAssetID, e.MatchedDigest).Scan(&key)
	return strings.TrimPrefix(key, "music-recording:"), err
}

func (c *Catalog) queueAlbum(ctx context.Context, tx *sql.Tx, e AlbumEvidence) ([]events.Event, error) {
	var done bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM music_album_candidates
 WHERE work_id=? AND matched_digest=? AND metadata_version=? AND source_asset_id=? AND (resolution='resolved' OR authoritative_negative=1))`,
		e.WorkID, e.MatchedDigest, AlbumMetadataVersion, e.SourceAssetID).Scan(&done)
	if err != nil || done {
		return nil, err
	}
	priority := jobs.DefaultPriority + 10
	return jobs.EnqueueTx(ctx, tx, c.events, c.clock.Now(), jobs.EnqueueOptions{
		Type: AlbumJobType, Payload: e, Priority: &priority,
		DedupeKey: fmt.Sprintf("%s:%d:%s:%s:%s", AlbumJobType, AlbumMetadataVersion, e.WorkID, e.SourceAssetID, e.MatchedDigest),
	})
}

// BackfillAlbums reads at most two pages per beat. Page outside the writer
// lock. Concurrent matches enqueue independently and stale jobs recheck.
func (c *Catalog) BackfillAlbums(ctx context.Context) error {
	cursor, err := c.AlbumBackfill(ctx, AlbumMetadataVersion)
	if err != nil {
		return err
	}
	for range albumBatchLimit {
		if cursor.Completed {
			break
		}
		page, err := c.albumPage(ctx, cursor.AfterWorkID)
		if err != nil {
			return err
		}
		var pending []events.Event
		err = c.db.InTx(ctx, func(tx *sql.Tx) error {
			for _, e := range page {
				queued, err := c.queueAlbum(ctx, tx, e)
				if err != nil {
					return err
				}
				pending = append(pending, queued...)
				cursor.AfterWorkID = e.WorkID
			}
			cursor.Completed = len(page) < albumBatchSize
			event, changed, err := c.AdvanceAlbumBackfillTx(ctx, tx, cursor)
			if changed {
				pending = append(pending, event)
			}
			return err
		})
		if err != nil {
			return err
		}
		c.events.Publish(pending...)
	}
	return nil
}

func (c *Catalog) albumPage(ctx context.Context, after string) ([]AlbumEvidence, error) {
	// One deterministic source per Work even when several primaries share bytes.
	rows, err := c.db.Reader().QueryContext(ctx, "SELECT w.id,a.blob_hash,min(a.id)"+heldRecording+`
 AND w.id>? GROUP BY w.id ORDER BY w.id LIMIT ?`, after, albumBatchSize)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var page []AlbumEvidence
	for rows.Next() {
		var e AlbumEvidence
		if err := rows.Scan(&e.WorkID, &e.MatchedDigest, &e.SourceAssetID); err != nil {
			return nil, err
		}
		page = append(page, e)
	}
	return page, rows.Err()
}
