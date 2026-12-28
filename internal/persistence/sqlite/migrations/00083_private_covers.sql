-- +goose Up
-- Keep a recovery copy in the control snapshot. Neither the reference
-- nor its lifetime depends on the ordinary blob catalog.
CREATE TABLE music_album_private_covers (
    work_id TEXT NOT NULL,
    matched_digest TEXT NOT NULL,
    metadata_version INTEGER NOT NULL,
    result_key TEXT NOT NULL,
    digest TEXT NOT NULL,
    mime TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size > 0),
    recovery_bytes BLOB NOT NULL CHECK (length(recovery_bytes) = size),
    PRIMARY KEY (work_id, matched_digest, metadata_version, result_key),
    FOREIGN KEY (work_id, matched_digest, metadata_version, result_key)
        REFERENCES music_album_candidates(work_id, matched_digest, metadata_version, result_key)
        ON DELETE CASCADE
) STRICT;
CREATE INDEX music_album_private_digest ON music_album_private_covers(digest);

-- +goose Down
-- Refuse to discard the only recovery copy of a referenced cover.
CREATE TEMP TABLE private_cover_guard (n INTEGER NOT NULL CHECK (n = 0));
INSERT INTO private_cover_guard SELECT count(*) FROM music_album_private_covers;
DROP TABLE private_cover_guard;
DROP TABLE music_album_private_covers;
