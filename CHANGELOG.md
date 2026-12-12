# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Heyarr is pre-1.0: anything may change, and the on-disk formats are not yet
stable.

## [Unreleased]

### Added
- **Snapshot trust: a pinned compaction base, replicated, and compaction proven
  by what every peer confirmed** (#681, #682, ADR-0101 amendment).
  `POST /api/v1/spaces/{id}/compact` now names a `snapshot_id` and pins it as
  the space's compaction base. It drops a change only when that snapshot
  subsumes it and every trusted Full Peer has a durable acknowledgement that
  names the base and covers the change. While any peer lacks one, it pins,
  drops nothing, and lists the peers in `waiting_for`; run it again after the
  next audited reconcile. A caller-supplied `frontier` is refused.
  `GET /api/v1/spaces/{id}/snapshot` answers the newest snapshot that covers the
  base, never an older one that merely arrived last, and the new
  `GET …/snapshot/base` answers the base alone, for a device whose first choice
  fails to verify. Replication carries the base and its pin to every Full Peer
  (`POST /peer/v1/state/{space}/base`), and a peer offers its base's frontier
  with its heads, so a sibling no longer resends what it compacted. A new audit
  (`POST /peer/v1/state/{space}/held`) asks each peer which changes it holds,
  resends any ancestor it lost (#682's repair), and only then records its
  acknowledgement. `heyarr space compact` opens the space and refuses a snapshot
  whose frontier is not authenticated (`--unverified` skips that, for an
  operator without a key). Every on-demand reconcile audits; the beat audits on
  start and then hourly. New events: `personalstate.snapshot.pinned`,
  `personalstate.space.peer_acked`, `personalstate.space.repaired`.
- **The origin sees what each sibling did with its choice** (#924, ADR-0119
  #924 amendment). Acquisition status's `published` block now carries
  `siblings`: each sibling's own outcome for the acquire op (`applied`,
  `held`, `deferred`, ...; `pending` before it has evaluated it), with the
  state of its want, asked over a new peer route,
  `GET /peer/v1/fan-out`, when the status is read. A sibling that cannot be
  reached within two seconds is listed as `unknown` with `reachable: false`;
  answers are cached for thirty seconds, so a down sibling never slows every
  read. Nothing is added to the op-log. The route answers only for the ops
  the asking certificate's key signed; an older sibling without it shows as
  `unknown`.
- **The origin sees what came back from its siblings** (#799, ADR-0119).
  Acquisition status (MCP `get_acquisition_status`,
  `GET /api/v1/desired/{id}/acquisition`) carries `published` for a want whose
  release this site published: the acquire op, the sibling sites that reported
  they could not source it (`unsourced_by`), and the holds this site published
  for them to pull. Whether a sibling applied the op is recorded only at the
  sibling; read it there.
- **What this site did with every sibling's choice of release** (#799,
  ADR-0119). New MCP `list_fan_out` and `GET /api/v1/fan-out` list the acquire
  ops sibling sites published that this site has an outcome for, newest first:
  origin site, work, release, outcome and detail, the want it reached if any,
  and whether this site reported it unsourced. Filter by `outcome` and
  `origin_site`. It is the only read for the outcomes that never create a want
  (`scope_unresolved`, `tombstoned`, a private release's `no_site_source`),
  which were visible only as `acquisition.fan_out_changed` events.
- **A want's fan-out origin is on the HTTP API** (#799, ADR-0119). A want a
  sibling site's choice of release created carries `origin_site`, and
  `GET /api/v1/desired` filters on `fan_out=true|false` and `origin_site=`
  (`heyarr desired list --origin-site`). New
  `GET /api/v1/desired/{id}/acquisition` is the HTTP half of MCP
  `get_acquisition_status`: the pipeline position, the transfer in flight,
  and for a fan-out want the `fan_out` block, saying what this site did with
  the sibling's acquire op (`applied`, `held`, `deferred`, `no_site_source` …),
  whether it reported it unsourced, and the peer-pull outcome of any hold.
- **A stream plan is also a seekable HLS presentation** (#908, ADR-0126).
  Beside `url`, a `mode: stream` plan now carries `hls_url`
  (`/render/hls/{capability}/index.m3u8`, `hls_mime`
  `application/vnd.apple.mpegurl`): a VOD playlist of the whole film in fMP4
  segments, so a Cast receiver, AVPlayer, Media3 or mpv shows the real length
  and seeks natively, from the sender or the TV remote. Boundaries are fixed
  up front (the source's keyframes for a copied picture, every 6 s with forced
  keyframes for a re-encode), and segments are made on demand by one ffmpeg per
  client, retargeted on a seek, a few segments ahead at most, stopped after
  30 s with no request waiting. The routes take a capability in the path and no credential, with
  CORS. They share `media.stream_concurrency` with the live stream, which is
  unchanged. A source with no picture is offered the live stream alone. New
  `media.hls_cache_dir`, default `<data_dir>/hls`.
- **Candidates the profile scores equally are ranked by seeders** (#888).
  A tie used to fall to the candidate id, a hash, which picked arbitrarily
  among a dozen releases scoring the same. Torznab and Prowlarr results now
  carry the swarm's seed count as a `seeders` attribute, and the ranking is
  accepted, score, seeders descending (a known count above none), then id.
  `seeders` may also be named in a profile rule, such as a prefer on
  `seeders gte 10`.
- **Acquisition status says when a transfer is stopped at its client**
  (#883). A transfer held stopped left its want reading `QUEUED` with no
  reason. The poll now records the client's stop on the transfer row, beside
  trouble but not as trouble (it never fails the want), and
  `get_acquisition_status` reports `transfer.stopped` once the stop has lasted
  ten minutes: `held` for one the client added stopped by its own default and
  that never ran, `after_run` for one stopped after it ran, with since and a
  sentence on what to do. Read from Transmission and qBittorrent (`pausedDL` /
  `stoppedDL`); the usenet clients do not report it yet. Migration 00076 adds
  the two columns.
- **A plan honours the person's preferred quality** (#887, ADR-0123
  addendum). `POST /playback/plan` takes an optional `preference`:
  `quality` (`fit`, `best` or `data_saver`) and the person's own
  `max_height` / `max_bitrate_bps` cap. The client resolves it from the
  person's synced default and its own override, because the node cannot read
  personal state. `best` lifts the screen's height limit, so the tallest copy
  is chosen and played without scaling. `data_saver` stops at 720 lines and
  takes the leaner of two copies of equal height. The cap applies under any
  quality. The height bounds the plan by `asset_id` as well as by `work_id`.
  The answer echoes the preference it applied. An absent preference plans
  exactly as before.
- **Graded prefer rules** (#888). A quality profile's prefer section may now
  name one attribute and comparison more than once with different values —
  `audio_channels gte 6` weight 5 and `gte 8` weight 5 — and the weights add
  up. The same rule twice, and two accept or terminal gates on one
  comparison, are still refused as a paste.
- **A library whose type Heyarr does not understand can be retyped in place**
  (#896, ADR-0127). `POST /api/v1/libraries/{id}/retype` with
  `{"content_type": ...}` (`write`), and `heyarr library retype <library>
  <content-type>`, give a library created before its type was checked (such as
  `show`) a type Heyarr understands. Only the type changes: its id, roots and
  assets stay as they are, and works already identified are not re-identified.
  One-way: a target that is not a known type is a `400`, and a library whose
  type is already known is a `409`, because moving between two known types
  re-identifies every work. Retyping to the current type is a `200` and does
  nothing. Each retype emits `content.library.retyped` with `content_type` and
  `previous_content_type`. The start warning, `library list` and the reconcile
  refusal for such a library now name the command.
- **A library can be renamed in place** (ADR-0124). `PATCH
  /api/v1/libraries/{id}` with `{"name": ...}` (`write`), and `heyarr library
  rename <library> <new-name>`, change a library's name and nothing else. Its
  id, roots and assets stay as they are. The name is validated as at creation:
  it is trimmed and must be non-empty, and a name another library holds is a
  `409`. `content_type` is not patchable. Each rename emits
  `content.library.renamed` with the new name and `previous_name`. A library
  declared in the configuration file, or listed in
  `acquisition.peer_pull.libraries`, is matched by name, so rename it there
  too.
- **An HDR re-encode for a screen without HDR is tone-mapped** (#886,
  ADR-0125). When a stream re-encodes the video (a codec the client cannot
  decode, or a picture taller than `max_height`) and the client does not
  declare `supports_hdr`, an HDR10 or HLG source is tone-mapped to BT.709 SDR
  (zscale and Hable) and tagged so. That includes Dolby Vision with an HDR10 or
  HLG base. Before, the client got eight-bit H.264 still tagged PQ, which looks
  washed out. `supports_hdr` falls back to a named device's stored value. The
  plan's `reason` says when a stream is tone-mapped, and `source.dynamic_range`
  reports `sdr`, `pq`, `hlg` or `dolby_vision_only`. A re-encode of Dolby
  Vision profile 5, which has no base layer an ordinary decoder renders, is
  refused as `mode: unplayable` with `dolby_vision_no_compatible_base` rather
  than streamed in the wrong colours. A node whose ffmpeg lacks zscale streams
  without the tone-map and says so. A stream token minted by this build is
  refused by an older node.
- **The probe records a picture's colour and Dolby Vision** (#886). A video
  stream's probe now records its colour primaries and matrix beside the
  transfer, and its Dolby Vision configuration record (profile, level, base-layer
  compatibility). The `hdr` flag on a copy, and the browse default, count Dolby
  Vision as HDR, so a profile 5 file that declares no transfer is no longer
  offered to an SDR screen as SDR. `GET /blobs/{hash}/probe` returns the new
  fields. Probes taken before this read as SDR until the blob is probed again:
  `heyarr probe backfill --work|--library|--all` (`POST /probes/backfill`)
  queues a probe for each managed video whose probe records neither a transfer
  nor Dolby Vision.
- **A dead swarm's release reaches the sibling from its origin** (ADR-0119
  #800 amendment). When a sibling's fan-out grab of a release stalls and the
  stuck-grab sweep blocks it, the sibling records `no_site_source` and holds
  nothing. In a library both sites list in `acquisition.peer_pull.libraries`,
  the sibling now reports that with a new `unsourced` op naming the `acquire`.
  The origin answers with the ordinary `hold` for the asset, and the sibling
  pulls it over the peer surface, as for a non-swarm asset. The same cap
  applies: a release over `max_blob_bytes` is not reported when its size is
  known, and a blob over it is not published. A report counts only from a
  current member, and only for the selection it names: a newer `acquire` for
  the same scope covers the asset again until it is reported in turn. Once
  the pulled asset satisfies the want, the `acquire`'s outcome at the sibling
  moves to `held`. `get_acquisition_status` now carries a `fan_out` block for
  a want a sibling's choice created (#799, in part): the origin site and
  release, the outcome and detail here, whether this site reported it, and
  each hold's peer-pull outcome. Off with the opt-in, as before. Migration
  00075 admits the op kind. List a library only once both sites run this
  build: an older one refuses a sync carrying an `unsourced` op.
- **A library held at one site reaches its sibling by peer-pull, opt-in per
  library** (ADR-0119 amendment, #833). Fan-out reaches a sibling only through
  a swarm, so a scanned `rom` library, or an HTTP, usenet or direct fetch, was
  never held at the other site. A library listed in
  `acquisition.peer_pull.libraries` at both sites now gets a new `hold` op per
  asset that no `acquire` covers. The sibling verifies the op and records the
  blob as op-sourced. It then pulls the bytes from the signer over the peer
  surface with the ordinary `replicate_blob`, hashed on arrival, and records
  the asset under the origin's work and edition keys
  (`identification_source = sibling-hold`). Outcomes are recorded per op with a
  `replication.hold_changed` event. `get_replica_status` reports them as
  `peer_pull`. The link is bounded:
  - `max_blob_bytes` caps one blob (4 GiB by default);
  - pulls run in the two-slot transfer lane, at most 64 queued per pass;
  - a failed pull waits an hour;
  - publishing stops short of the catalog-sync body limit.

  Off by default, and then nothing is published or applied. Migration 00074
  admits the op kind and adds `catalog_hold_applications`. List a library only
  once both sites run this build: an older one refuses a sync carrying a
  `hold`.
- **An operator can hand over a URL as a want's direct release** (ADR-0060,
  #836). `POST /api/v1/desired/{id}/select` and MCP `acquire_release` now take
  `url` in place of `candidate_id`: an http(s) link to the file itself. It is
  recorded as the want's one selected release, from provider `operator` with
  protocol `direct`, so the grab gives it only to the `http` download client
  whatever order the clients are configured in, and `get_acquisition_status`
  names that client. The release is accepted by provenance
  (`release/direct-operator`), not ranked against the profile. Its id is a
  digest of the link and its title the file the link names, so a token in the
  URL stays out of responses and events. Refused: a magnet or `.torrent` link
  (a torrent release still comes from a search, as a candidate), a URL on a
  node with no `http` client, and a URL for a want not resting in `MISSING`.
- **Failed vault writes stop leaking storage, behind a flag** (ADR-0096
  amendment, #714). A vault write uploads its blobs before pushing the change
  that names them, so a write that failed in between left them pinned for
  ever. With `placement.provisional_upload_pins: true`, an upload's pin lasts
  24 hours unless the writer confirms it with the new
  `POST /api/v1/vault/blobs/confirm`. Unconfirmed pins are then released to GC
  (events `placement.pin_provisional`, `.pin_confirmed`, `.pin_expired`). A
  restricted executor may confirm only its own uploads. `heyarr vault push`
  confirms after its change is accepted. The flag is off by default: leave it
  off until every client writing to the vault confirms (heyarr-kmp does not
  yet). Existing pins are permanent.
- **`make demo` proves a lease is honoured across a partition** (ADR-0048,
  #285; claim `lease-honoured-across-partition`). A new two-node scene stands up
  two auth-enabled controllers, pins one user at both, grants device D write at
  site A (`heyarr admin management grant`) and opts site B into A
  (`peer.lease_issuers`). Restarting the nodes runs the issuing and fetching
  beats' startup passes, so the scene needs no interval setting. It then stops
  A. At B, D's write succeeds, the access log marks it `write_via=lease` with
  A's key as `lease_issuer`, and the lease-check metric counts `lifted`. A second
  device of the same user with no grant at A gets 403 on the same write (counted
  as `refused_principal_mismatch`, since it cannot ride D's lease) and 200 on a
  read. Lease expiry is not reachable without an injected clock, so the scene
  records it as not exercised and points at the Go tests that assert it.
- **A sibling's lease can lift a device to write, on the sites that opt in**
  (ADR-0048, #285). A new setting, `peer.lease_issuers`, lists the siblings
  whose device write leases this node honours, by this node's peer id for each
  (as `heyarr peers list` shows it). It is empty by default, which honours none,
  so nothing changes on upgrade. To turn it on:
  1. On the issuing node, grant the device write (`heyarr admin management
     grant`). That node then issues the device a lease for each sibling.
  2. On the honouring node, add the issuing node's peer id to
     `peer.lease_issuers` and restart. The honouring node must also pin the
     device's user, as for any `Device` credential.

  A device with no management grant on the honouring node then gets write
  there while that node holds an unexpired lease for it from an opted-in
  sibling, including while the issuer is unreachable. The lease is looked up
  by the key the `Device` credential proved: a client never presents one, and
  web-login sessions and bearer tokens never consult leases. Each entry is
  checked against membership on every request, so a sibling removed from
  membership stops counting at once. Any refusal or failure leaves the device
  on the read floor and never turns the request into a 401. The access log
  marks a lifted request with `write_via=lease` and `lease_issuer`, and
  `heyarr_http_device_lease_checks_total{outcome}` counts each check as
  `lifted`, `no_lease`, `refused_<reason>` or `error`. A lease cache refusal
  is now reported by name (`expired`, `principal_mismatch`,
  `resource_mismatch`, `capability_denied`, `unknown_issuer`, ...), where a
  lease for another device or from an untrusted issuer used to read as "no
  lease".
- **A peer caches the device write leases its siblings issue for it**
  (ADR-0048, #285). Every 5 minutes, and once at startup in the background, the
  controller fetches `GET /peer/v1/leases` from each sibling in membership over
  the pinned peer link and mirrors the leases that name this site into its lease
  cache. A lease is cached only if it verifies against the sibling's pinned key,
  is a `device:<key>` `write` lease for `site:<this peer's key>` and has not
  expired; a lease for another site is skipped, and anything else is refused and
  logged. An unreachable sibling is logged and its cached leases are kept until
  they expire; a failed fetch never clears the cache. Each fetch that changes a
  sibling's cache emits one `lease.cached` with the sibling and the counts added
  and removed; a fetch that changes nothing emits nothing. The request path
  reads the cache only on a node that opts in (`peer.lease_issuers`, above).
- **`heyarr stores sync gog --dry-run` previews against the node** (#794). It
  used to list every valid game as "would want" without asking. Now it asks
  the node through the new `POST /api/v1/desired?dry_run=true`, which runs
  the real resolution and insert in a transaction it rolls back. It reports
  would-want, already-wanted and would-be-refused, including two products in
  one listing that would take the same title, and changes nothing.
- **A peer issues device write leases for its siblings** (ADR-0048, #285). Every
  5 minutes, and at startup, the controller gives each device it has authorised
  for write (`heyarr admin management grant`, ADR-0065) a lease for every sibling
  in membership. The lease is `device:<key>` may `write` at `site:<sibling peer
  key>`, lasts 24 hours and is signed with this peer's key. A live lease is
  re-issued once it has less than 12 hours plus a 15-minute slack left (the
  slack covers the gap between issuer passes), so a sibling that fetches at any
  moment caches at least 12 hours of authority. Deleting the grant revokes its
  leases on the next pass. Each issue and revoke emits `lease.issued` /
  `lease.revoked`. A sibling honours these leases only if it opts in
  (`peer.lease_issuers`, above).
- **`heyarr admin user list [--json]` shows which users this controller has
  pinned** (#802): each one's name, signing and recovery public keys, when it
  was pinned, and how many of its devices here are active, expired (past their admission without being revoked) and revoked. Pins are
  per-controller. `GET /api/v1/identities/users` lists them but carries no
  device counts, and the Mnemosyne personal profile does not mount it, so there
  the only way to see them was to query the database by hand. With none pinned,
  it says devices cannot authenticate here and names `heyarr admin user pin`.
- **A controller that authenticates but has no user pinned logs a warning at
  startup** (#802): every device credential it sees will be refused as
  `device_unknown_user`. The caller still gets the same opaque 401 as before;
  only the operator's log changes.
- **`heyarr admin management grant|revoke|list` authorises an enrolled device
  for write on the host** (ADR-0065). These are the same records as
  `POST/DELETE /api/v1/session/management-grants`, which the Mnemosyne personal
  profile does not mount. Until now, no device there could carry write, so none
  could create a space it owns, register an executor's service recipient or
  grant an executor a space (ADR-0104). The device key is validated and stored
  in the canonical form the auth path compares, so a misspelt key can't create
  a grant that never matches. `--reason` is required. Revoking a device with no
  grant is refused. `--json` is supported on `grant` and `list`.

- **`heyarr device enrol --peer <url>` enrols this machine's paired device at
  a peer** through `POST /enrol` (ADR-0067), the route the phone apps call
  after pairing. It sends the admitting op, a fresh possession proof and the
  membership ops the device knows, and no bearer token. A device paired with
  `void-which-binds pair-join` or `heyarr pair enrol` can now be enrolled at a
  Mnemosyne controller, which mounts no admin identities API. Until then,
  nothing could be wrapped for such a device there. It works with software and
  sealed-file devices; a sealed device asks for its passphrase once. A 401 is
  explained as an unpinned user, an expired admission or a revoked device,
  since the peer says no more. `--json` is supported.

- **`heyarr admin user pin <name> <ed25519:…> --recovery-key <x25519:…>`
  pins a user identity on the host**, the same write as
  `POST /api/v1/identities/users` (ADR-0032). It is how Mnemosyne gets its
  first user: the personal profile mounts no identities API, and
  `mnemosyne admin user rekey` needs a user that is already pinned. The command
  opens the controller database directly, like `token create` and
  `admin user rekey`, so it works with the controller stopped or running.
  `--recovery-key` is required, and a malformed key or a key already pinned is
  refused. A pin is local to one controller and is not replicated to peers;
  pin the user on each sibling. `--json` is supported.

- **Shared-space membership (ADR-0108, #755).** A space now records who it is
  shared with: `GET/POST /api/v1/spaces/{id}/members` and
  `DELETE /api/v1/spaces/{id}/members/{member}` on the personal-state plane
  (both profiles), changed only from the owner's device (any
  management-authorised device on a `family` space or a space with no recorded
  owner), and `heyarr`/`mnemosyne space members list|add|remove`. Adding a
  member records the membership and the caller's device wraps the space key
  for each of the member's enrolled devices through `POST /spaces/{id}/keys`;
  the server never holds a key. Enrol-before-wrap now also consults
  membership: on a `personal`, `shared` or `research` space with a membership
  record, a wrap for an enrolled device whose user is not a current member is
  refused with `wrap_recipient_not_member` (a recipient the space was created
  for keeps being re-wrapped; recovery keys and granted service recipients pass
  as before). Removal is a tombstone naming the recipients the completing
  rotation must revoke; the rotation itself is still refused for non-playlist
  spaces (#698, #706). Migration 00064 adds `space_members`; a space created
  from a device records its owner as the first member, so from now on a new
  owned space's key is wrapped only for its members' devices. Events
  `personalstate.space.member_added` / `member_removed`.
- **Album CRDT for Mnemosyne (Phase 3, #756).** `internal/personalstate/crdt`
  gains the `album` kind: an ordered, deduplicated collection of vault photos
  inside a space — create / title / caption / cover / add / remove / move /
  delete — with the add-wins, order-independent write-set lattice the drive
  uses, a `PhotoManifest` item payload (sealed manifest id, thumbnail and
  sidecar blob ids, plaintext BLAKE3, dimensions, capture time) that lives
  entirely inside the ciphertext, canonical snapshots, ingress validation and
  cross-language parity vectors (`testdata/vectors/album.json`). Client-side
  only: no server change, no migration.
- **Thumbnail derivation on demand (ADR-0109).** `GET /works/{id}/artwork?size=256`
  (also `512`, `1024`) redirects to a derived JPEG thumbnail scaled to the
  requested long edge. If the thumbnail is not yet ready the node enqueues a
  background job and redirects to the original blob with `Cache-Control: no-store`
  so the client retries; a `ready` derivation carries a short private `max-age`.
  Decompression-bomb guard (40 MP / 16 384 px / 64 MiB), JPEG EXIF orientation
  correction, Catmull-Rom scaling, and BLAKE3 content-addressing for derived
  blobs. The `artwork` embed on work cards gains a `sizes` map pointing at each
  bucket URL. GC counts derived blobs as references and cleans up derivation rows
  when a source blob is reclaimed. Requires `golang.org/x/image`.
- **Mnemosyne: a second binary for personal media (ADR-0107).** `cmd/mnemosyne`
  builds a focused service that mounts only the personal-state plane, vault blob
  upload, vault placement pins, blob content serving, device enrolment,
  encrypted-state replication, health/metrics and backup. Tokens and devices
  are managed through the CLI (direct database access), not HTTP routes; peer
  membership is the one resource route it mounts (see Fixed, #762).
  Libraries, scanner, ingest, MCP, render, relay and compat adapters are
  excluded. Default data directory `/var/lib/mnemosyne`, default port 7779
  (7778 is where heyarr's render listener conventionally sits, ADR-0079).
  The `mnemosyne_<version>_<os>_<arch>` release archive ships the binary with
  its unit and docs; the v0.5.8 archive could not be catalogued because two
  of those files were written under their directory's name, which is fixed.
- **`mnemosyne worker` subcommand (Phase 1b).** Runs the PersonalWorker role:
  four background job types (`gc_blobs`, `reconcile_peer`, `replicate_blob`,
  `chunk_blob`) and two beats (GC every 6 hours; convergence at startup then
  every 5 minutes). A Mnemosyne deployment without this process running will
  never collect garbage or converge vault blobs to remote peers.
- **`mnemosyne all` subcommand.** The operator default: runs the controller
  (personal profile) and the PersonalWorker together in one process, mirroring
  `heyarr all`. `deploy/systemd/mnemosyne.service` ExecStart is updated to use
  `mnemosyne all`. ADR-0002 Invariant 4 still holds: the two roles communicate
  only through the job table and HTTP, never an in-process pointer.
- **`config.Profile` type** with values `media` (default, existing behaviour
  unchanged) and `personal` (Mnemosyne). Validated at startup; a malformed
  value is a hard error.
- **`vault.enabled` config flag** (server-side, default `true`). When `false`,
  vault blob upload and placement-pin routes are removed from the media profile.
  Blob content serving stays on so non-vault blobs remain readable.
- **`deploy/systemd/mnemosyne.service`** and release packaging in goreleaser.
  The Mnemosyne archive is published alongside heyarr's.
- **Table-driven profile routing tests** (`internal/controller/profile_test.go`)
  covering personal profile, media profile with `vault.enabled=true`, and media
  profile with `vault.enabled=false`.

### Upgrading
- **Mnemosyne moves onto its own fabric and personal schema chains** (#975,
  ADR-0131). Its first start on this release **adopts** the database: it checks
  that the database is exactly at the last legacy migration (81), stamps the
  fabric and personal baselines without running any DDL, and fences the
  database so no earlier Mnemosyne binary will open it again. A fresh
  Mnemosyne database is built by the two chains and has no media tables. The
  ledger now runs with `NoMedia`, which refuses a database that still holds
  media rows. The migration is one-way: **rollback is restoring the
  pre-upgrade snapshot together with the previous binary**. Before upgrading,
  take a snapshot and rehearse the adoption on a copy of it
  (`docs/deploy/schema-adoption-rehearsal.md`); upgrade only on a pass. Only
  the controller adopts: a one-shot command of the new release (`backup`,
  `token`, `admin`, `fsck`, ...) refuses a database it has not adopted yet,
  so take the rollback snapshot as a file copy or with the previous binary.
  `GET /api/v1/system` on Mnemosyne reports `schema_version` as the fabric
  chain's version, with `schema_chains` beside it; a backup of an adopted
  database records the fence, 1000000, as its schema version, which is what
  makes an earlier binary refuse to restore it. heyarr is unchanged.
- **Mnemosyne refuses provider entries under `providers:`** (#959). Indexers,
  download clients and metadata providers are heyarr's acquisition plane;
  nothing on Mnemosyne reads them. A Mnemosyne config with provider entries now
  fails at startup naming the block; an explicitly empty `providers: []` (as
  bootstrap tooling writes) is accepted. Remove any entries **before**
  upgrading. heyarr is unchanged: it still refuses a bad providers block before
  starting, now from its own loader rather than from the shared config
  validation. Provider rows already in a Mnemosyne database are left in place,
  inert. This continues #961 on the director's decision, pending owner review.
- **Mnemosyne refuses library entries under `libraries:`, and no longer seeds
  quality profiles** (#961, #757). Library reconcile and quality-profile
  seeding are heyarr's media control plane: on Mnemosyne a library became rows
  and scan jobs that no Mnemosyne worker runs, and the profiles were never read.
  Both now run only in heyarr's service, and `mnemosyne` fails at startup,
  naming the block, if its configuration lists a library. An explicitly empty
  `libraries: []` (as bootstrap tooling writes) is accepted. Remove any library
  entries from a Mnemosyne config **before** upgrading. Library and quality-profile rows an
  earlier release seeded into a Mnemosyne database are left in place, inert;
  nothing deletes them.
- **`mnemosyne device gateway` and `mnemosyne device mcp` are gone** (#757).
  Both serve heyarr's media state — the Subsonic gateway over playlists,
  starred and history (ADR-0051) and the Personal MCP's reads (§73) — so they
  are now heyarr's alone: `heyarr device gateway` and `heyarr device mcp` are
  unchanged, and the rest of `mnemosyne device` is too. A Mnemosyne host that
  ran either should run it from the `heyarr` binary instead.
- **`heyarr` runs only the media profile** (#757). The controller is now a
  profile-neutral core plus one service per binary, and `cmd/heyarr` links
  only heyarr's. `heyarr controller|worker|peer|all` therefore refuses a
  configuration with `profile: personal` and names `mnemosyne`, which is how
  that profile has been run since ADR-0107. Mnemosyne's `/metrics` no longer
  carries `heyarr_playback_streams_active`, which always read 0 there.
- **Migration 00079 adds `asset_items`** (#939). On the first start after the
  upgrade, a quick backfill links multi-episode files you already hold to their
  further episodes. The log reports how many links it added. Those episodes'
  wants are satisfied on the next reconciliation pass, within 5 minutes.
- **`heyarr space compact` and `POST /spaces/{id}/compact` changed shape**
  (#681). The route takes `{"snapshot_id"}` and answers `{base, pinned,
  dropped, waiting_for}`; a body with `frontier` is a 400. The command now opens
  the space with this device's key (`--device-dir`) to verify the snapshot, or
  takes `--unverified`. Upgrade every peer before compacting a space that has
  Full Peers: a peer that predates the audit route never acknowledges, so
  compaction waits on it forever (and drops nothing).
- **A config library's `content_type` must be one Heyarr understands**
  (#896). `movie`, `series`, `music`, `book`, `document`, `game` or `rom`,
  the same set `POST /libraries` has enforced since #227. A node whose
  `libraries:` block still says `content_type: show` (or any other spelling)
  now refuses to start and names the library and the set. Fix the config
  before upgrading. If the library's database row also says `show`, changing
  the config to `series` is refused until the row matches: remove that library
  from the `libraries:` block to start, then run `heyarr library retype <library> series` and restore
  the block. Such rows are named by a warning at start and marked `(unknown)`
  in `heyarr library list`.
- **Migration 00060 runs a one-time `VACUUM`** to switch the database to
  `auto_vacuum=INCREMENTAL` (#721). On a large control plane this takes minutes
  at startup and needs free space about the size of `heyarr.db`, so plan for a
  short outage, or compact first. The migration's comments give a manual
  alternative.

### Fixed
- **One space a sibling refuses no longer holds back the others** (#1009). A
  reconcile that met any failure for a sibling skipped every space after it in
  that pass. So one change the sibling would never accept also stopped every
  later space from replicating there. A 4xx about one space now moves on to the
  sibling's next space. A sibling that is down, failing, or refusing this node
  (401, 403, 408, 429, 5xx, transport errors) still ends the pass for it.
- **A change a device can push now replicates to every sibling** (#1009). A
  device could push a change of up to 4 MiB, but a sibling accepted at most
  1 MiB. A change between the two was stored at its first site and refused by
  every other one forever, with `unexpected EOF`. Replication stops at a
  space's first failure, so everything after it in that space stopped
  replicating to that sibling too. The bulk is usually the parents list, not
  the ciphertext: a merge names every head it saw, so a wide DAG makes a large
  change. Both routes now share one bound, `protocol.MaxChangeBody` (4 MiB, the
  device route's), and an over-limit change is refused naming its size.
  **The receiving site needs this release:** a stalled space resumes at the next
  reconcile after its sibling upgrades, with nothing else to do.
- **`GET /api/v1/system` no longer fails three reads at once on a busy node**
  (#1006). Its 2-second read budget was shared and started before the drift
  report, whose placement read it does not bound. A slow placement read spent
  it, so the schema chains, the database check and the event head then all
  failed with `context deadline exceeded`, logged three warnings, and reported
  unknown or not ok. Each read now has its own 2 seconds, starting when it
  starts.
- **A sibling's withdrawal emits its events in a fixed order.** When one
  placement exchange withdrew several blobs, Mnemosyne's `blob.released`
  events came out in a different order on each run. They are now emitted in
  ascending hash order, the order the sibling offers placements in. The rows
  and the single transaction are unchanged; only the order of events within
  that exchange is now reproducible.
- **`vault purge`'s dry run counts what the purge will release** (#958). Its
  "would be released" count asked its own copy of the media check, which
  omitted ready thumbnails. A pinned blob that only a ready thumbnail reaches
  was therefore counted as releasable, although the purge (since the entry
  below) unpins it and keeps it. The dry run now asks the same check the
  purge's release does, so its count and the purge's agree. Such a blob is
  listed as still wanted in both.
- **A vault blob that only a ready thumbnail reaches is no longer released**
  (#958). Release intent (#779) checked assets and scanned library files but
  not ready derived thumbnails, which GC counts as references. Such a blob is
  rarely pinned, but when one was, unpinning or withdrawing it recorded a
  release and emitted `blob.released`. GC then refused it at reclaim, so no
  bytes were lost. Release intent and GC now share one definition of a media
  reference: an asset, a scanned library file or a ready thumbnail. Unpinning
  such a blob records no release and emits no event. GC still re-checks at
  reclaim, for a thumbnail that becomes ready after a release was recorded.
  On the same definition, the restricted-read check no longer treats a ready
  thumbnail as vault ciphertext. A reclaim that finds an asset now refuses as
  wanted again and withdraws its evidence, rather than failing on the
  database's `ON DELETE RESTRICT`, which stays the backstop.
- **Reconciliation and the upgrade scan reach every want, not just the oldest
  5000** (#942). Each sweep read one fixed page, `ORDER BY created_at, id LIMIT
  5000`, with no cursor, so every pass re-read the same oldest 5000 wants. On a
  larger library the newest wants were never re-judged: no 5-minute
  reconciliation and no upgrade eligibility. A scoped upgrade scan for one of
  them also found nothing. Both sweeps now walk every page with a
  `(created_at, id)` keyset cursor, so the batch size limits one page, not the
  whole sweep.
- **An episode that only exists inside a season pack is acquired** (#938,
  ADR-0093 amendment). An episode want searched only for `"<Title> SxxEyy"`, so
  an episode no one released on its own stayed MISSING forever. The upgrade
  workflow also never saw a better pack. When the episode search leaves nothing
  the want could take, it now searches `"<Title> Sxx"` and adds what could
  contain the episode: the season pack, or a multi-episode file. Those go
  through the same blocklist, gate and profile. The sibling episodes of that
  season do not each grab the same pack. While one want is fetching a release,
  another want of the same work that chooses it rests, with a detail naming the
  sibling. Once the pack is ingested, reconciliation satisfies it.
- **A multi-episode file satisfies every episode it holds** (#939, ADR-0086
  amendment). An `S03E08E09` file acquired for E08 was linked to E08 alone. So
  E09's want stayed MISSING over bytes already held, and could acquire a second
  copy. Ingest now also links the file to the further episodes its name spells,
  in the same season and only when the name agrees with the episode it was
  acquired for. Item-scoped satisfaction reads both links.
- **A whole-space snapshot fits through the push routes** (#681). `POST
  /spaces/{id}/snapshots` and the peer's `POST /peer/v1/state/{space}/snapshots`
  accept a body of up to 64 MiB (`protocol.MaxSnapshotBody`), where they shared
  the 4 MiB and 1 MiB bounds of a single change. A synthetic vault drive of
  10,000 entries with full metadata measured 10.4 MiB as its first snapshot, so a
  real vault's snapshot was refused at the device route and could not replicate.
- **A plan for a registered device no longer says `transcode` while handing
  the bytes over direct** (#931, ADR-0123). With a `device_id` and a `client`
  that leaves `max_height` unset, the decision held the picture to the
  device's stored height but the stream had no cap. The stream now takes the
  device's height too, and a stated `max_height` above the device's is held
  to the device's for the stream as it already was for the decision. A
  2160-line copy for a 1080-line television is now streamed at 1080 lines, as
  the plan already said.
- **`heyarr gc --apply` no longer dies partway beside a running server**
  (#910). Host commands that open the controller database directly now wait,
  for up to a minute, when the server holds its write lock past the 5-second
  busy timeout. Before, one long write on the server's side ended a sweep with
  `sqlite: beginning transaction: database is locked (SQLITE_BUSY)`. Only
  beginning a transaction is retried, because nothing has run yet at that
  point. Marking and clearing grace windows now commit in batches of 500, so a
  sweep over a whole library no longer holds the lock for that long itself.
- **A running server waits 15 seconds for another process's write lock, not
  a minute** (#910). The one-minute wait above is for one-shot commands
  (`gc`, `fsck`, `backup`, `vault purge` …), which have nothing better to do.
  The controller, the workers and the Mnemosyne server now give up after 15 s,
  so a write stuck behind a lock that is not coming back fails, and its job is
  retried, instead of every other write in the server queueing behind it.
- **fsck no longer reports a released vault blob with no bytes as damage**
  (#910). A released blob that nothing references, and whose bytes are gone,
  is now the non-damage finding `released_missing`. Once its grace window has
  passed, `gc` drops the row and lists it under `reconciled`, on either
  profile. The media profile's last-copy rule used to spare such a row forever,
  with no bytes behind it. A blob that is not released and has lost its bytes
  is still `missing` damage.
- **A plan's `decision` says `transcode` when the stream will scale down to
  the client's `max_height`** (#892). A client declaration states a height
  and no width, and the planner held a picture only to a width and height
  pair, so a copy chosen as `smallest_over_limit` was planned `direct` with
  no reasons while its stream URL carried the cap. A height now binds on its
  own (`resolution_too_high`), and beside a `device_id` the decision is held
  to the request's `max_height` when it is under the device's, as the stream
  already was. `mode` and the stream are unchanged.
- **`mnemosyne device revoke` works against a Mnemosyne node** (#914). The
  personal profile (ADR-0107) did not mount `DELETE
  /api/v1/identities/devices/{key}`, so the command answered `no route matches
  /api/v1/identities/devices/...`. An uninstalled app's admission then stayed
  valid until it expired, and the spaces were never re-keyed away from it. The
  device tombstone now has its own mount function, which both profiles
  register. The rest of the identity admin surface is still not mounted on
  Mnemosyne: users are pinned on the host with `admin user pin`. The route, and
  `device revoke`, now name the device by its `ed25519:<hex>` key, the same key
  as bare hex, or its device identity id.
- **A by-hand select or block on a want with a grab already queued now does
  what it says** (#888). `POST /desired/{id}/select` used to answer 200 for a
  want that was `QUEUED`, `DOWNLOADING` or resting idle, and the grab it queued
  then skipped. It now moves the pipeline with the selection: an idle want is
  selected and grabbed; a transfer in flight that has fetched nothing is
  replaced (the want is cancelled and selected again, the old transfer is
  removed from its client with its partial data by a new `remove_transfer`
  job, and the response's `replaced` names it); one that has fetched bytes is
  refused with 409 naming the state and progress unless `force` is set (also
  on MCP `acquire_release`); a running search or a download being verified or
  imported is refused with 409. `POST /desired/{id}/blocked` on the release a
  want is fetching cancels its grab or transfer, removes the transfer, clears
  the want's search backoff and queues a search, answering `cancelled: true`.
  A want whose transfer vanished from its client is now due a search at once
  rather than when its last search's backoff ran out. The acquisition state
  machine gains one edge, idle → `select`, for a person choosing from the last
  search's candidates.
- **A grab starts even when the download client adds torrents stopped**
  (#882). Transmission's `torrent-add` was sent without `paused`, so an
  instance with `start-added-torrents` off added every grab stopped, and it sat
  at 0% with the want reading `QUEUED` indefinitely. The add now says
  `paused: false`, as qBittorrent's now says `paused`/`stopped: false`. A grab
  that finds its torrent already there, stopped and incomplete, starts it; and
  the download poll starts a held transfer whose want is still queued on it.
  Held means stopped, incomplete, without an error, and never run (no
  `activityDate`, `downloadedEver` or `secondsDownloading`), so a transfer an
  operator paused after it started is left alone. Provider health warns when
  `start-added-torrents` is off. A Transmission provider takes an optional
  `download_dir`, sent as `download-dir`, so grabs stop landing wherever the
  client's UI last pointed; unset keeps the session default. When Heyarr sees
  the client's disk under another prefix, `path_map` must cover it.
- **A backup no longer stalls every write on the node** (#718). The backup's
  `VACUUM INTO` ran on the single writer connection, so no write could commit
  for its whole length: seconds to tens of seconds on a large control
  database. A guest's first request mints a lease, which is a write, and so
  could take up to 30 s to answer. The snapshot now runs on a reader
  connection, where WAL gives it a consistent snapshot without holding the
  writer.
- **Local control-plane backups are now pruned** (#697). The backup beat
  wrote a whole-database copy into `<data_dir>/backups` every interval and
  never removed one, so an idle node grew by gigabytes a day. After each
  backup the beat now keeps the newest 12 generations, the newest of each of
  the last 24 hours, and the newest of each of the last 7 days, and removes
  the rest. Each removal is recorded as a `control.backup_pruned` event. Tune
  it with `backup.retain.last`, `.hourly` and `.daily` (0 uses the default).
  The first cycle after upgrading prunes an existing backlog. Directories
  retention cannot identify (staging dirs, torn writes, anything else) are left
  alone.
- **Replication no longer leaks one connection per pulled blob** (#846). The
  transfer puller builds a pinned client per operation, and each one left its
  kept-alive connection in an idle pool nothing used again, so a node pulling a
  backlog from one peer filled its ephemeral port range and every pull then
  failed with `connect: cannot assign requested address`. The per-operation
  transport now disables keep-alive (it never reused a connection anyway).
- Renderer REST routes now decode percent-encoded UDNs. Desktop clients send
  `uuid%3A…` in the path; the controller had compared that spelling with a
  cached `uuid:…` and returned 404 before it contacted the renderer. Play,
  status and transport controls now resolve both forms.
- **`device generate --force --custody software` no longer strands the old
  sealed keys** (#695). It committed the new software device first and deleted
  the old `device.sealed` after, so a filesystem that refused the delete left
  the old private keys recoverable on disk and the command reporting failure.
  Each retry also generated another device. The sealed file is now moved aside
  first (if that fails, nothing is replaced), put back if generation fails, and
  deleted once the new device is committed. A leftover is removed before any
  retry generates anything.
- **Mnemosyne mounts `/api/v1/peers`, so `mnemosyne peers add` can enrol a
  sibling (#762).** The personal profile (ADR-0107) left the whole resource API
  unmounted, but every `peers` subcommand is a client over `/api/v1/peers` —
  so on a Mnemosyne node they all answered `no route matches /api/v1/peers`, no
  membership record could be written, and the peer surface, encrypted-state
  replication beat, `reconcile_peer` and `replicate_blob` it does mount had no
  sibling to reach. The peer-membership routes now live in their own mount
  function (`resources.API.MountPeers`) which the personal profile includes;
  the media profile's route table is unchanged. Tokens stay CLI-only.
- **A failed cruciform wake warning now respects the configured stderr writer (#740).**
  `warnWakeFailed` wrote directly to `os.Stderr`, bypassing the `Options.Stderr`
  writer injected via `NewRootCommand`. It is replaced by `warnWakeFailedOn(w io.Writer)`
  which returns a closure bound to the supplied writer; all `selectCustody` call
  sites pass `cmd.ErrOrStderr()`.
- **A failed phone wake no longer aborts a cruciform-offload unwrap (#688).**
  The wake is best-effort: when the notify plane is down, misconfigured or
  rate-limited, the unwrap keeps waiting on the relay up to its timeout, since
  the phone may already be awake there. The wake runs beside the relay poll, so
  a stalled node or plane cannot spend the deadline. The failure is printed at once, a
  refused device credential (401/403) says to re-enrol the device, and a
  timeout names the failed wake.
- **Jobs that fail on an outage retry it out; jobs that fail on bad input stop
  at once** (#670).
  - `poll_source`: HTTP 408, 429 and 5xx, timeouts, refused or reset
    connections and DNS failures now retry on the long transient backoff.
    404, 410, 401, 403 and malformed feed XML fail once.
  - `grab_release`: retries transiently when every download client was down
    or could not fetch the torrent because the far end did not answer
    (Transmission's "No Response (0)", 408, 429, 5xx). A client refusing the
    release still stops at the attempt cap.
  - `probe_blob`: only ffprobe rejecting the bytes is permanent now. A
    timeout, or failing to fetch the blob for the fallback, used to be marked
    permanent as well.
- **GC no longer reclaims pinned vault blobs (#719).** A vault upload made
  before #659 wrote a placement pin but no `blobs` row, and the untracked
  sweep reclaimed those bytes as orphans. On one node that destroyed 70k vault
  blobs, which then had to be re-uploaded from the device that held them. A pin
  to this peer is now enough to keep bytes. GC spares them and lists them as
  `pinned_untracked` in `heyarr gc --json`, so the gap is visible.
- **`replicate_blob` no longer replans a lost blob forever (#720).** A self-pin
  for a blob with no row and no bytes was planned every reconcile cycle and died
  every time, about 2,900 dead jobs an hour, which grew one control plane from
  124 MB to 6.4 GB. Convergence now skips such a pin and counts it as `missing`
  on `sync.reconciled`. Held bytes are still adopted as before.
- **A companion file never names a work after itself.** A scene release's
  `Screens/a00005.png` under a series library was identified by the
  `series/show` fallback as a series called "A00005" — nine of them, one per
  screenshot, on the Watch shelf. Identification now refuses a candidate for
  an artwork, subtitle or extra whose title is nothing but the file's own
  stem (a file named like a directory on its path, `Show/Show.jpg`, still
  attaches), and `Screens`, `Screenshots`, `Proof` join the extras
  directories. Works already created this way are not removed; delete them
  from a client's Remove door and they do not come back on the next scan.
- **Multi-range blob reads survive Go 1.26.9 / 1.27.2.** Those releases cap
  the ranges a `Range` header may carry (CVE-2026-78667) and, for a module on a
  go line below 1.26, default that cap to one, so a replication or web-seed
  request for several pieces came back `200` with the whole blob. The binary
  now declares `//go:debug httpservecontentmaxranges=200` (Go's own current
  default) instead of inheriting the bound from the go directive, and the
  module's go line moves to 1.26.9, the first 1.26 that knows the setting
  (1.25 is out of security support and cannot install the pinned deadcode).
- **Followed-source health reads the recorded check.** `list_followed`,
  `GET /followed-sources` and the follow views said `health: "unknown"` for
  every source on a node whose providers all reported healthy, because the
  label read the API process's in-memory registry, which never ran the check:
  the worker's health pass writes `provider_health`, and under a split
  deployment (or `heyarr all`) the controller's copy stays unchecked. The label
  now lays the recorded health over the registry's copy, the rule
  `GET /providers` already applied.

### Added
- **Retention for the event log and finished jobs (#721).** A new
  `retention:` section sets `events` (default `14d`), `jobs.succeeded` (`7d`)
  and `jobs.dead` (`30d`). `"0"` or empty disables one of them. An hourly beat
  prunes in small batches, runs `PRAGMA incremental_vacuum`, and emits
  `system.retention.cycled` with counts. A stream client whose `after` cursor
  predates the retained log gets `heyarr.stream.gap` and then the retained
  events.
- **Books get their cover from their own file.** A cover beat looks inside
  each held EPUB and PDF book once: an EPUB's declared cover image is copied
  out, and a PDF's first page is rendered by poppler's `pdftoppm` when the node
  has it (`media.pdftoppm_path`, or on `PATH`). The result is an ordinary
  artwork asset, so every client shows it unchanged, and it outranks a cover
  fetched from Open Library. The beat covers books already in the library as
  well as new ones; there is nothing to run. Without `pdftoppm`, EPUB covers are
  still extracted and PDF cover jobs wait, visible. (ADR-0105)
- **Wants name the item or edition they are for.** `get_missing_content` and
  `get_upgrade_candidates` rows carry `scope`, and at item scope `item` (the
  item's title, else its key) or at edition scope `edition` (the label). A
  followed feed yields one item-scoped want per article and a followed series
  one per episode; under the work's title alone a Missing list read as forty
  copies of one want. `title` stays the work's, so existing readers are
  unchanged.

### Security
- **Vault reads verify content addressing** (#710). `vault pull` and
  `vault get-ref` check that the manifest blob hashes to the drive entry's id
  before opening it, and that a whole-file read's content blob hashes to the
  manifest's content id; a range read rests on each frame's AEAD-bound file id
  and index. Before, a node could answer with another manifest of the same
  space, which decrypts under the same key, and the client would follow it. A
  mismatch is `vaultread.ErrBlobIntegrity`, and `vault get-ref` exits 7 for it.
- **void-which-binds-go v0.19.2** (void-which-binds-go#116). Device enrolment
  now accepts a key only in its single canonical spelling. Before, a
  whitespace-padded or upper-case rendering of one device key counted as a
  second member. That let one device supply both signatures of a k=2 remove,
  and it raised the fleet high-water. `deviceauth` judges membership through
  the library alone (`enrolment.Evaluate`, `VerifyOp`, `rp.Verifier`) and stores
  user keys in canonical form, so the bump is the whole fix. Ops minted by
  heyarr or the kmp clients are unaffected.

### Changed (BREAKING: gen2-only, void-which-binds ADR-0022)

> **Do not deploy this before ADR-0022's C2 cutover.** This build accepts only
> gen2 (Void-Which-Binds) credentials, so every gen1 (Voidbind) device, pin,
> grant, session and recovery blob stops working the moment it runs. It is
> built and staged at C1 and deployed at C2 step 6. C2 step 4's
> `heyarr space export-recovery` runs on the **pre-cutover** binary (v0.5.x on
> void-which-binds-go v0.18.x), against the stopped controller database, so its
> `heyarr-recovery-blob-v1` output is gen1 and is read only by the cutover's
> rewrap, never by this build.

- **The device library is `github.com/rarebit-one/void-which-binds-go` v0.19.0,
  which is gen2-only.** Every token must carry a `void-which-binds.*` `typ`
  (untyped and `voidbind.*` tokens are refused), signature domains and KDF labels
  take their gen2 spellings, recovery secrets are `void-which-binds1…` (a gen1
  `heyarr1…` secret is refused as `recovery.ErrGenerationRetired`), URIs use the
  `void-which-binds:` scheme with pairing invite `v=4`, and the headers are
  `Void-Which-Binds-Membership` and `Void-Which-Binds-Grant` (`X-Voidbind-Grant`
  is gone). Key files carry only `void-which-binds-*-seed:` markers, so a gen1
  device key is refused, and the default device and identity directories are
  `<config dir>/void-which-binds/{device,identity}`. Only
  `VOID_WHICH_BINDS_*` environment names are read. The peer (node) identity key
  file is unchanged.
- **The Cruciform offload invite is `void-which-binds:offload-pair?v=1&…`** (was
  `voidbind:`). A `voidbind:` invite is refused. The phone half must re-copy the
  offload vectors.
- **The space recovery blob is `heyarr-recovery-blob-v2`.** Its body and every
  wrapped key in it are sealed under the gen2 labels. A gen1
  `heyarr-recovery-blob-v1` file is refused as `ErrNotABlob`, with a message
  naming the cutover's rewrap (void-which-binds-go's `migrate/gen1`, through
  `heyarr space rewrap`) as the only reader.
- **`/v1/unwrap-wake` refuses a bare cert.** A request must carry a possession
  proof (in `possession`, or as the `<cert>~<proof>` device credential); one
  without is the opaque `401`. The bare-cert compatibility path and its
  deprecation log were for pre-v0.5.3 desktops, which are gen1 devices the
  cutover re-enrols. The desktop wake client always sends a proof.
- The web sign-in page, CLI help, OpenAPI document (operation ids
  `createVoidWhichBindsPairSession`, `putVoidWhichBindsPairSlot`,
  `getVoidWhichBindsPairSlot`) and docs use the Void-Which-Binds names.

### Added

- **`heyarr device generate --custody sealedfile` creates the device with its
  keys in a passphrase-sealed file** (void-which-binds-go ADR-0021, C2 step 2).
  The X25519 and Ed25519 seeds are drawn in memory and sealed straight into
  `device.sealed` in the device directory (mode 0600, Argon2id and
  XChaCha20-Poly1305); no seed file is ever written. The passphrase is asked for
  twice on the terminal without echo, or read from `--passphrase-file <path|->`
  or the file `HEYARR_DEVICE_PASSPHRASE_FILE` names, and must be at least 12
  characters (Unicode code points). `--custody software`, the
  default, is unchanged. Every command that opens the device store recognises a
  custody device by its record (`"key_custody": "external"`) and opens the
  sealed file: pairing (as the joining device or as the authorising member),
  `identity credential`, the device-authenticated client, the offload wake
  proof, `space` / `vault` reads and writes, `space rewrap` stage, prove and
  upload, the Personal MCP and the gateway. The passphrase is asked for on the
  first unwrap or signature and holds for five minutes across the process; the
  gateway asks at start and holds it for `--unlock-ttl` (default 12h).
  `device remove` deletes the sealed file with the record. `identity recover`
  checks the device before writing the identity, and replaces a custody device
  whose sealed file is missing or unreadable with a new sealed-file device,
  never seed files (the passphrase is taken first, from the terminal or
  `--passphrase-file`, so a refused one writes nothing; an unreadable file is
  moved aside to `device.sealed.unusable-<time>`). A sealed file protects the keys at rest as well as
  the passphrase does; it is not hardware.

- **`heyarr space rewrap` moves every space key from gen1 to gen2 for the
  cutover** (void-which-binds ADR-0022, C2 steps 4 to 7). The space keys and
  content are unchanged; each key is sealed afresh to the gen2 laptop device
  and the gen2 recovery key. It has three modes. `--from <gen1.blob> --stage
  <dir> --expect-db <db copy> [--expect <export.json>]` runs offline. It opens
  the pre-cutover `space export-recovery` blob with the gen1 secret or shares,
  through void-which-binds-go's read-only `migrate/gen1`. It writes `<dir>`
  (0700, new): `manifest.json` (`heyarr-rewrap-stage-v1`), a gen2
  `recovery.blob`, `SHA256SUMS` and `STAGE-MAC`, then proves them. The staged
  spaces must be exactly `encrypted_spaces` in the read-only database copy,
  and `--expect`'s `space_ids` when given. Any difference names every id and
  writes nothing. `--prove <dir>` opens every space through the gen2 secret
  alone, the device and the recovery blob, and checks they give the same key.
  `--upload <dir>` runs as the enrolled gen2 device. It proves the stage in
  full, checks the controller holds exactly the staged spaces and that each
  key opens the space's newest content, then uploads and reads back the two
  wraps. A space with no content is uploaded as `uploaded-empty`. It is safe
  to re-run and never deletes a wrap. `STAGE-MAC` is an HMAC-SHA256 over the
  other three files, keyed by HKDF-SHA256 from the gen2 secret under
  `heyarr/rewrap-stage-mac/v1` (#692). Every mode therefore takes
  `--gen2-secret-file`, and `--prove` and `--upload` refuse a stage whose tag
  does not verify before they use anything in it. Without the MAC, anyone who
  could write to the stage could swap an empty space's wraps for ones of a key
  they know and recompute `SHA256SUMS`. `--stage` also draws a random 128-bit
  stage id, records it in the MACed manifest and prints it. `--prove` and
  `--upload` take it back as a required `--stage-id <hex>` and refuse any stage
  whose id differs, so an older genuine stage under the same gen2 secret (one
  from before a space-key rotation, say) cannot be replayed in place of this
  run's. The manifest and every mode's output also carry the BLAKE3 digest
  (`gen1_blob_blake3`, unprefixed hex as `b3sum` prints it) of the gen1 blob
  the stage was made from; check it against `b3sum gen1.blob` run where the C2
  step 4a export wrote the blob. Secrets come only from
  `--gen1-secret-file` and `--gen2-secret-file` (one of them may be `-` for
  standard input), never from argv or a prompt. The cruciform custody backend
  is refused for the offline modes. `--json` is supported.

- **`heyarr admin user rekey <principal> <ed25519:…> --recovery-key <x25519:…>`
  replaces a pinned user identity's key in place** (void-which-binds ADR-0022,
  C2 step 6). It is the gen1-to-gen2 cutover's one write to `user_identities`:
  the principal and its row keep their ids, the signing key and the recovery
  encryption key change in a single transaction, and the membership ops signed
  under the old key are deleted with it. It is not a revoke plus an enrol, so
  `RevokeUser`'s principal cascade never runs and device rows are untouched;
  old-key devices are revoked one by one with `heyarr device revoke
  --no-rotate`. The principal is named by principal id, user identity id or
  name and must match exactly one identity. A malformed key, a key pinned to
  another identity, or the key already pinned is refused. The command opens
  the controller database directly, like `heyarr token`, so it works with the
  controller stopped or running; with it running, the command waits for the
  write lock. It emits the new `identity.user.rekeyed` event, which names the
  old and new keys and the number of ops deleted. `--json` is supported. The
  startup legacy-cert backfill now skips a device cert that names a different
  identity than its row's pinned key. Without that, the first restart after a
  rekey would fail.

- **`heyarr pair authorise` draws the invite as a terminal QR code** (#655), so
  the joining device (Cruciform's scanner, or a phone) can read it off the
  screen instead of the invite being copied across. It is drawn in half-block
  characters, only when stdout is a terminal. `--qr` forces it on and `--no-qr`
  turns it off. The invite string is still printed on its own line, so scripts
  are unaffected. The encoder is `github.com/boombuler/barcode/qr`, which is
  pure Go and imports no image codec, so §69's render guard still holds.
- **Guest mode is an M7 access lease, gated by a trusted-source allow-list
  (ADR-0094, phase 1).** A credential-less request from an allow-listed source
  address is now admitted as an anonymous `guest` principal minted as a
  short-lived access lease (`internal/leases`, the store's first non-device
  principal) carrying exactly the `browse`, `play` and `subtitle` capabilities —
  browse the shared library, resolve/stream content, fetch subtitles — with a
  1h life well under `grant.MaxTTL`. `http.guest.trusted_nets` is the new
  source-address CIDR allow-list (the site LANs and WireGuard estate client
  nets, the same ranges the deployment's systemd `IPAddressAllow` admits); it
  defaults to the private + loopback ranges and an **empty list turns the tier
  off** regardless of `http.guest.enabled`. A request from off the estate is not
  a guest — it must enrol (`401`). A guest still cannot create wants/acquire,
  follow, rate, monitor, or read/write any personal state (playlists, resume,
  ratings, history); every such write is refused `403` with the stable,
  machine-readable `capability_denied` code (reused verbatim from the grant
  layer). The one write-scoped route a guest's `play` capability reaches is
  `POST /playback`; nothing else write-scoped becomes reachable. The ADR-0074
  content-class visibility seam (managed + linked visible, vault never) is
  unchanged. Problem documents gain an optional `code` extension member for the
  machine-readable reason.

- **The node advertises itself over mDNS / DNS-SD so a client can find it
  (ADR-0094, phase 2).** A controller now announces the `_heyarr._tcp` service
  over mDNS (`224.0.0.251:5353`, `ff02::fb`) — the client-facing sibling of the
  SSDP the renderer already speaks to *find* televisions, here the node
  *announcing itself*. `internal/discovery` builds the DNS-SD records (PTR, SRV,
  TXT `{txtvers=1, path=/api/v1, tls=0|1}`, and per-interface A/AAAA) as a pure,
  unit-tested function and multicasts them on a cadence. Advertisement is gated
  to **trusted interfaces only**: it reuses the guest trust boundary
  (`http.guest.trusted_nets`) and announces solely on up, multicast-capable,
  non-loopback interfaces whose address falls inside it — never on the raw
  internet — so an empty boundary advertises to nobody, mirroring the guest
  tier's "empty allow-list = off". It advertises the TLS endpoint (the bound
  client-API port) and is inert on a socket-only or loopback-only node that names
  no LAN-reachable port. New `http.discovery.disabled` is the independent
  off-switch; advertisement is on by default where a trusted interface exists.
  Split-horizon DNS (`heyarr.<home domain>`, mechanism 1) is untouched: the app
  stays unaware of that name.

- **Device enrolment carries the identity's recovery encryption public key
  (§41, rarebit-one/heyarr-mobile#41 part 2).** The device-enrolment response
  (`POST /enrol`) now includes `recovery_encryption_key`, the user identity's
  X25519 recovery encryption **public** key (`x25519:<hex>`), so an enrolling
  device can wrap new personal-state spaces for the paper recovery recipient
  from the moment it enrols — no separate route, no manual QR/paste
  (mobile#41's Option A). The key is a public recipient only; the paper recovery
  **secret** never enters the server. Because the server has no other source for
  it, the operator registers it when pinning the user: `POST
  /api/v1/identities/users` gains an optional `recovery_encryption_key` (a
  malformed value is refused `400`), stored on `user_identities` (migration
  `00044`) beside the signing key, and surfaced on both the enrolment response
  and `IdentityUser`. `omitempty`/`""` when the identity has none (it predates
  recovery-wrap, or was pinned without one).
- **A library and a root can be removed (ADR-0083, #228).**
  `DELETE /api/v1/libraries/{id}` removes an **empty** library and its roots
  (`library_roots` is `ON DELETE CASCADE`); a library that still holds assets is
  refused with `409` naming the fix (`DELETE /api/v1/works/{id}` first), because
  `assets.library_id` is `ON DELETE SET NULL` and a raw delete would silently
  orphan a whole library's content rather than refuse. `DELETE
  /api/v1/libraries/{id}/roots/{rootID}` removes one root — always safe, since an
  asset references its library and never a root, so Heyarr just stops scanning
  that directory. Both are `write` (ordinary library management, the same class
  as the work and edition deletes), logical in ADR-0018's sense (catalog rows go,
  bytes stay for GC), and each emits its event (`content.library.deleted`,
  `content.library_root.removed`) with `bytes_removed: false`. The CLI catches
  up: `heyarr library rm`, `heyarr library root add` (a second root without a
  second library over the same tree) and `heyarr library root rm`. Deliberately
  not built: an implicit cascade of a library's *content*, and
  `quality-profile create` from the CLI (#228 item 3) — both left as their own
  follow-ups.

- **`document` is a first-class content type (ADR-0080, ADR-0063).** A followed
  RSS/Atom article, captured as a self-contained single-file HTML, now has
  somewhere to land: `document` joins movie, series, music and book in the
  identification registry, so `POST /api/v1/libraries` accepts a `document`
  library, `IsContentType("document")` is true, and a completed web-capture
  acquisition routes to that library's root instead of being blocked with
  *"no enabled library root for that content type"*. Captured `.html` bytes get
  a `text/html` media type on ingest, and a document Work surfaces on the OPDS
  acquisition feed beside books (the navigation feed already promised "every
  book, comic and document"). A captured article is attached to its known Work
  by the item-scoped want (ADR-0063), not by filename, so the document
  identifier is deliberately minimal — it exists only to keep a `document`
  library scanned from disk from falling through to the movie-first fallback
  (#227). Deliberately NOT wired into the Torznab search categories or the DLNA
  AV classes: a document is neither searched by indexer nor rendered as audio or
  video, and both already treat an unknown type gracefully.

- **TMDB metadata provider (ADR-0077, ADR-0058).** A second `metadata` provider
  kind, `tmdb`, discovers TV series and enumerates their episodes and air dates
  from The Movie Database v3 — a drop-in behind the same `FeedProvider` /
  `DiscoverySearcher` interfaces as TVDB, so `POST /api/v1/discover`, MCP
  `discover_content`, and `follow_source` work through it with no other change.
  It unblocks discovery on nodes that cannot register with TheTVDB
  (thetvdb/v4-api#382): configure it with a TMDB v4 read access token (its auth
  is one opaque `token`, sent as a bearer header, never in a URL), and it needs
  no endpoint. Serves `tv_series` only — movies, and the music/book units a
  MusicBrainz or Open Library provider would want, are deferred because heyarr's
  follow model has no non-feed source type; ADR-0077 records the exact
  generalisation each needs. Fixture-tested (ADR-0026); a key is needed only at
  deploy time (themoviedb.org signup), never in CI.

- **Poll a followed source now (ADR-0078).** `POST /api/v1/followed-sources/{id}/poll`
  forces one followed source to poll immediately instead of waiting for its
  scheduled `next_poll_at` (up to six hours out), and `POST /api/v1/followed-sources/poll`
  does it for every source at once. Both enqueue the follow beat's own
  `poll_source` job — the same enqueue the follow door and the beat use, not a
  reimplemented poll — so they inherit its dedupe idempotency (asking twice while
  a poll is queued collapses to one job) and its routing (no feed adapter leaves
  the job pending and visible, ADR-0025). A forced poll is an **extra** poll, not
  a reschedule: the source's `next_poll_at` is left as-is. Both need `write`; an
  unknown source id is a `404`. The MCP controller gains a matching `poll_source`
  write tool over the same `resources.PollSource`.
- **Browse projections (ADR-0075, #456).** `GET /api/v1/works` gains
  `sort=title|recent` (each order under its own cursor), `year`, `year_from`,
  `year_to`, `artist` and `author` filters, and `include=artwork,primary_asset`
  — the poster to show and the file a tap plays, embedded per row. An embed not
  asked for is absent; one asked for that the work lacks is `null`; without
  `include` the rows are unchanged. `GET /api/v1/works/{id}` carries both
  embeds always. `GET /api/v1/works/{id}/artwork` answers `307` to the poster's
  blob route — a `poster`/`cover` before an unnamed image before
  `fanart`/`backdrop`, holding bytes and not missing — with no resizing. The
  guest boundary (ADR-0074) applies to every projection.
- **Continue rail and episode search (ADR-0075, #456).**
  `GET /api/v1/consumption/continue` folds consumption sessions to the newest
  unfinished one per work — a position recorded, not completed — with the
  work and its poster, the edition and the asset's probed duration inlined;
  refused to a Guest, as history is. `POST /api/v1/search` now returns each
  work's `attributes` and `artwork`, and an `episodes` list of the parts of a
  work that matched by their own title: a scanned episode with its file, or an
  item a followed source projected. The MCP `search_content` tool calls the
  same function, and reports `episodes` too.
- **Artists and authors (ADR-0075, #456).** `GET /api/v1/artists` and
  `GET /api/v1/authors` page the distinct `attributes.artist` / `.author`
  across music / book works — name, count, and the cover of the first work as
  the group's picture — under their own cursors with a `q` name filter. A
  grouping, not an entity: the albums are `GET /works?artist=<name>`.
- **MCP read tools for the browse surface (ADR-0019, ADR-0075).** The controller
  MCP grows the read side the HTTP API already had: `browse_library` over
  `GET /api/v1/works` (the ADR-0075 `sort`, filters and `include`), `list_artists`
  and `list_authors` over the grouping endpoints, `continue_rail` over
  `GET /api/v1/consumption/continue`, `followed_source_items` over a followed
  source's yielded items, and `get_provider_status` over `GET /api/v1/providers`
  (indexer and download-client health). Each is read-scope and read-only and calls
  the same handler its route does. Personal state stays out (§72): none of these
  reaches a playlist, rating, reading position or history.

- **Device-aware streaming leg (ADR-0069, #432).** `POST /api/v1/playback/plan`
  accepts `client: {containers, video, audio, max_height}` and answers `mode`
  (`direct` | `stream` | `unplayable`), `url`, `mime`, `reason` and `source`
  beside the decision. `stream` is a new `GET /api/v1/playback/stream/{token}`:
  fragmented MP4 produced by one ffmpeg per request — video copied where the
  client decodes it, audio re-encoded to stereo AAC where it does not, the
  container rewrapped when that is the problem, video re-encoded and capped
  only when the client cannot decode the picture. The token is signed, bound
  to the blob, the repackage and the credential that planned it, and lives an
  hour. `media.stream_concurrency` caps live streams (default 2; 429 past it);
  ffmpeg is killed on disconnect; `heyarr_playback_streams_active` gauges what
  runs. A blob nothing has probed is probed on demand when the node has ffprobe
  and the result cached in `blob_probes`. No seeking in v1 — `?start=<seconds>`
  restarts the stream. A node with no ffmpeg answers `direct` and says why.
**Milestone 1 — Local Heyarr.** One machine, one peer, real bytes. Heyarr scans
a library, brings its files under management, serves them over HTTP with byte
ranges, and reports what it did. `make demo` verifies a build end to end in
about fifteen seconds.

- **Configuration, roles and lifecycle** — layered config (file, `HEYARR_`
  environment, flags), `controller`/`worker`/`peer` as independently runnable
  processes and as `heyarr all`, graceful shutdown that drains in-flight work.
- **Persistence** — SQLite with a single-writer pool, WAL, verified pragmas, and
  refusal to start against a schema newer than the binary.
- **Content model** — works, editions, assets, blobs, replicas and peers, with
  the multi-peer and managed/linked/vault shapes present from the start so later
  milestones are additions rather than rewrites.
- **BLAKE3 content addressing** — a content-addressed store with crash-safe
  writes, quarantine, and materialisation that tries reflink, then hardlink,
  then a copy.
- **Durable job queue** — leased, retried with jittered backoff, capability-
  routed, idempotent, with a reaper for leases whose worker died.
- **Append-only event log** — every state transition recorded, with gapless
  reconnection from any sequence number.
- **Ingest** — the single path bytes enter Heyarr. Idempotent: the same file
  twice is one blob, one asset, one replica; two paths with identical bytes are
  one blob and two assets.
- **Naive identifier** — path and filename to Work and Edition for films,
  series, music and books, recording which rule decided, so Milestone 3 can
  re-resolve deliberately rather than guess.
- **Scanner** — a fingerprint cache that makes a rescan of an unchanged library
  read nothing at all, and enqueues ingest only for what is new or changed.
- **HTTP API** — chi, RFC 9457 problem documents, argon2id bearer tokens with
  scopes, keyset pagination, an SSE event stream, and a hand-written OpenAPI
  document with a route↔spec parity test in both directions.
- **Blob byte serving** — `Range`, multi-range, `If-Range`, 206 and 416, with
  memory flat in blob size: 20 GiB costs the same as 1 MiB.
- **Integrity** — `verify_blob`, `heyarr fsck [--deep]`, and refcounted garbage
  collection that is dry-run by default and quarantines corrupt bytes rather
  than deleting them.
- **CLI** — libraries, scans, works, assets, blobs, jobs, peers and events, all
  with `--json`, over a unix socket by default. `scan --wait` exits non-zero
  when the work failed.
- **Packaging** — goreleaser binaries with checksums, SBOMs and provenance, a
  distroless container image, and a hardened systemd unit scoring 1.3 on
  `systemd-analyze security`.
- Repository scaffold: the package tree from spec §78, build and lint tooling,
  CI, and the initial architecture decision records.

**Milestone 4 — Second Full Peer.** A blob that existed on one peer exists,
verified, on two — and the system refuses to delete the last copy when it cannot
prove otherwise. `make demo` stands two peer processes up and drives the whole
arc twice: once with each node as `heyarr all`, once with each node as three
separate role processes (ADR-0002).

- **Peer identity and enrolment** — an Ed25519 identity per node, and mutually
  authenticated TLS between peers with no CA and no PKI anywhere in the path.
  Both ends pin: a peer is refused unless the certificate it presents carries the
  key the local membership record holds. Enrolment is operator-mediated and
  explicit — no discovery, no join token, no trust on first use — and revocation
  is deletion of the membership row, which closes the whole API on the connection
  already open rather than one endpoint somebody remembered to guard.
- **The peer surface** — a second listener with its own trust root, carrying
  identity, controller attachment, inventory reports, catalog snapshots and blob
  content. The client API's bearer token is not accepted there and a peer is
  never issued one.
- **Inventory exchange** — what a peer's disk holds, reported through the same
  door every other peer uses and recorded against the peer its certificate
  proved. `replicas` stays what the controller BELIEVES; an inventory is what was
  observed; the time a claim was last confirmed is stored beside it, because the
  difference between a fact and a fact about the past is what later decisions
  turn on.
- **Replication** — the destination pulls, verifies the bytes against their
  digest itself, and only then claims a replica. The controller is not on the
  byte path and there is no route that would put it there.
- **The peer surface records what it serves** — a node now logs which peer read
  which blob off it, and by which method. A Full Peer had no record of this at
  all: everything else in the fabric is written from the reader's side, so a
  source being drained by a peer was visible nowhere on the machine sending the
  bytes. It is also the only thing that tells the two surfaces apart from
  outside — the client API's blob route and the peer fabric's share a handler by
  design and its metrics label them identically, which made "the controller
  carried no bytes" unmeasurable rather than merely unmeasured. GET is logged at
  info and HEAD at debug, so the volume tracks the bytes.
- **Placement** — `PLACEMENT_CONVERGING` is reachable by a running system for the
  first time. Satisfaction names which peers are missing a blob, and distinguishes
  a gap replication is closing from bytes that are on nobody at all.
  `placement.unproven` is computed rather than assumed, and answers `false` the
  moment a second peer is required.
- **Peer health** — reachability observed from interactions rather than declared,
  edge-triggered, with `unknown` deliberately not a synonym for reachable.
- **Read routing** — a client's own site is preferred, and the reasons the other
  candidates lost are reported rather than left to be inferred.
- **Garbage collection confirms placement before unlinking** — ADR-0018's
  deferred precondition. A blob's last local copy is not removed unless another
  peer can be shown, affirmatively and recently, to hold it. An unreachable peer,
  a stale claim, a `replicas` row the peer contradicts (corrected to `missing` on
  the way past), a collector with no way to ask, and a controller that cannot be
  reached (§53) each spare the blob and say so by name, in `gc --json` and in the
  plain output. A catalog that does not describe the store in front of it refuses
  the untracked sweep outright — an empty database against a populated store used
  to unlink the library. A single-peer deployment still collects, recording
  `sole_peer` as the basis: refusing there would mean no single-node Heyarr could
  ever reclaim a byte.
- **Acceptance** — the milestone arc asserted step by step against two running
  nodes under both process models, including the controller serving no blob bytes
  during a transfer (against an instrument first proven to fire) and garbage
  collection sparing the last copy with the remote peer stopped.

**Milestone 5 — Efficient Replication.** Replication stops treating a blob as an
opaque lump: bytes are cut into content-defined chunks, a manifest describes them,
and a peer can read another peer's description of a blob before deciding what to
move. `make demo` asserts the three-way manifest state on a running fabric, that
asking never generates a manifest, that manifests are made only by a job the
convergence cycle enqueued, one peer reading another's manifest over mTLS before
pulling, the 100% control the savings are measured against, and — since #196 —
the saving itself: a damaged blob repaired from a peer for exactly one chunk of
the several it has, with the repairer's own count and the source's serving
record independently agreeing on the bytes.

- **Content-defined chunking** — FastCDC in `internal/storagefabric/chunking`,
  streaming and pure: no filesystem, no database, no CAS, no domain, and a
  memory footprint of one buffer whatever the input size. Chunk boundaries come
  from a rolling hash of the content, so inserting a byte at the front of a file
  moves the boundaries around the insertion and leaves the rest of the stream
  cutting where it did — measured at 99.9% of chunk digests surviving a one-byte
  shift, against 0% for a fixed-size chunker over the same bytes. Boundaries are
  pinned by golden fixtures asserted on Linux, macOS and Windows, because two
  peers that chunk one blob differently deduplicate nothing and nothing goes red
  to say so. Chunks are not identity; a blob is still its whole-object BLAKE3
  digest (ADR-0005).
- **Chunk manifests, and the third state `chunked` could not express** — a
  manifest is stored under the blob's whole-object digest, with the chunker
  parameters it was produced under, an ordered chunk sequence and a digest of
  the manifest itself; alongside it a local chunk index answers "where do I
  already hold these bytes" in one query. `blobs.chunked` was a boolean that had
  been `0` on every row in every deployment since Milestone 1, because nothing
  ever wrote it, and §16 needs three answers — a manifest is present, a decision
  was recorded that these bytes never need one, or nobody has decided. The API
  keeps `chunked` (computed honestly, deprecated) and gains `chunk_manifest`,
  which can say all three. Asking a blob's state never generates a manifest, and
  deleting every manifest in the store costs speed and nothing else (ADR-0034).
- **Lazy chunking, by a job** — `chunk_blob` has been in §75's job list since
  Milestone 1 with nothing behind it, and this is the handler. It streams a blob
  once, chunks it, hashes every chunk and hashes the whole object on the same
  pass; if the whole-object digest is not the blob's own name it writes no
  manifest and reports corruption on the existing path, quarantined rather than
  deleted (ADR-0018) — a manifest built from unchecked bytes would be every
  chunk digest correct, describing a file that is not the one it is named after.
  Blobs below 4 MiB are recorded as never needing a manifest rather than left
  undecided: at that size a manifest is a handful of chunks and costs the same
  full read as the transfer it would optimise. Nothing chunks at ingest and
  nothing sweeps the library; the work is enqueued by the convergence cycle that
  has just decided the bytes must cross a network, which is §16's own trigger.
  It is idempotent, keyed on the blob, and emits no event — a manifest existing
  is state, the same argument that keeps `blob.verified` out of the event log.
- **Manifests on the peer surface** — `GET /peer/v1/blobs/{hash}/manifest`, on
  the mTLS listener and nowhere else: a member that may read the bytes may read
  their description, and a bearer token is not a peer credential. The source
  answers with what it stored and decides nothing — it is never told what the
  destination holds, never asked what to send, and never computes a difference.
  Asking never generates: a GET that chunked a 20 GB blob to answer would be a
  remote denial of service with a polite name, so the manifest-less answer is
  final and the destination pulls whole. The two 404s are distinguishable and
  call for opposite actions — `no-chunk-manifest` means "these bytes are here,
  take them whole from this same source", `not-found` means "there is nothing
  here at all, try another source".
- **Worker capability advertisement** — `/api/v1/capabilities` answers what each
  worker in the fleet can do, per worker rather than per node, proven by
  execution rather than parsed from a version string: `ffmpeg -encoders` will
  list a hardware encoder on silicon that cannot run it. Advertisements narrow
  when a probe stops passing and expire, because a worker that dies cannot tidy
  up after itself. The `?capability=` filter is an exact match on the whole
  dotted string, never a prefix.
- **One-way reachability, reported at enrolment** — `heyarr peers add` observes
  both legs of a pairing and tells the operator when this node can reach the
  peer but the peer cannot reach back, naming the direction and the address the
  far node actually tried. It never refuses: under ADR-0038 each peer is
  authoritative for its own site, so such a pairing is unusual rather than
  broken — what it costs is convergence in one direction (ADR-0037).
- **Integrity repair, which never edits a blob in place** — a damaged blob is
  located chunk by chunk against its manifest, a whole replacement is
  reconstructed in the store's private staging area from the intact local
  chunks plus replacements fetched from a peer, the assembled whole-object
  digest is verified, the damaged original is moved to quarantine, and only
  then is the replacement published by the same atomic link every other write
  uses. There is no interval in which a partly assembled file answers to the
  blob's digest: during a repair the addressable blob is the original,
  unchanged, and afterwards it is the repaired one. Quarantine happens *before*
  publication so a crash between them loses the repair rather than the
  evidence. The saving is in the network — the fetch is proportional to the
  damage, the local read and write stay proportional to the blob. A repair that
  cannot complete (no manifest, no reachable peer, a peer whose copy is damaged
  too, an assembly that does not hash to the blob) changes nothing at all and
  says which it was; `heyarr fsck --repair` prints what was repaired, how many
  chunks moved, and why not (ADR-0036, ADR-0018). **The peer-backed chunk source
  is not wired in yet**: `fsck --repair` passes a nil source, which refuses
  rather than permits, so every damaged blob today is reported unrepaired with
  the reason. `make demo` asserts that refusal, in both output shapes, rather
  than skipping the command.

- **A source records how many bytes it served, and whether the read was
  ranged.** The peer surface logged *who* read *which* blob and not *how much*,
  which stopped being sufficient the moment replication gained ranged reads:
  since Milestone 5 "site-b read this blob" no longer implies "this blob crossed
  the wire". The count comes from the same response recorder the client API's
  access log uses — so `http.ServeContent` keeps its sendfile fast path, and
  `Flush`, `Unwrap` and `ReadFrom` are all still reachable through it — and it is
  what the acceptance script's byte-saving assertions are read out of. Measured
  on the source, because a destination's account of what it fetched is a claim
  about itself.

- **A peer that serves bytes it cannot back is routed around AND named** (#196
  follow-up). Repair walks the peers whose inventory says they hold a blob, and
  the first version of that walk STOPPED at a peer whose bytes did not match the
  manifest — on the argument that routing around a lie silently leaves the lie
  in place. That was half right: it also left a blob damaged that the next
  candidate could have repaired. It now continues, so the repair completes from
  whoever can supply the bytes, and every fault is reported on the way past — on
  `fsck --repair`'s own output, in its `--json` under `source_faults`, and in its
  exit status, rather than only in a log line somebody has to go looking for. A
  run that repaired everything and met a lying peer still exits non-zero, for the
  same reason `fsck` exits non-zero on damage at all.

### Changed

- **`GET /peer/v1/leases` serves only device write leases** (ADR-0048, ADR-0094,
  #285). Until now it served every active lease, including guest leases. A guest
  lease names a source address on this node's network and means nothing at a
  sibling, so it now stays on this node. Guest admission here is unchanged.
- **A request with no credential is now told "this endpoint requires a
  credential"**, not "requires a bearer token" (#802). The node also accepts the
  `Device` scheme and web-login sessions, so the old wording misled clients and
  operators reading a refusal. The status, the `WWW-Authenticate` header and the
  problem type are unchanged.
- **`heyarr device seal-tpm` is disabled** until void-which-binds-go's
  `custody/tpm` backend lands after the C2 cutover (ADR-0021). It sealed a
  device key into heyarr's legacy TPM blob, which the library will never read,
  and every device key is now gen2. The command and its flags remain, so an old
  invocation gets the explanation rather than "unknown command". The vault's
  `tpm` backend still opens an existing legacy blob.
- **void-which-binds-go moves to v0.19.1**, the custody release
  (the custody seam, `custody/sealedfile`, the `device.Store` custody mode and
  the `…With(crypto.Signer)` variants). `client.Unwrapper`, `client.Custody` and
  `client.KeyUnwrapper` are now aliases of the library's `custody` types, and
  every device-key signature and unwrap goes through the store's signer and
  holder rather than a raw key. `space recover` reads only the device's public
  key. `golang.org/x/term` (already in the module graph) is a direct
  dependency, for the no-echo passphrase prompt.

- **Push login and the cruciform-offload unwrap wake go through the shared
  notify plane (ADR-0102, void-which-binds-go#86).** Phones subscribe only to
  the standalone `void-which-binds-notify` plane, so the registry that heyarr
  embedded never had a subscriber, and both wakes reached zero devices. Now a
  login initiation calls the plane's `POST /v1/enqueue`, with `rp_base` set to
  this node. `/v1/unwrap-wake` still authenticates the desktop as before, then
  calls `POST /v1/enqueue-unwrap` for the cert's user. New config: `notify.url`,
  plus the bearer from `notify.enqueue_token_file` or
  `HEYARR_NOTIFY_ENQUEUE_TOKEN`. The bearer is never a config key and is never
  logged. A set URL with no bearer stops startup. With no URL set, login is
  QR-only and an unwrap wake answers `woken: 0`. The browser's QR response is
  now flushed before the wake is sent, so a slow plane cannot delay it.
  **Operators:** see *Push login and the unwrap wake* in
  `docs/deploy/reference-linux-host.md`.

- **The device library is `github.com/rarebit-one/void-which-binds-go` v0.18.0**
  (was `voidbind-go` v0.17.0; ADR-0013 R1 upstream renamed the module and its
  binaries, and the wire is byte-identical). The device and identity directory
  overrides are now `VOID_WHICH_BINDS_DEVICE_DIR` and
  `VOID_WHICH_BINDS_IDENTITY_DIR`, as the `--device-dir` / `--identity-dir` help
  says. The old `VOIDBIND_DEVICE_DIR` / `VOIDBIND_IDENTITY_DIR` are still read as
  a fallback and log a deprecation once per process.
- **`/v1/subscriptions` and `/v1/unwrap-wake` take a possession proof**
  (voidbind-go#70). A device sends its cert plus a proof for it (the
  `possession` field, or `cert` as `<cert>~<proof>`), and the membership ops it
  presents are recorded only once the proof verifies. A bare cert, the wire
  deployed phones still send, is still served, but nothing it presents is
  recorded, and the node logs each such device once as still to migrate.
  `heyarr`'s own unwrap-wake client now signs a fresh proof per wake.

- **`heyarr pair` runs on voidbind-go's pairing flow and the `/pair/v1` relay
  (#647, ADR-0066 amended).** `pair authorise --as identity|device|auto` builds
  the initiator from the identity store's signer (the genesis key never leaves
  the store) or from a device that is already a member. `pair enrol --invite`
  admits the device as a membership op (ADR-0068). **Breaking:** `pair enrol` no
  longer takes `--session`, because the invite now carries the session. The new
  protocol had no abort message, so a device whose code was refused waited out
  its `--timeout` before giving up (fixed by the signed refusal below).
- **A refused pairing fails fast on the new device (voidbind-go v0.17.0,
  ADR-0012; voidbind-go#64).** When the operator of `heyarr pair authorise`
  rejects the code (or the confirmation is cancelled), it now posts a signed
  refusal to the relay's new `refuse` slot, and `heyarr pair enrol` stops at
  once with "the other device refused the pairing" and a non-zero exit, instead
  of waiting out its `--timeout`. The refusal is signed by the key the new device
  compared codes with and bound to the session, so nobody else on the relay can
  forge one. Posting it is best-effort: a relay without the slot answers 400,
  `authorise` notes that on stderr, and the new device times out as before. The
  node's `/pair/v1` relay serves the slot, because it is built on voidbind-go's
  default pairing slots. The acceptance demo's refused pairing drops from about
  2s to tens of milliseconds.
- **Voidbind tokens are checked for their type (voidbind-go v0.15.0, ADR-0009
  phase 1; #646, #650).** Every verifier now checks a token's `typ` claim when it
  has one and refuses a wrong value. Untyped tokens are still accepted, and
  nothing this node mints carries `typ` yet, so what it sends is unchanged. This
  closes the gap where token kinds were told apart only by their `v` numbers,
  and those overlap (grant v1 and cert v1, cert v2 and possession v2).
- **A release search asks its indexers concurrently** (#626). They used to be
  asked one at a time, so an indexer that refused connections cost its full
  retry budget on every search.
- **Timestamps that are compared are stored in a sortable, fixed-width layout**
  (#621, migration 00055). `RFC3339Nano` drops trailing zeros, so `.1Z` sorted
  after `.15Z` in the job queue's `run_after` and lease range queries. The error
  was under a second, so it never showed.
- **A job whose payload cannot be decoded fails permanently** (#615). It used to
  spend its five retries first. The worker's schema guard is now derived from
  the embedded migrations instead of a hand-kept number that had fallen behind.

### Removed

- **heyarr's embedded notify registry** (ADR-0102). Gone: the
  `/v1/subscriptions` routes, the in-process `notify.Notifier` and its ntfy
  channel, `notify.ntfy_base_url`, and the registry's bare-cert allowance
  (`AllowBareCert` / `OnBareCert`). `/v1/unwrap-wake` still accepts a bare cert
  from heyarr desktops older than v0.5.3 (#685).
- **The legacy `/pair/sessions` relay, `internal/pairflow` and
  `internal/pairrelay`** (#648). No client used them: heyarr-kmp and voidbind-kmp
  pair over `/pair/v1`. The relay keeps its caps (256 sessions, 10-minute TTL).
- **The never-wired peer catalog snapshot store** (#625), about 1.2k lines.

### Fixed

- **A personal-state snapshot's frontier is authenticated** (#681, security).
  The frontier and space travelled beside the ciphertext, and the snapshot id is
  a public digest, so a principal with a `write` token and no space key could
  relabel a valid snapshot to newer heads, recompute the id and push it. It still
  decrypted. A snapshot is now sealed as a versioned envelope
  (`heyarr/personalstate/snapshot-envelope/v2`) that carries the record type,
  space and canonical frontier inside the AEAD, and the decoder refuses one whose
  outer space or frontier does not match what was sealed. Snapshots written
  before the envelope still decode, because a key rotation can leave one as the
  only copy of a space's state. They must be the canonical serialisation of the
  state they decode to, so another record's ciphertext (a change) cannot pass
  as an empty legacy snapshot. `statesync.OpenSnapshot` reports their frontier
  as unauthenticated, so cold start and compaction can refuse to trust it.
  Cross-language vectors are in
  `internal/personalstate/protocol/testdata/vectors/snapshot_envelope.json`.
  Readers must understand the envelope before a producer that writes it is used
  against their spaces: update heyarr-kmp clients first.
- **The OPDS catalogue root and acquisition feed answer `HEAD`** (#606). They
  were registered for `GET` only, so a reader that probes before fetching
  (KOReader does) got the router's 405 for an unmatched method, and a client
  that reads a failed `HEAD` as "not there" would call the catalogue broken.
  Both now answer `HEAD` with the `GET`'s status and headers and no body, like
  the download, OpenSubsonic and blob routes already did.

- **`replicate_blob` no longer fails forever on a FOREIGN KEY refusal** (#658).
  A vault upload recorded only a placement pin, so the catalogue had no `blobs`
  row for bytes the node held. Convergence read the self-pin as a gap and queued
  a transfer. The handler found the bytes already present and tried to record
  the replica, and `replicas.blob_hash` references `blobs`, so the insert was
  refused on every cycle, for every vault blob. The same missing row left vault
  bytes looking untracked to garbage collection. The vault upload now records
  the blob row, this node's `present` replica and the pin in one transaction.
  A held blob with no row is adopted when its replica is recorded, so a node
  that uploaded before this fix heals on its next convergence cycle without
  operator action. A `replicate_blob` whose target peer is not a member, or
  whose blob is unknown and not held, now fails permanently before any
  connection opens. Removing a peer cancels its pending transfers, each with a
  terminal `job.failed` event marked `cancelled`. Convergence no longer plans a
  pin to another peer for a blob this node has no row for.
- **A grab no longer depends on the download client reaching the indexer**
  (ADR-0076, #492). The Transmission client handed `torrent-add` the indexer's
  `.torrent` download URL as `filename`, which made Transmission fetch it — and
  a loopback-bound Prowlarr the host-native Heyarr can reach is unreachable from
  the client's own container network namespace, so its fetch returned "No
  Response" and every grab parked at SELECTED forever. Heyarr now fetches the
  `.torrent` itself over the same path that reached the indexer and hands the
  client the bytes as base64 `metainfo`, so the client is never asked to reach
  the indexer. A `magnet:` source is still passed through unchanged, and
  fetch-then-metainfo preserves a private tracker's passkey embedded in the
  `.torrent` — which converting to a bare magnet from the infohash would drop.
  The download URL is a secret and stays out of every log line and error. The
  same exposure remains on the qBittorrent client, whose upload needs a
  multipart path first; it is a noted follow-up.

- **Binding the local socket no longer poisons the content-addressed store**
  (#151). The unix socket was made owner-only by lowering the process umask to
  `0o177` across the bind. umask is per-process, not per-goroutine, and `heyarr
  all` runs the API and the worker together, so any directory another goroutine
  created inside that window came out `0o600` — `0o750 &^ 0o177` — with no
  search bit, and nothing could ever be written into it again. The store creates
  its shard directories on first use, which is during start-up, which is when
  the socket is bound: one unlucky microsecond left a shard, or the directory
  holding every shard, permanently unwritable, and every later ingest failed
  with `mkdir …: permission denied`. Reported six times over four months as a
  one-in-ten flake and once as twelve ingests out of twelve. The socket is now
  bound inside a private `0o700` directory and renamed onto its published path,
  which closes the window the umask existed for without touching process-global
  state.
- **A store that cannot be written to says so, with evidence** (#151). A
  permission failure anywhere in the store now carries a diagnosis gathered at
  the moment it happened: the parent chain from the store root down, with each
  level's mode and owner, the process umask, and whether an unrelated directory
  can still be created — which is what separates one poisoned shard from a store
  nothing can write to. A store-wide fault is reported once, at `ERROR`, rather
  than once per job that trips over it.

- **Peer liveness reaches a remote peer** (#184). Health is observed rather than
  declared, and in the topology Milestone 4 builds nothing observed it: a remote
  peer holds no bearer token, so it never reached the client API's membership
  guard — the only writer — and the idle probe spoke plain HTTPS, which an mTLS
  listener will not complete a handshake with. A remote peer's stored health
  could not leave `unknown`, which left read routing's health filter and garbage
  collection's durability check running on an input that could not move. The
  peer surface now records liveness on an authenticated inbound request, and the
  probe dials the peer fabric itself, pinned, with this node's certificate.
  `make demo` now asserts the transition — `unknown` first, then `reachable`
  after peer-surface traffic alone — and, because health can move at last, the
  garbage-collection refusal that needs a peer to ANSWER: a `replicas` row
  claiming `present` against a live peer that denies holding the bytes spares
  the blob, names the peer, and corrects the row to `missing`. That refusal
  lived only in the Go tests for the whole of Milestone 4.

### Known limitations
- **Everything Milestone 4 proves, it proves on one machine.** The two peers in
  `make demo` are two processes on one host: they share a kernel, a disk, a clock
  and a loopback interface. That establishes the protocol, the pinning, the
  verification, the refusals and the data path. It establishes nothing about a
  real network — partitions, latency, MTU, packet loss, a link that is up but
  lossy — and a green run must not be read as saying the fabric is deployable.
  Peer-to-peer mTLS, pinning, revocation and re-enrolment were exercised between
  two physical machines by hand during the milestone; no automated check does it.
- **The byte saving is asserted by `make demo`, in chunks rather than in
  percent.** Milestone 5's thesis is that replication stops re-sending whole
  files, and a milestone whose thesis is a saving has to assert the saving. It
  does: a five-megabyte blob is damaged in one chunk on one node and repaired
  from the other, and what crosses the wire is measured on the SOURCE's serving
  side against the 100% control beside it. The claim asserted is *one chunk
  fetched out of N* — not a percentage — because at the shipped chunker
  parameters (256 KiB / 1 MiB / 4 MiB) a five-megabyte blob is only a handful of
  chunks, so one chunk of it is a fifth or a third and the figure moves run to
  run with where a content-defined boundary lands in random bytes. Two
  independent instruments have to agree on the byte count: the repairer's own
  `bytes_fetched` and the source's access record. The fixture is a hundred
  megabytes and the size is load-bearing: at five it was three chunks, where the
  same correct behaviour measured anywhere between 8% and 23% depending on where
  a content-defined boundary happened to fall. Twenty times the fixture costs
  the acceptance run nothing measurable — 187s before, 188s after, against a
  240-second budget.
- **Three of the four savings are still asserted in Go, not by `make demo`.** A
  resumed transfer (74.5% of a 512 KiB blob after a real `SIGKILL`, 29 of 110
  chunks kept), a modified file replicated to a peer holding the original
  (1.1%), and 3 KiB prepended (1.2%) are measured on the source's serving side
  in `internal/peer/transfer`, each with its own control. Driving them from a
  shell would need a transfer interrupted at a chosen point — a test hook in
  production code, or a race — or a second blob built to share chunks with the
  first, which moves catalogue counts the acceptance script asserts elsewhere. A
  flaky assertion about a saving would be worse than saying so here.
- **Every saving figure is a demonstration, not a benchmark.** They are measured
  on fixtures sized to fit a 240-second acceptance budget. The ratios are real
  and so are the controls; a number taken on a few megabytes says nothing about
  a twenty-gigabyte blob over a link slower than a disk.
- **Repair has not been proven against real disk corruption.** Every damaged
  blob in this repository's tests was damaged by overwriting bytes through the
  filesystem. That is not bit rot, a failing sector, or a torn write — the three
  things repair exists for — and it is not a filesystem that returns EIO.
- **Partial transfer state now survives an attempt**, and what a resumed
  transfer may believe about it is exactly one thing: nothing it has not
  re-hashed against a manifest entry it holds and verified itself (ADR-0035).
  The resume unit is a chunk, never a byte offset; partial bytes are addressable
  by nothing and are never a replica; a blob with no manifest is not resumable
  and is retried whole.
- **Manifests are lazy**, so a blob may have one, may be recorded as never
  needing one, or may not have been decided about — and the third is the
  ordinary state of a library nothing has replicated. A single-node Heyarr stays
  entirely `undecided` and exercises none of the chunk paths.
- **A real host name and a personal home directory are still in this public
  repository** (#211), the same class of content Milestone 4 scrubbed.
- The event stream's `job.succeeded` / `job.failed` events and its live tail
  work across roles, but `/api/v1/system` exposes no head sequence, so a client
  that wants to follow from "now" must replay from zero.
- Linked and vault asset classes exist in the schema and are never written; only
  managed assets are created.
- A deployment of exactly one peer remains supported forever, and says so on the
  wire through `placement.unproven`.
