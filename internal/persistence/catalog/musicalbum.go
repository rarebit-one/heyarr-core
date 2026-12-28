package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// AlbumEvidence identifies the exact primary that supplied the match.
// Equal bytes on another asset do not confer visibility to this evidence.
type AlbumEvidence struct {
	WorkID, MatchedDigest, SourceAssetID string
}

// AlbumCandidate is one immutable result. Zero numbers and empty strings
// denote unknown fields. An authoritative miss is an unresolved result.
type AlbumCandidate struct {
	AlbumEvidence
	MetadataVersion             int
	SourceKind                  string // embedded or exact_recording
	AlbumName, AlbumArtist      string
	Year                        int
	CoverHash                   string
	ReleaseID, ReleaseGroupID   string
	Disc, Position, TotalTracks int
	Resolution                  string
	AuthoritativeNegative       bool
	Provenance                  string
}

// InsertAlbumCandidate derives the replay key from the complete typed result.
// The fixed field order includes source identity, even for identical displays.
func (c *Catalog) InsertAlbumCandidate(ctx context.Context, a AlbumCandidate) error {
	return c.insertAlbumCandidate(ctx, a, nil, nil)
}

// InsertAlbumCandidateWithCover records private CAS metadata and recovery bytes
// atomically. Only the canonical result includes the private digest.
func (c *Catalog) InsertAlbumCandidateWithCover(ctx context.Context, a AlbumCandidate, art FetchedArtwork, data []byte) error {
	a.CoverHash = art.BlobHash
	return c.insertAlbumCandidate(ctx, a, &art, data)
}

func (c *Catalog) insertAlbumCandidate(ctx context.Context, a AlbumCandidate, art *FetchedArtwork, recovery []byte) error {
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	key := fmt.Sprintf("%x", sha256.Sum256(data))
	ordinaryCover := a.CoverHash
	if art != nil {
		ordinaryCover = "" // The legacy column references ordinary blobs.
	}
	return c.changeMusicAlbum(ctx, a.AlbumEvidence, func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, `INSERT INTO music_album_candidates
			(work_id,matched_digest,metadata_version,result_key,source_asset_id,source_kind,
			 album_name,album_artist,year,cover_hash,release_id,release_group_id,disc,position,
			 total_tracks,resolution,authoritative_negative,provenance)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(work_id,matched_digest,metadata_version,result_key) DO NOTHING`,
			a.WorkID, a.MatchedDigest, a.MetadataVersion, key, a.SourceAssetID, a.SourceKind,
			a.AlbumName, a.AlbumArtist, a.Year, nullString(ordinaryCover), a.ReleaseID, a.ReleaseGroupID,
			a.Disc, a.Position, a.TotalTracks, a.Resolution, a.AuthoritativeNegative, a.Provenance)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 || art == nil {
			return n != 0, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO music_album_private_covers
			(work_id,matched_digest,metadata_version,result_key,digest,mime,size,recovery_bytes)
			VALUES (?,?,?,?,?,?,?,?)`, a.WorkID, a.MatchedDigest, a.MetadataVersion, key,
			art.BlobHash, art.MIME, art.Size, recovery)
		return err == nil, err
	})
}

// AlbumCandidates lists raw evidence, including history. Consumers must
// check currency and caller visibility before choosing a display result.
func (c *Catalog) AlbumCandidates(ctx context.Context, workID string) ([]AlbumCandidate, error) {
	rows, err := c.db.Reader().QueryContext(ctx, `SELECT matched_digest,metadata_version,source_asset_id,
		source_kind,album_name,album_artist,year,coalesce(digest,cover_hash,''),release_id,release_group_id,
		disc,position,total_tracks,resolution,authoritative_negative,provenance
		FROM music_album_candidates LEFT JOIN music_album_private_covers
		USING(work_id,matched_digest,metadata_version,result_key)
		WHERE work_id=? ORDER BY matched_digest,metadata_version,result_key`, workID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AlbumCandidate
	for rows.Next() {
		var a AlbumCandidate
		a.WorkID = workID
		if err := rows.Scan(&a.MatchedDigest, &a.MetadataVersion, &a.SourceAssetID, &a.SourceKind,
			&a.AlbumName, &a.AlbumArtist, &a.Year, &a.CoverHash, &a.ReleaseID, &a.ReleaseGroupID,
			&a.Disc, &a.Position, &a.TotalTracks, &a.Resolution, &a.AuthoritativeNegative, &a.Provenance); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AlbumDisplay preserves explicit nulls separately from clearing the override.
type AlbumDisplay struct {
	AlbumName *string
	Year      *int
	CoverHash *string
}

// AlbumOverride records a Work's display edit, its source and its revision.
type AlbumOverride struct {
	AlbumEvidence
	AlbumDisplay
	SourceKind string
	Revision   int64
	Cleared    bool
}

// ErrAlbumRevision means the expected override revision is stale.
var ErrAlbumRevision = errors.New("catalog: stale album override revision")

// AlbumOverride returns revision zero before the first edit. A cleared row
// retains the last revision so a delayed edit cannot resurrect it.
func (c *Catalog) AlbumOverride(ctx context.Context, workID string) (AlbumOverride, error) {
	return readAlbumOverride(ctx, c.db.Reader(), workID)
}

func readAlbumOverride(ctx context.Context, q rowQuerier, workID string) (AlbumOverride, error) {
	var o AlbumOverride
	o.WorkID = workID
	err := q.QueryRowContext(ctx, `SELECT matched_digest,source_asset_id,source_kind,revision,
		cleared,album_name,year,cover_hash FROM music_album_overrides WHERE work_id=?`, workID).
		Scan(&o.MatchedDigest, &o.SourceAssetID, &o.SourceKind, &o.Revision,
			&o.Cleared, &o.AlbumName, &o.Year, &o.CoverHash)
	if errors.Is(err, sql.ErrNoRows) {
		o.Cleared = true
		return o, nil
	}
	return o, err
}

// SetAlbumOverride replaces the display fields at the expected revision.
func (c *Catalog) SetAlbumOverride(ctx context.Context, e AlbumEvidence, expected int64, display AlbumDisplay) error {
	return c.writeAlbumOverride(ctx, e, expected, display, false)
}

// ClearAlbumOverride clears the display fields and keeps the latest revision.
func (c *Catalog) ClearAlbumOverride(ctx context.Context, e AlbumEvidence, expected int64) error {
	return c.writeAlbumOverride(ctx, e, expected, AlbumDisplay{}, true)
}

func (c *Catalog) writeAlbumOverride(ctx context.Context, e AlbumEvidence, expected int64, d AlbumDisplay, clear bool) error {
	return c.changeMusicAlbum(ctx, e, func(tx *sql.Tx) (bool, error) {
		old, err := readAlbumOverride(ctx, tx, e.WorkID)
		if err != nil {
			return false, err
		}
		if old.Revision != expected {
			return false, ErrAlbumRevision
		}
		if clear && old.Cleared {
			return false, nil
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO music_album_overrides
			(work_id,matched_digest,source_asset_id,revision,cleared,album_name,year,cover_hash)
			VALUES (?,?,?,?,?,?,?,?)
			ON CONFLICT(work_id) DO UPDATE SET matched_digest=excluded.matched_digest,
				source_asset_id=excluded.source_asset_id,revision=excluded.revision,cleared=excluded.cleared,
				album_name=excluded.album_name,year=excluded.year,cover_hash=excluded.cover_hash
			WHERE (matched_digest,source_asset_id,cleared,album_name,year,cover_hash) IS NOT
				(excluded.matched_digest,excluded.source_asset_id,excluded.cleared,
				 excluded.album_name,excluded.year,excluded.cover_hash)`,
			e.WorkID, e.MatchedDigest, e.SourceAssetID, expected+1, clear, d.AlbumName, d.Year, d.CoverHash)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n != 0, err
	})
}

func (c *Catalog) changeMusicAlbum(ctx context.Context, evidence AlbumEvidence, change func(*sql.Tx) (bool, error)) error {
	var pending []events.Event
	err := c.db.InTx(ctx, func(tx *sql.Tx) error {
		var present int
		err := tx.QueryRowContext(ctx, `SELECT 1
			FROM works w JOIN editions e ON e.work_id=w.id JOIN assets a ON a.edition_id=e.id
			WHERE w.id=? AND w.content_type='music' AND w.work_key LIKE 'music-recording:%'
			AND a.id=? AND a.role='primary' AND a.missing_since IS NULL AND a.blob_hash=?
			AND json_extract(w.attributes,'$.metadata_matched_blob')=a.blob_hash`,
			evidence.WorkID, evidence.SourceAssetID, evidence.MatchedDigest).Scan(&present)
		if err != nil {
			return fmt.Errorf("catalog: checking matched recording asset: %w", err)
		}
		changed, err := change(tx)
		if err != nil || !changed {
			return err
		}
		e, err := c.events.EmitTx(ctx, tx, events.TypeWorkUpdated, "work", evidence.WorkID, map[string]any{
			"work_id": evidence.WorkID, "fields": []string{"music_album"},
		})
		if err != nil {
			return err
		}
		pending = append(pending, e)
		return nil
	})
	if err != nil {
		return err
	}
	c.events.Publish(pending...)
	return nil
}

// AlbumBackfillCursor tracks progress through Works for one metadata version.
type AlbumBackfillCursor struct {
	MetadataVersion int
	AfterWorkID     string
	Completed       bool
}

// AlbumBackfill returns the saved cursor or a starting cursor for a new version.
func (c *Catalog) AlbumBackfill(ctx context.Context, version int) (AlbumBackfillCursor, error) {
	cursor := AlbumBackfillCursor{MetadataVersion: version}
	err := c.db.Reader().QueryRowContext(ctx, `SELECT after_work_id,completed FROM music_album_backfill
		WHERE metadata_version=?`, version).Scan(&cursor.AfterWorkID, &cursor.Completed)
	if errors.Is(err, sql.ErrNoRows) {
		return cursor, nil
	}
	return cursor, err
}

// AdvanceAlbumBackfillTx shares the batch transaction. Late retries cannot
// move a cursor backwards or reopen a completed version. If changed is true,
// the caller must publish the returned event only after the batch commits.
func (c *Catalog) AdvanceAlbumBackfillTx(ctx context.Context, tx *sql.Tx, cursor AlbumBackfillCursor) (event events.Event, changed bool, err error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO music_album_backfill(metadata_version,after_work_id,completed)
		VALUES (?,?,?) ON CONFLICT(metadata_version) DO UPDATE SET
		after_work_id=excluded.after_work_id,completed=excluded.completed
		WHERE completed=0 AND (excluded.after_work_id>after_work_id
			OR (excluded.after_work_id=after_work_id AND excluded.completed=1))`,
		cursor.MetadataVersion, cursor.AfterWorkID, cursor.Completed)
	if err != nil {
		return events.Event{}, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return events.Event{}, false, err
	}
	event, err = c.events.EmitTx(ctx, tx, events.TypeAlbumBackfillAdvanced, "music_album_backfill",
		strconv.Itoa(cursor.MetadataVersion), map[string]any{
			"metadata_version": cursor.MetadataVersion,
			"after_work_id":    cursor.AfterWorkID,
			"completed":        cursor.Completed,
		})
	return event, err == nil, err
}
