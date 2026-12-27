-- +goose Up
-- Asset IDs describe the evidence at write time. Replacing an asset must
-- neither erase history nor reset an override's revision. Readers must
-- match both the ID and digest against a visible current primary.
CREATE TABLE music_album_candidates (
    work_id TEXT NOT NULL REFERENCES works(id) ON DELETE CASCADE,
    matched_digest TEXT NOT NULL,
    metadata_version INTEGER NOT NULL CHECK (metadata_version > 0),
    result_key TEXT NOT NULL,
    source_asset_id TEXT NOT NULL CHECK (source_asset_id <> ''),
    source_kind TEXT NOT NULL CHECK (source_kind IN ('embedded', 'exact_recording')),
    album_name TEXT NOT NULL,
    album_artist TEXT NOT NULL,
    year INTEGER NOT NULL CHECK (year >= 0),
    cover_hash TEXT REFERENCES blobs(hash),
    release_id TEXT NOT NULL,
    release_group_id TEXT NOT NULL,
    disc INTEGER NOT NULL CHECK (disc >= 0),
    position INTEGER NOT NULL CHECK (position >= 0),
    total_tracks INTEGER NOT NULL CHECK (total_tracks >= 0),
    resolution TEXT NOT NULL CHECK (resolution IN ('resolved', 'provisional', 'ambiguous', 'unresolved')),
    authoritative_negative INTEGER NOT NULL CHECK (authoritative_negative IN (0, 1)
        AND (authoritative_negative = 0 OR resolution = 'unresolved')),
    provenance TEXT NOT NULL,
    PRIMARY KEY (work_id, matched_digest, metadata_version, result_key)
) STRICT;
CREATE INDEX music_album_candidate_covers ON music_album_candidates(cover_hash) WHERE cover_hash IS NOT NULL;

CREATE TABLE music_album_overrides (
    work_id TEXT PRIMARY KEY REFERENCES works(id) ON DELETE CASCADE,
    matched_digest TEXT NOT NULL,
    source_asset_id TEXT NOT NULL CHECK (source_asset_id <> ''),
    source_kind TEXT NOT NULL DEFAULT 'manual' CHECK (source_kind = 'manual'),
    revision INTEGER NOT NULL CHECK (revision > 0),
    cleared INTEGER NOT NULL CHECK (cleared IN (0, 1)),
    album_name TEXT,
    year INTEGER CHECK (year > 0),
    cover_hash TEXT REFERENCES blobs(hash),
    CHECK (cleared = 0 OR (album_name IS NULL AND year IS NULL AND cover_hash IS NULL))
) STRICT;
CREATE INDEX music_album_override_covers ON music_album_overrides(cover_hash) WHERE cover_hash IS NOT NULL;

CREATE TABLE music_album_backfill (
    metadata_version INTEGER PRIMARY KEY CHECK (metadata_version > 0),
    after_work_id TEXT NOT NULL,
    completed INTEGER NOT NULL CHECK (completed IN (0, 1))
) STRICT;

-- +goose Down
-- Only empty databases can unwind the migration in schema tests.
CREATE TEMP TABLE album_fact_guard (n INTEGER NOT NULL CHECK (n = 0));
INSERT INTO album_fact_guard SELECT count(*) FROM music_album_candidates;
INSERT INTO album_fact_guard SELECT count(*) FROM music_album_overrides;
INSERT INTO album_fact_guard SELECT count(*) FROM music_album_backfill;
DROP TABLE album_fact_guard;
DROP TABLE music_album_backfill;
DROP TABLE music_album_overrides;
DROP TABLE music_album_candidates;
