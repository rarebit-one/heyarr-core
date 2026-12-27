# Architecture decision records

Short records of decisions that were expensive to make and would be expensive to
reverse. Each states a decision, why, and — where it matters — what would make us
revisit it.

An ADR that merely describes the code is not worth having.

| # | Decision | Status |
|---|---|---|
| [0001](0001-module-path-and-repository-identity.md) | Module path and repository identity | Accepted |
| [0002](0002-one-binary-roles-as-subcommands.md) | One binary, roles as subcommands | Accepted |
| [0003](0003-the-control-plane-is-single-writer-sqlite.md) | The control plane is single-writer SQLite | Accepted |
| [0004](0004-pure-go-sqlite-driver.md) | Pure-Go SQLite driver | Accepted |
| [0005](0005-blake3-whole-object-digest-is-the-canonical-byte-identity.md) | BLAKE3 whole-object digest is the canonical byte identity | Accepted |
| [0006](0006-the-cas-owns-bytes-paths-are-not-identity.md) | The CAS owns bytes; paths are not identity | Accepted |
| [0007](0007-storage-fabric-package-boundary.md) | Storage Fabric package boundary | Accepted |
| [0008](0008-durable-leased-capability-routed-jobs.md) | Durable, leased, capability-routed jobs | Accepted |
| [0009](0009-events-are-first-class-from-milestone-1.md) | Events are first-class from Milestone 1 | Accepted |
| [0010](0010-the-peer-model-exists-from-milestone-1-with-exactly-one-peer.md) | The peer model exists from Milestone 1, with exactly one peer | Accepted |
| [0011](0011-milestone-1-authentication-scoped-bearer-tokens-loopback-by-default.md) | Milestone 1 authentication: scoped bearer tokens, loopback by default | Accepted |
| [0012](0012-peer-to-peer-authentication-mtls-over-ed25519-peer-identity.md) | Peer-to-peer authentication: mTLS over Ed25519 peer identity | Accepted |
| [0013](0013-blob-serving-is-a-contract-not-an-endpoint.md) | Blob serving is a contract, not an endpoint | Accepted |
| [0014](0014-ingest-materialisation-reflink-then-hardlink-then-copy.md) | Ingest materialisation: reflink, then hardlink, then copy | Accepted |
| [0015](0015-openapi-is-hand-written-and-contract-tested.md) | OpenAPI is hand-written and contract-tested | Accepted |
| [0016](0016-licensing-agpl-30-or-later-dco-no-cla.md) | Licensing: AGPL-3.0-or-later, DCO, no CLA | Accepted |
| [0017](0017-time-identifiers-and-determinism.md) | Time, identifiers and determinism | Accepted |
| [0018](0018-deletion-is-logical-bytes-are-reclaimed-by-garbage-collection.md) | Deletion is logical; bytes are reclaimed by garbage collection | Accepted |
| [0019](0019-mcp-lands-in-milestone-3-not-milestone-1.md) | MCP lands in Milestone 3, not Milestone 1 | Accepted |
| [0020](0020-managed-linked-and-vault-assets.md) | Managed, linked and vault assets | Accepted |
| [0021](0021-encrypted-vault-content.md) | Encrypted vault content | Proposed |
| [0022](0022-device-enrolment-and-key-recovery.md) | Device enrolment and key recovery | Accepted |
| [0023](0023-the-external-media-toolchain-is-optional.md) | The external media toolchain is optional, capability-routed and pinned | Accepted |
| [0024](0024-one-consumption-session-model.md) | One ConsumptionSession model for watching, listening and reading | Accepted |
| [0025](0025-external-services-are-optional-and-capability-routed.md) | External network services are optional and capability-routed | Accepted |
| [0026](0026-indexers-are-not-reproducible-so-fixtures-are-the-primary-test-strategy.md) | Indexers are not reproducible, so fixtures are the primary test strategy | Accepted |
| [0027](0027-acquisition-state-is-four-facts-not-one-ordinal.md) | Acquisition state is four facts, not one ordinal | Accepted |
| [0028](0028-discovery-binds-to-torznab-not-prowlarr.md) | Discovery binds to Torznab, the protocol, not Prowlarr, the product | Accepted |
| [0029](0029-a-full-peer-is-controller-attached.md) | A Full Peer is controller-attached and runs no control plane | Superseded by 0038 |
| [0030](0030-replication-is-a-destination-pull.md) | Replication is a destination pull; the controller never carries bytes | Accepted |
| [0031](0031-provider-credentials-are-typed-by-their-auth-scheme.md) | Provider credentials are typed by the provider's declared auth scheme | Accepted |
| [0032](0032-the-personal-mcp-is-device-side-and-device-keys-land-before-they-authorise-anything.md) | The Personal MCP is device-side, and device keys land before they authorise anything | Accepted |
| [0033](0033-a-full-peer-authenticates-to-the-controller-with-its-peer-identity.md) | A Full Peer authenticates to the controller with its ADR-0012 identity | Accepted |
| [0034](0034-a-chunk-manifest-is-an-optimisation-not-an-identity.md) | A chunk manifest is an optimisation, and a blob is never addressed by its chunks | Accepted |
| [0035](0035-a-resumed-transfer-trusts-nothing-it-has-not-re-verified.md) | A resumed transfer trusts nothing it has not re-verified itself | Accepted |
| [0036](0036-integrity-repair-stages-a-whole-replacement.md) | Integrity repair stages a whole replacement; a blob is never edited in place | Accepted |
| [0037](0037-one-way-reachability-is-reported-not-refused.md) | One-way reachability is reported at enrolment, never refused | Accepted |
| [0038](0038-there-is-no-central-authority-peers-are-repositories.md) | Each peer is authoritative for its own site | Accepted |
| [0039](0039-worker-capability-advertisement-is-durable-proven-by-execution-and-expires.md) | Worker capability advertisement is durable, proven by execution, and expires | Accepted |
| [0040](0040-a-renderer-fetches-bytes-with-a-capability-not-a-credential.md) | A renderer fetches bytes with a capability, not a credential | Accepted |
| [0041](0041-a-transfer-session-is-local-and-pieces-are-not-chunks.md) | A TransferSession is local to a peer, and pieces are not chunks | Accepted |
| [0042](0042-piece-exchange-is-native-and-rides-the-peer-surface.md) | Piece exchange is Heyarr's own, and rides the peer surface | Accepted |
| [0043](0043-a-piece-transfer-writes-sparsely-and-its-bitset-is-a-hint.md) | A piece transfer writes sparsely, and its record of what landed is a hint | Accepted |
| [0044](0044-a-controller-backup-is-a-signed-whole-database-snapshot.md) | A controller backup is a signed whole-database snapshot, a restore verifies it, and it carries the controller's identity wrapped | Proposed |
| [0045](0045-a-partial-holding-is-transfer-scoped-and-never-a-replica.md) | A partial holding is transfer-scoped, and is never a replica | Accepted |
| [0046](0046-a-control-plane-backup-is-pushed-to-peers.md) | A control-plane backup is pushed to peers; content is pulled by them | Proposed |
| [0047](0047-a-peer-says-what-it-speaks-and-a-web-seed-is-a-configuration.md) | A peer says what it speaks, and a web seed is a configuration | Accepted |
| [0048](0048-a-cross-site-grant-is-a-signed-expiring-delegation.md) | A cross-site grant is a signed, expiring delegation verified against a pinned key | Accepted (amended: a lease lifts a device to write at an opted-in sibling) |
| [0049](0049-a-space-key-is-wrapped-for-a-device-encryption-key-and-a-peer-cannot-unwrap-it.md) | A space key is wrapped for a device encryption key, and a peer cannot unwrap it | Proposed |
| [0050](0050-external-identifiers-are-readable-for-knowledge-graph-reconciliation.md) | External identifiers are readable, for knowledge-graph reconciliation | Accepted |
| [0051](0051-personal-state-reaches-clients-through-a-device-gateway-not-the-controller.md) | Personal state reaches clients through a device gateway, not the controller | Accepted |
| [0052](0052-a-disposable-download-daemon-earns-a-scheduled-lane.md) | A disposable download-client daemon earns a scheduled acceptance lane (amends 0026) | Accepted |
| [0053](0053-a-weblogin-broker-for-browser-and-tv-qr-login.md) | A weblogin.Broker for browser/TV QR login (and, later, push) | Accepted |
| [0054](0054-client-strategy-first-party-key-holder-compat-adapters-are-reach.md) | Client strategy: a first-party device-side key-holder is the product; compat adapters are reach | Accepted |
| [0055](0055-a-push-login-channel-over-the-voidbind-notify-plane.md) | A push-login channel over the Voidbind notify plane | Accepted; superseded in part by 0102 |
| [0056](0056-the-item-scope-is-the-sanctioned-addition.md) | The Item entity and the item scope are the sanctioned addition, not a retrofit | Accepted |
| [0057](0057-a-followed-source-projects-items-onto-wants.md) | A followed source projects items onto wants; the follow beat is the search beat's sibling | Accepted |
| [0058](0058-the-feed-provider-is-capability-metadata-tvdb-first.md) | The feed adapter is a CapabilityMetadata provider; TVDB is the first, TMDB is pluggable | Accepted |
| [0059](0059-the-poll-outcome-is-stored-and-a-want-is-created-through-one-path.md) | The poll outcome is stored (not derived), and a want is created through one shared path | Accepted |
| [0060](0060-a-direct-release-acquires-a-non-search-source.md) | A direct release acquires a non-search source (podcast enclosures) | Accepted |
| [0061](0061-a-follow-management-grant-is-the-interim-web-login-write-path.md) | A follow-management grant is the interim web-login write path | Accepted |
| [0062](0062-a-followed-youtube-video-is-acquired-by-a-tagged-subprocess-transport.md) | A followed YouTube video is acquired by a tagged subprocess transport | Accepted |
| [0063](0063-a-followed-article-is-archived-as-a-self-contained-single-file.md) | A followed article is archived as a self-contained single file | Accepted |
| [0064](0064-a-followed-source-is-routed-to-its-adapter-by-type.md) | A followed source is routed to its adapter by type | Accepted |
| [0066](0066-the-node-hosts-the-voidbind-relay-beside-its-legacy-pair-relay.md) | The node hosts the Voidbind relay beside its legacy pair relay | Accepted (amended: the legacy relay is retired) |
| [0067](0067-a-paired-device-enrols-itself-and-earns-only-the-read-floor.md) | A paired device enrols itself, and earns only the read floor | Accepted (refined by 0128: a member's device writes to the spaces whose current key it holds) |
| [0068](0068-membership-ops-replace-root-only-certs.md) | Membership ops replace root-only certs | Accepted |
| [0069](0069-a-client-that-cannot-decode-the-source-gets-an-on-the-fly-repackage.md) | A client that cannot decode the source gets an on-the-fly repackage | Accepted (amended by 0126: also a seekable HLS presentation) |
| [0070](0070-a-device-refusal-hints-only-at-a-clock.md) | A device refusal hints only at a clock, a proof's life is capped, and a session dies with its approver | Accepted |
| [0071](0071-an-edition-is-deletable-and-a-followed-work-refuses-it.md) | An edition is deletable, logically, and a followed work refuses it | Accepted |
| [0072](0072-opt-in-native-tls-on-the-client-api.md) | Opt-in native TLS on the client API, and an explicit public origin | Accepted |
| [0073](0073-the-catalog-converges-by-an-editorial-op-log-over-a-re-derivable-base.md) | The catalog converges by an editorial op-log over a re-derivable base | Proposed |
| [0074](0074-guest-is-a-first-class-read-only-browse-mode.md) | Guest is a first-class read-only browse mode over the shared library | Accepted |
| [0075](0075-browse-is-a-projection-over-the-catalog.md) | Browse is a projection over the catalog | Accepted (film `primary_asset` amended by 0123) |
| [0076](0076-heyarr-resolves-the-torrent-and-hands-the-client-metainfo.md) | Heyarr resolves the .torrent and hands the client the metainfo | Accepted |
| [0077](0077-a-second-metadata-provider-drops-in-and-non-feed-works-are-deferred.md) | A second metadata provider (TMDB) drops in behind the same interface; non-feed works (movies, music, books) are deferred | Accepted |
| [0078](0078-an-on-demand-poll-reuses-the-poll-job-and-never-reschedules.md) | An on-demand poll reuses the poll job and never reschedules | Accepted |
| [0079](0079-renderers-get-a-plain-http-origin-of-their-own.md) | Renderers get a plain-HTTP origin of their own | Accepted |
| [0080](0080-document-is-a-first-class-content-type.md) | `document` is a first-class content type, not a reuse of `book` | Accepted |
| [0081](0081-a-folder-that-names-a-season-is-a-season-of-its-series.md) | A folder that names a season is a season of its series | Accepted |
| [0082](0082-acquisition-strategy-per-content-type.md) | Acquisition strategy is chosen per content type | Accepted |
| [0083](0083-a-library-and-a-root-are-deletable-a-non-empty-library-refuses.md) | A library and a root are deletable; a non-empty library refuses | Accepted |
| [0084](0084-embedded-subtitles-are-extracted-to-sidecar-assets.md) | Embedded subtitle tracks are extracted to sidecar assets on ingest | Accepted |
| [0092](0092-discovery-is-one-search-and-the-result-carries-the-action.md) | Discovery is one search, and the result — not the door — carries the action | Accepted |
| [0094](0094-a-guest-on-a-trusted-network-watches-without-an-identity.md) | A guest on a trusted network watches without an identity | Proposed |
| [0099](0099-discovery-gains-a-want-scoped-candidate-and-book-music-search.md) | Discovery gains a want-scoped candidate; TMDB movies, Open Library books and MusicBrainz music become discoverable | Accepted |
| [0100](0100-a-playlist-name-is-an-lww-register-inside-the-playlist-crdt.md) | A playlist's name is an LWW register inside the playlist CRDT, and unknown ops are ignored first | Proposed |
| [0101](0101-a-vault-change-names-its-log-heads-and-compaction-is-the-peers-job.md) | A vault change names the log heads it saw, a device snapshots, and compaction stays the peer's job | Proposed |
| [0102](0102-wakes-go-through-the-shared-notify-plane.md) | Wakes go through the shared notify plane, and heyarr holds no subscription registry | Accepted |
| [0103](0103-a-space-key-has-epochs-and-a-rotation-seals-the-previous-key-under-the-next.md) | A space key has epochs, and a rotation seals the previous key under the next | Proposed |
| [0104](0104-a-restricted-principal-reaches-only-the-spaces-a-device-granted-it.md) | A restricted principal reaches only the spaces an owner's device granted it | Proposed |
| [0105](0105-a-books-own-file-is-its-first-cover-source.md) | A book's own file is its first cover source | Accepted |
| [0106](0106-playback-selects-preferred-dialogue-before-streaming.md) | Playback selects preferred dialogue before streaming | Accepted |
| [0107](0107-personal-media-is-a-second-service-that-mounts-only-the-personal-plane.md) | Personal media is a second service that mounts only the personal plane | Accepted |
| [0108](0108-a-shared-space-is-wrapped-for-another-members-devices-and-only-an-owners-device-changes-membership.md) | A shared space is wrapped for another member's devices, and only an owner's device changes membership | Proposed |
| [0109](0109-artwork-thumbnails-are-derived-blobs.md) | Artwork thumbnails are derived blobs; `?size=` names a bucket | Accepted |
| [0110](0110-webcapture-falls-back-to-feed-content-when-article-page-is-blocked.md) | Webcapture falls back to the feed's own full content when an article page is blocked | Accepted |
| [0111](0111-playback-picks-the-shortest-working-route-the-client-relays-only-when-needed.md) | Playback picks the shortest working route; the client relays only when needed | Proposed |
| [0112](0112-a-client-that-will-lose-its-key-takes-capabilities-ahead.md) | A client that is about to lose its key takes capabilities ahead | Accepted |
| [0113](0113-a-space-change-names-its-kind-and-a-drive-entry-carries-its-own-metadata.md) | A space change names its kind, and a drive entry carries its own metadata | Proposed |
| [0114](0114-a-site-asks-its-sibling-what-to-hold-and-pulls-it.md) | A site asks its sibling what to hold, and pulls it | Proposed |
| [0115](0115-known-media-types-inherit-searchable-starting-profiles.md) | Known media types inherit searchable starting profiles | Proposed |
| [0116](0116-subsonic-projects-music-assets-as-tracks.md) | Subsonic projects music assets as tracks | Proposed |
| [0117](0117-opds-offers-each-book-asset.md) | OPDS offers each book asset | Proposed |
| [0118](0118-game-is-a-first-class-content-type.md) | `game` is a first-class content type, fetched from a store it is owned on | Proposed |
| [0119](0119-a-site-publishes-the-release-it-chose-and-its-siblings-acquire-it-themselves.md) | A site publishes the release it chose, and its siblings acquire it themselves | Accepted (amended: a non-swarm asset, and a dead swarm's release on the sibling's report, are pulled from the origin, per library; the origin asks its siblings what they did with its choice) |
| [0120](0120-a-game-is-fetched-from-its-store-and-verified-before-it-counts.md) | A game is fetched from its store, and verified before it counts | Proposed |
| [0121](0121-a-rom-is-searched-by-platform-and-title.md) | A ROM is its own content type, searched by platform and title | Proposed |
| [0122](0122-held-films-and-series-are-enriched-on-the-node-and-a-backdrop-is-its-own-face.md) | Held films and series are enriched on the node, and a backdrop is its own face | Proposed |
| [0123](0123-playback-chooses-among-a-works-copies-by-what-the-client-can-show.md) | Playback chooses among a work's copies by what the client can show | Accepted |
| [0124](0124-a-library-is-renamed-in-place-its-id-is-its-identity.md) | A library is renamed in place; its id is its identity | Accepted |
| [0125](0125-an-hdr-re-encode-for-an-sdr-screen-is-tone-mapped.md) | An HDR re-encode for an SDR screen is tone-mapped, and one that cannot be is refused | Accepted |
| [0126](0126-a-stream-plan-is-also-a-seekable-hls-presentation.md) | A stream plan is also a seekable HLS presentation, cut where every run cuts it | Accepted |
| [0127](0127-a-library-type-heyarr-does-not-understand-is-retyped-by-its-operator.md) | A library type Heyarr does not understand is retyped by its operator | Accepted |
| [0128](0128-a-members-device-writes-to-the-spaces-whose-current-key-it-holds.md) | A member's device writes to the spaces whose current key it holds | Accepted |
| [0130](0130-comic-issue-requests-are-explicit-and-local.md) | Comic issue requests are explicit and local | Proposed |
| [0131](0131-schema-ownership-is-split-into-chains-and-adopted-by-stamping.md) | Schema ownership is split into chains, and an existing database is adopted by stamping | Accepted |
| [0132](0132-guest-casting-is-opt-in-per-renderer.md) | Guest casting is opt-in per renderer | Proposed |
| [0133](0133-light-albums-group-held-recordings-for-browsing.md) | Light albums group held recordings for browsing | Proposed |
