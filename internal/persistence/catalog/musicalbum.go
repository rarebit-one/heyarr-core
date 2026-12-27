package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/rarebit-one/heyarr-core/internal/events"
)

// Album persistence invariants
//
// A release ID or normalized tag key owns one stable album ID. Any current
// recording (pinned or automatic) may advance its metadata version. Older
// writers may join but cannot change shared fields. At equal versions take
// the greatest (year, title, artist), prefer embedded art then source/hash,
// and prefer complete lists (least ordered list on ties). Partial lists
// union positions, preferring known recording IDs then stable track values.
// Missing art and partial lists never displace embedded art or complete lists.
//
// A choice belongs to the current matched bytes. Neither a pin nor a refresh
// may regress their version. Pins override automatic release selection.
// Equal-version automatic choices use stable values, never local album IDs.
// Removal and pin clearing compare the observed Work, digest, version, album,
// position, resolution, source and pin so delayed requests cannot act on a
// replacement. Only a committed change emits an event.

// MusicAlbumTrack identifies a release position even when no local Asset exists.
type MusicAlbumTrack struct {
	Disc, Position             int
	Title, Artist, RecordingID string
}

// MusicAlbum holds shared metadata. ID is assigned locally on first write.
// Only a complete list supplies a total.
type MusicAlbum struct {
	ID, ReleaseID, Title, AlbumArtist string
	Year                              int
	CoverHash, CoverSource            string
	TracksComplete                    bool
	Tracks                            []MusicAlbumTrack
}

// RecordingAlbum is one lookup result. Zero positions are unknown. An empty
// album title records a single without manufacturing a release.
type RecordingAlbum struct {
	WorkID, MatchedDigest string
	MetadataVersion       int
	Resolution, Source    string
	Disc, Position        int
	PinnedReleaseID       string // read only; only explicit pin operations change it
	Album                 MusicAlbum
}

func checkCurrentRecording(ctx context.Context, tx *sql.Tx, workID, digest string) error {
	var present int
	return tx.QueryRowContext(ctx, `SELECT 1
	FROM works w JOIN editions e ON e.work_id=w.id JOIN assets a ON a.edition_id=e.id
	WHERE w.id=? AND w.content_type='music' AND w.work_key LIKE 'music-recording:%'
	AND a.role='primary' AND a.missing_since IS NULL AND a.blob_hash=?
	AND json_extract(w.attributes,'$.metadata_matched_blob')=a.blob_hash`, workID, digest).Scan(&present)
}

// RecordingAlbum reads the choice and its ordered tracks in one snapshot.
// Replaced bytes hide the result, but the pin survives for the next lookup.
func (c *Catalog) RecordingAlbum(ctx context.Context, workID string) (RecordingAlbum, error) {
	tx, err := c.db.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RecordingAlbum{}, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := readChoice(ctx, tx, workID)
	if err != nil {
		return RecordingAlbum{}, err
	}
	if err := checkCurrentRecording(ctx, tx, workID, r.MatchedDigest); err != nil {
		return RecordingAlbum{}, err
	}
	if r.Album.ID != "" {
		r.Album, err = readMusicAlbum(ctx, tx, r.Album.ID)
	}
	return r, err
}

// MusicAlbumPin is independent of the bytes the previous lookup inspected.
func (c *Catalog) MusicAlbumPin(ctx context.Context, workID string) (string, error) {
	var pin string
	err := c.db.Reader().QueryRowContext(ctx, `SELECT coalesce(pinned_release_id,'') FROM music_recording_albums WHERE work_id=?`, workID).Scan(&pin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return pin, err
}

func readChoice(ctx context.Context, tx *sql.Tx, workID string) (RecordingAlbum, error) {
	r := RecordingAlbum{WorkID: workID}
	err := tx.QueryRowContext(ctx, `SELECT matched_digest,metadata_version,resolution,source,
		coalesce(disc,0),coalesce(position,0),coalesce(pinned_release_id,''),coalesce(album_id,'')
		FROM music_recording_albums WHERE work_id=?`, workID).Scan(&r.MatchedDigest, &r.MetadataVersion,
		&r.Resolution, &r.Source, &r.Disc, &r.Position, &r.PinnedReleaseID, &r.Album.ID)
	return r, err
}

func readMusicAlbum(ctx context.Context, tx *sql.Tx, id string) (MusicAlbum, error) {
	a := MusicAlbum{ID: id}
	err := tx.QueryRowContext(ctx, `SELECT coalesce(release_id,''),title,album_artist,coalesce(year,0),
		coalesce(cover_hash,''),coalesce(cover_source,''),tracks_complete FROM music_albums WHERE id=?`, id).
		Scan(&a.ReleaseID, &a.Title, &a.AlbumArtist, &a.Year, &a.CoverHash, &a.CoverSource, &a.TracksComplete)
	if err != nil {
		return MusicAlbum{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT disc,position,title,artist,coalesce(recording_id,'')
		FROM music_album_tracks WHERE album_id=? ORDER BY disc,position`, id)
	if err != nil {
		return MusicAlbum{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var track MusicAlbumTrack
		if err := rows.Scan(&track.Disc, &track.Position, &track.Title, &track.Artist, &track.RecordingID); err != nil {
			return MusicAlbum{}, err
		}
		a.Tracks = append(a.Tracks, track)
	}
	return a, rows.Err()
}

// RecordMusicAlbum applies automated metadata. A competing release cannot
// replace a pin, even if the lookup started before the pin was set.
func (c *Catalog) RecordMusicAlbum(ctx context.Context, r RecordingAlbum) error {
	return c.writeMusicAlbum(ctx, r, false)
}

// PinMusicAlbum chooses a release whose track list identifies this recording.
func (c *Catalog) PinMusicAlbum(ctx context.Context, r RecordingAlbum) error {
	return c.writeMusicAlbum(ctx, r, true)
}

// RemoveMusicAlbum forgets only the unpinned snapshot returned by RecordingAlbum.
func (c *Catalog) RemoveMusicAlbum(ctx context.Context, expected RecordingAlbum) error {
	if expected.PinnedReleaseID != "" {
		return nil
	}
	return c.changeObservedChoice(ctx, expected, "DELETE FROM music_recording_albums")
}

// ClearMusicAlbumPin allows the next refresh to choose another release.
func (c *Catalog) ClearMusicAlbumPin(ctx context.Context, expected RecordingAlbum) error {
	if expected.PinnedReleaseID == "" {
		return nil
	}
	return c.changeObservedChoice(ctx, expected, "UPDATE music_recording_albums SET pinned_release_id=NULL")
}

func (c *Catalog) changeObservedChoice(ctx context.Context, r RecordingAlbum, statement string) error {
	return c.changeMusicAlbum(ctx, r.WorkID, func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, statement+`
			WHERE work_id=? AND matched_digest=? AND metadata_version=?
			AND album_id IS ? AND disc IS nullif(?,0) AND position IS nullif(?,0)
			AND resolution=? AND source=? AND pinned_release_id IS ?`,
			r.WorkID, r.MatchedDigest, r.MetadataVersion, nullString(r.Album.ID),
			r.Disc, r.Position, r.Resolution, r.Source, nullString(r.PinnedReleaseID))
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n != 0, err
	})
}

func (c *Catalog) changeMusicAlbum(ctx context.Context, workID string, change func(*sql.Tx) (bool, error)) error {
	var pending []events.Event
	err := c.db.InTx(ctx, func(tx *sql.Tx) error {
		changed, err := change(tx)
		if err != nil || !changed {
			return err
		}
		e, err := c.events.EmitTx(ctx, tx, events.TypeWorkUpdated, "work", workID, map[string]any{
			"work_id": workID, "fields": []string{"music_album"},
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

func (c *Catalog) writeMusicAlbum(ctx context.Context, r RecordingAlbum, pin bool) error {
	r.Album.ReleaseID = strings.ToLower(strings.TrimSpace(r.Album.ReleaseID))
	return c.changeMusicAlbum(ctx, r.WorkID, func(tx *sql.Tx) (bool, error) {
		if err := checkCurrentRecording(ctx, tx, r.WorkID, r.MatchedDigest); err != nil {
			return false, fmt.Errorf("catalog: album does not name current recording bytes: %w", err)
		}
		old, err := readChoice(ctx, tx, r.WorkID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		sameBytes := old.MatchedDigest == r.MatchedDigest
		if sameBytes && old.MetadataVersion > r.MetadataVersion {
			return false, nil
		}
		r.PinnedReleaseID = old.PinnedReleaseID
		if pin {
			if r.Album.ReleaseID == "" {
				return false, errors.New("catalog: pin requires a release")
			}
			r.PinnedReleaseID = r.Album.ReleaseID
		} else if old.PinnedReleaseID != "" && old.PinnedReleaseID != r.Album.ReleaseID {
			return false, nil
		}
		if (r.Resolution == "resolved") != (r.Album.ReleaseID != "") || r.Album.TracksComplete && len(r.Album.Tracks) == 0 {
			return false, errors.New("catalog: inconsistent album resolution or track list")
		}
		if sameBytes && old.MetadataVersion == r.MetadataVersion {
			if old.Album.ID != "" {
				if err := tx.QueryRowContext(ctx, `SELECT coalesce(release_id,''),title,album_artist,coalesce(year,0)
					FROM music_albums WHERE id=?`, old.Album.ID).Scan(&old.Album.ReleaseID, &old.Album.Title,
					&old.Album.AlbumArtist, &old.Album.Year); err != nil {
					return false, err
				}
			}
			order := compareAlbumChoice(r, old)
			if order < 0 && (!pin || old.PinnedReleaseID != "") {
				return false, nil
			}
			if order == 0 && compareAlbumPosition(r, old) < 0 {
				// The same album can still gain shared metadata.
				r.Disc, r.Position, r.Source = old.Disc, old.Position, old.Source
			}
		}
		id, changed, err := storeMusicAlbum(ctx, tx, r.Album, r.MetadataVersion)
		if err != nil {
			return false, err
		}
		if !changed && old.Album.ID == id && old.MatchedDigest == r.MatchedDigest && old.MetadataVersion == r.MetadataVersion &&
			old.Source == r.Source && old.Resolution == r.Resolution && old.Disc == r.Disc && old.Position == r.Position && old.PinnedReleaseID == r.PinnedReleaseID {
			return false, nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO music_recording_albums
			(work_id,album_id,matched_digest,metadata_version,resolution,source,disc,position,pinned_release_id)
			VALUES (?,?,?,?,?,?,nullif(?,0),nullif(?,0),?)
			ON CONFLICT(work_id) DO UPDATE SET album_id=excluded.album_id,matched_digest=excluded.matched_digest,
			metadata_version=excluded.metadata_version,resolution=excluded.resolution,source=excluded.source,
			disc=excluded.disc,position=excluded.position,pinned_release_id=excluded.pinned_release_id`,
			r.WorkID, nullString(id), r.MatchedDigest, r.MetadataVersion, r.Resolution, r.Source, r.Disc, r.Position, nullString(r.PinnedReleaseID))
		if err != nil {
			return false, err
		}
		if id != "" {
			return true, checkAlbumAssociations(ctx, tx, id)
		}
		return true, nil
	})
}

// Check the stored list after the upsert. An incomplete lookup can retain a
// complete list, and replacing it can invalidate another recording's choice.
// Only unpinned choices can match a track with an unknown recording ID.
func checkAlbumAssociations(ctx context.Context, tx *sql.Tx, id string) error {
	var invalid bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM music_recording_albums r JOIN works w ON w.id=r.work_id
		JOIN music_albums a ON a.id=r.album_id
		WHERE r.album_id=? AND (a.tracks_complete OR r.pinned_release_id IS NOT NULL
			OR EXISTS (SELECT 1 FROM music_album_tracks t
				WHERE t.album_id=r.album_id AND t.disc=r.disc AND t.position=r.position))
		AND ((r.pinned_release_id IS NOT NULL AND a.release_id IS NOT r.pinned_release_id)
		OR NOT EXISTS (
			SELECT 1 FROM music_album_tracks t WHERE t.album_id=r.album_id
			AND ((r.pinned_release_id IS NULL AND t.recording_id IS NULL)
				OR 'music-recording:' || t.recording_id = w.work_key COLLATE NOCASE)
			AND (r.disc IS NULL OR r.disc=t.disc)
			AND (r.position IS NULL OR r.position=t.position))))`, id).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return errors.New("catalog: recording conflicts with release or track list")
	}
	return nil
}

func albumTagKey(a MusicAlbum) string {
	normalize := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	return fmt.Sprintf("%q/%q/%d", normalize(a.AlbumArtist), normalize(a.Title), a.Year)
}

// Compare the semantic keys before creating any rows. At the same version
// use ascending resolution name, then descending release or tag key.
func compareAlbumChoice(a, b RecordingAlbum) int {
	if a.Resolution != b.Resolution {
		return cmp.Compare(b.Resolution, a.Resolution)
	}
	if a.Album.ReleaseID != "" || b.Album.ReleaseID != "" {
		return cmp.Compare(a.Album.ReleaseID, b.Album.ReleaseID)
	}
	return cmp.Compare(albumTagKey(a.Album), albumTagKey(b.Album))
}

func compareAlbumPosition(a, b RecordingAlbum) int {
	return cmp.Or(cmp.Compare(a.Disc, b.Disc), cmp.Compare(a.Position, b.Position), cmp.Compare(a.Source, b.Source))
}

func compareTracks(a, b MusicAlbumTrack) int {
	return cmp.Or(cmp.Compare(a.Disc, b.Disc), cmp.Compare(a.Position, b.Position),
		cmp.Compare(b.RecordingID, a.RecordingID), cmp.Compare(b.Title, a.Title), cmp.Compare(b.Artist, a.Artist))
}

func compareCovers(a, b MusicAlbum) int {
	if (a.CoverSource == "embedded") != (b.CoverSource == "embedded") {
		if a.CoverSource == "embedded" {
			return 1
		}
		return -1
	}
	return cmp.Or(cmp.Compare(a.CoverSource, b.CoverSource), cmp.Compare(a.CoverHash, b.CoverHash))
}

func storeMusicAlbum(ctx context.Context, tx *sql.Tx, a MusicAlbum, version int) (string, bool, error) {
	if a.Title == "" {
		if a.ReleaseID != "" || a.CoverHash != "" || len(a.Tracks) > 0 {
			return "", false, errors.New("catalog: album metadata without title")
		}
		return "", false, nil
	}
	var key string
	if a.ReleaseID == "" {
		key = albumTagKey(a)
	}
	var storedVersion int
	err := tx.QueryRowContext(ctx, `SELECT id,metadata_version FROM music_albums WHERE release_id=? OR provisional_key=?`,
		nullString(a.ReleaseID), nullString(key)).Scan(&a.ID, &storedVersion)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		a.ID = uuid.Must(uuid.NewV7()).String()
	case err != nil:
		return "", false, err
	case version < storedVersion:
		// An older choice can still join the album, but cannot rewrite it.
		return a.ID, false, nil
	default:
		old, err := readMusicAlbum(ctx, tx, a.ID)
		if err != nil {
			return "", false, err
		}
		tied := version == storedVersion
		if tied && cmp.Or(cmp.Compare(a.Year, old.Year), cmp.Compare(a.Title, old.Title),
			cmp.Compare(a.AlbumArtist, old.AlbumArtist)) < 0 {
			a.Year, a.Title, a.AlbumArtist = old.Year, old.Title, old.AlbumArtist
		}
		if a.CoverHash == "" || old.CoverSource == "embedded" && a.CoverSource != "embedded" ||
			tied && compareCovers(a, old) < 0 {
			a.CoverHash, a.CoverSource = old.CoverHash, old.CoverSource
		}
		a.Tracks = slices.Clone(a.Tracks)
		if !old.TracksComplete && !a.TracksComplete {
			a.Tracks = mergePartialTracks(old.Tracks, a.Tracks, tied)
		}
		slices.SortFunc(a.Tracks, compareTracks)
		if old.TracksComplete && (!a.TracksComplete || tied && slices.CompareFunc(old.Tracks, a.Tracks, compareTracks) < 0) {
			a.Tracks, a.TracksComplete = old.Tracks, true
		}
		if tied && old.Title == a.Title && old.AlbumArtist == a.AlbumArtist && old.Year == a.Year && old.CoverHash == a.CoverHash &&
			old.CoverSource == a.CoverSource && old.TracksComplete == a.TracksComplete && slices.Equal(old.Tracks, a.Tracks) {
			return a.ID, false, nil
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO music_albums
		(id,release_id,provisional_key,title,album_artist,year,cover_hash,cover_source,tracks_complete,metadata_version)
		VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET metadata_version=excluded.metadata_version,title=excluded.title,album_artist=excluded.album_artist,
		year=excluded.year,cover_hash=excluded.cover_hash,cover_source=excluded.cover_source,tracks_complete=excluded.tracks_complete`,
		a.ID, nullString(a.ReleaseID), nullString(key), a.Title, a.AlbumArtist, nullYear(a.Year), nullString(a.CoverHash), nullString(a.CoverSource), a.TracksComplete, version)
	if err != nil {
		return "", false, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM music_album_tracks WHERE album_id=?`, a.ID); err != nil {
		return "", false, err
	}
	for _, t := range a.Tracks {
		_, err = tx.ExecContext(ctx, `INSERT INTO music_album_tracks(album_id,disc,position,title,artist,recording_id)
			VALUES(?,?,?,?,?,?)`, a.ID, t.Disc, t.Position, t.Title, t.Artist, nullString(t.RecordingID))
		if err != nil {
			return "", false, err
		}
	}
	return a.ID, true, nil
}

// A partial lookup supplies no evidence against omitted positions or IDs.
func mergePartialTracks(old, incoming []MusicAlbumTrack, tied bool) []MusicAlbumTrack {
	remaining := make(map[[2]int]MusicAlbumTrack, len(old))
	for _, track := range old {
		remaining[[2]int{track.Disc, track.Position}] = track
	}
	for i, track := range incoming {
		key := [2]int{track.Disc, track.Position}
		if previous, ok := remaining[key]; ok && tied && compareTracks(previous, track) < 0 {
			incoming[i] = previous
		} else if track.RecordingID == "" {
			incoming[i].RecordingID = remaining[key].RecordingID
		}
		delete(remaining, key)
	}
	for _, track := range remaining {
		incoming = append(incoming, track)
	}
	return incoming
}
