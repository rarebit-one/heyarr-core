-- +goose Up
-- Release identities and provisional tag groups occupy separate namespaces.
CREATE TABLE music_albums (
    id TEXT PRIMARY KEY,
    release_id TEXT COLLATE NOCASE UNIQUE CHECK (length(trim(release_id)) > 0),
    provisional_key TEXT UNIQUE,
    title TEXT NOT NULL CHECK (length(trim(title)) > 0),
    album_artist TEXT NOT NULL,
    year INTEGER CHECK (year > 0),
    cover_hash TEXT REFERENCES blobs(hash),
    cover_source TEXT,
    tracks_complete INTEGER NOT NULL CHECK (tracks_complete IN (0, 1)),
    metadata_version INTEGER NOT NULL DEFAULT 1 CHECK (metadata_version > 0),
    CHECK ((release_id IS NULL) = (provisional_key IS NOT NULL)),
    CHECK (tracks_complete = 0 OR release_id IS NOT NULL),
    CHECK ((cover_hash IS NULL) = (cover_source IS NULL))
) STRICT;
CREATE INDEX music_albums_cover ON music_albums(cover_hash) WHERE cover_hash IS NOT NULL;

CREATE TABLE music_album_tracks (
    album_id TEXT NOT NULL REFERENCES music_albums(id) ON DELETE CASCADE,
    disc INTEGER NOT NULL CHECK (disc > 0),
    position INTEGER NOT NULL CHECK (position > 0),
    title TEXT NOT NULL,
    artist TEXT NOT NULL,
    recording_id TEXT,
    PRIMARY KEY (album_id, disc, position)
) STRICT;
CREATE INDEX music_album_tracks_recording ON music_album_tracks(recording_id);

-- The digest is evidence, never a reference keeping old audio alive.
-- A lookup with no album can still be checkpointed for these bytes.
CREATE TABLE music_recording_albums (
    work_id TEXT PRIMARY KEY REFERENCES works(id) ON DELETE CASCADE,
    album_id TEXT REFERENCES music_albums(id),
    matched_digest TEXT NOT NULL CHECK (length(matched_digest) = 71 AND matched_digest GLOB 'blake3:*'),
    metadata_version INTEGER NOT NULL CHECK (metadata_version > 0),
    resolution TEXT NOT NULL CHECK (resolution IN ('resolved','provisional','ambiguous','unresolved')),
    disc INTEGER CHECK (disc > 0),
    position INTEGER CHECK (position > 0),
    source TEXT NOT NULL CHECK (length(trim(source)) > 0),
    pinned_release_id TEXT,
    CHECK (album_id IS NOT NULL OR (resolution IN ('ambiguous','unresolved') AND disc IS NULL AND position IS NULL)),
    CHECK (pinned_release_id IS NULL OR (album_id IS NOT NULL AND resolution = 'resolved'))
) STRICT;
CREATE INDEX music_recording_albums_album ON music_recording_albums(album_id);

-- Work deletion cascades through this table too. Only the last departure
-- releases the shared cover and track list. Blob reclamation stays with GC.
-- +goose StatementBegin
CREATE TRIGGER music_album_after_delete AFTER DELETE ON music_recording_albums
BEGIN
    DELETE FROM music_albums WHERE id = OLD.album_id
        AND NOT EXISTS (SELECT 1 FROM music_recording_albums WHERE album_id = OLD.album_id);
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER music_album_after_move AFTER UPDATE OF album_id ON music_recording_albums
WHEN NEW.album_id IS NOT OLD.album_id
BEGIN
    DELETE FROM music_albums WHERE id = OLD.album_id
        AND NOT EXISTS (SELECT 1 FROM music_recording_albums WHERE album_id = OLD.album_id);
END;
-- +goose StatementEnd

CREATE TABLE music_album_backfill (
    metadata_version INTEGER PRIMARY KEY CHECK (metadata_version > 0),
    after_work_id TEXT NOT NULL,
    completed INTEGER NOT NULL CHECK (completed IN (0, 1))
) STRICT;

-- +goose Down
CREATE TEMP TABLE music_album_downgrade_guard (n INTEGER CHECK (n = 0));
INSERT INTO music_album_downgrade_guard SELECT
    EXISTS (SELECT 1 FROM music_recording_albums) OR EXISTS (SELECT 1 FROM music_albums)
    OR EXISTS (SELECT 1 FROM music_album_backfill);
DROP TABLE music_album_downgrade_guard;
DROP TABLE music_album_backfill;
DROP TABLE music_recording_albums;
DROP TABLE music_album_tracks;
DROP TABLE music_albums;
