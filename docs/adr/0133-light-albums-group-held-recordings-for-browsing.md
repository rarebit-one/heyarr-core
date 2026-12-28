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

### First release — per-song enrichment

Show the album name, year and cover on each held recording Work. Keep its
title, identity and requests intact. Store immutable candidates per Work,
matched digest, metadata version and canonical result, with the source
asset, source kind, provenance and resolution status. Retain release and
release-group IDs, album artist, disc, position and total tracks so grouping
can reuse existing results without resolving those recordings again.
Distinguish authoritative misses from transient failures. Keep manual
display overrides separate and retain their revision across clears.

Before choosing among results, require the current matched digest and apply
the same source-class visibility used for primary assets and artwork in
browse. Check the specific source asset for each candidate and override,
even when other assets have identical bytes. Apply this rule to cover
retrieval by ID or digest too. Without visible evidence, return exactly the
same response as for no enrichment. Shared caches must isolate visibility
scopes and recheck access before serving a result.

Deliver this release in three changes.

1. Add the media tables, transactional catalog writes, invalidation events
   and cover references. Rolling back to an earlier release after this
   migration needs a database restore. Older controllers refuse a database
   whose schema version exceeds their highest known migration. An older
   standalone worker ignores unknown migrations and starts if all migrations
   compiled into it are applied. If any are missing it waits up to two
   minutes for the controller, then refuses to start.
2. Resolve after a match and backfill in bounded pages through the same
   durable job. Commit the versioned cursor with each batch of enqueues.
   Share the MusicBrainz client limiter and retry transient failures with
   capped exponential backoff respecting Retry-After.
3. Return visible enrichment and covers in REST, MCP and Subsonic reads.

### Resolution and backfill

A match queues a durable job for the matched primary. The worker checks the
asset and digest, inspects embedded tags and front art, then looks up the
exact recording UUID. Prefer a non-compilation release ID, then album and
album artist, then the earliest official studio album or single, then other
releases. Compilations come last even when tagged. Within a tier sort by
date (unknown last), then release ID. Keep usable tags and front art for
the selected release, discard rejected evidence and fill gaps from the
release and the existing Cover Art Archive fetcher. If the embedded release
ID identifies a compilation or the tags flag one, discard its tags and art
together. Rank each lookup release by its own classification. A shared
title and artist cannot demote a studio release. Retain partial embedded
facts provisionally if lookup fails. An interrupted probe leaves an
unresolved candidate and retries before lookup.

Store resolved covers in the private `album-covers` CAS. Migration 83 adds
`music_album_private_covers`, keyed by the full candidate key. Commit the
digest, MIME type, size and recovery bytes with the candidate. Keep the
digest in the replay key and leave the ordinary cover reference null.
Removing a candidate cascades to its private row. Ordinary GC never walks
this CAS. An independent ordinary copy retains its own visibility and
lifetime, regardless of insertion order.

Control snapshots carry a recovery copy per reference, increasing backup
size. At startup the worker restores missing objects in the background,
verifying each digest before publication. Generic digest routes and catalog
exports see only ordinary blobs. Authorized cover reads come in change
three and must recheck the current source asset and caller visibility.

Each enrichment beat queues at most two pages of ten held Works in Work ID
order. Each page commits its jobs and versioned cursor together. Restart
after the last committed Work and deduplicate live jobs and identical
results on replay. Both triggers use the same configured MusicBrainz client
and limiter. Record definitive misses separately from temporary errors.
Lookup and cover failures never block import or playback.

### Next release — grouping and album browsing

Add a light album with no Editions or Assets of its own. Creating it
neither writes a desired item nor fetches audio. Keep recording Works
separate so their requests survive. Introduce release pins, grouped album
browsing, missing-track counts such as “3 of 12” and explicit actions to
get the rest in this release.

Give `music_albums` a stable local id, a unique nullable MusicBrainz release
id, title, album artist, year and a reference to cached cover art. A release
group can span different track lists. Key `music_album_tracks` by album,
disc and position, with title, artist and recording id where known. Keep one
choice per recording Work in `music_recording_albums`, with the matched
digest, position, source and any manual release pin. A writer can pin a
release containing that recording or clear the pin. Refresh preserves pins.

A manual pin wins over automatic selection. Read the ordered track list
from the selected release.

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

Test release pins, repeated positions across discs, mixed libraries,
paging, visibility and unchanged reconciliation. Verify that browsing and
backfill create no wants, concurrent actions reuse compatible wants and
a conflict on one track leaves other missing tracks eligible.
