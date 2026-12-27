# 0133. Light albums group held recordings for browsing

**Status** Proposed

## Why

A scanned music Work is an album (§11, ADR-0116,
`internal/domain/identification/music.go:239-246`). An exact request gives
each recording its own Work keyed by `music-recording:<uuid>` (ADR-0129,
`internal/api/resources/desired.go:968-973,1024-1036`). Subsonic counts songs
per Work (`internal/api/subsonic/browse.go:243-256`). Three songs from one
album therefore appear as three one-song albums.

Ingest inspects embedded tags but uses only title and artist to select one
file (`internal/app/heyarr/mediaworker/musicselect.go:120-134`,
`internal/domain/identification/musicmatch.go:12-32`). Album enrichment skips
these Works at scheduling and correction
(`internal/persistence/catalog/enrichschedule.go:80,184`,
`internal/persistence/catalog/enrich.go:304-306`). It supplies no album,
year or cover. Letting it rename the song would lose the requested title.

## Decision

Keep a light album in the media catalog. It has no Editions or Assets of
its own. Creating it neither writes a desired item nor fetches audio.
Moving songs into an album Work would break their requests. Copying album
fields onto each song would leave nowhere to put the tracks we lack.

Give `music_albums` a stable local id, a unique nullable MusicBrainz release
id, title, album artist, year and a reference to cached cover art. A release
group can span different track lists. Key `music_album_tracks` by album,
disc and position, with title, artist and recording id where known. Keep one
choice per recording Work in `music_recording_albums`, with the matched
digest, position, source and any manual release pin. A writer can pin a
release containing that recording or clear the pin. Refresh preserves pins.

Read album tags and the embedded front cover from the matched file first.
Look up the recording's releases by UUID. Honour a non-compilation album
tag, matching release id first, then album and album artist. Otherwise take
the earliest official studio album or single before other releases, with
compilations last. Break ties by release id. A pin wins. Fill gaps and read
the ordered track list from that release, using the Cover Art Archive for a
missing front cover. Discard fields and art belonging to a rejected release.

Group tag-only results provisionally by normalised album artist, title and
year. Keep unknown totals unknown until the release resolves. Without an
album, show a single. Link a full album Work by release id or, failing that,
a unique compatible artist, title, year and track list. Show one entry under
the existing Work id. Leave ambiguous matches separate. Never rekey a Work.

Count each visible, playable position once across formats and both kinds of
Work. For a recording the current primary Asset must still match the recorded
digest (ADR-0129, `internal/persistence/catalog/reconcile.go:336`). Check
again at playback. Neither the association nor a complete count is evidence
for reconciliation. Even 12 of 12 cannot satisfy an album want.

Group before paging in the shared REST `GET /works` and MCP `browse_library`
music view (`internal/api/resources/browse.go:366-370`). Return an album
reference distinct from a Work id, held and total counts and a detail lookup
with a held flag per track. Keep individual Works addressable. Include album,
album artist, year, disc, track and cover on held songs. Apply the caller's
visibility to songs and art. Subsonic lists the same albums, using `la:` for
light albums, retaining `al:` and `tr:` ids and serving covers by `getCoverArt`.
Return only playable songs and their count there. Missing tracks have no
stream id.

“Get the rest of this album” is an explicit writer action in REST and MCP.
Recheck the selected release against every eligible held recording, regardless
of which album groups it for browsing. Count a track held on a single or
another release as held and never request it again. Create ordinary ADR-0129
wants for distinct missing recordings by id, artist and title. Reuse any
compatible want for the recording regardless of quality profile, without
creating a duplicate. If the recording id already has a different title or
artist, report that track as unresolved and continue with the other tracks.
Refuse an incomplete list. An album want
could fetch held tracks again. Refresh and later removals never run the action.

## Implementation

1. Add the media migration and catalog reads and writes with events. Test
   upgrades, repeated positions across discs and unchanged reconciliation.
2. Queue a durable job after a match. Share the MusicBrainz client's limiter
   (`internal/providers/musicbrainz/musicbrainz.go:127-137`) for all
   lookups. Cache releases and retry throttles, timeouts and 5xx with capped
   exponential backoff respecting Retry-After. Test tags, covers, release ranking,
   pins, spacing and retries with fixtures and an injected clock.
3. Backfill in bounded pages through the same job. Persist the cursor with
   each batch of enqueues. Upsert by Work, digest and metadata version.
   Test restart, replay and stale digest rejection.
4. Add REST and MCP browse, detail and pin operations. Test golden responses,
   mixed libraries, singles, paging, visibility and digest changes.
5. Project into Subsonic. Test XML and JSON, cover reads, old ids and streams.
6. Add the explicit action. Test permissions, concurrent repeats, partial
   lists and zero wants from browsing or backfill. Test that tracks grouped
   under a single or another release count as held and create no wants.
   Verify that a compatible want under a different quality profile is reused
   without duplication. Test title and artist conflicts separately, checking
   that only the conflicting track is unresolved and a later missing track
   gets its want. Client UI can follow.

## Open questions for the owner

None.
