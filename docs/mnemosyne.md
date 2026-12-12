# Mnemosyne

Mnemosyne is a second binary built from the heyarr-core repository. It is the
personal-plane half of ADR-0107 ("personal media is a second service that
mounts only the personal plane"): a focused service for encrypted vaults, drive
CRDT state and placement pins, with no media library, no scanner and no
playback surface.

## Why a second binary?

ADR-0107 records the decision. The short version: personal media and mass media
have different trust models, different scaling profiles and different operator
concerns. A node that holds only encrypted vaults has no reason to run a
library scanner, an ingest scheduler or a compat adapter. A separate binary
makes that clear in the process table, the firewall and the systemd unit,
rather than hiding the distinction inside a feature flag.

## What Mnemosyne mounts

| Surface | Condition |
|---------|-----------|
| Blob content serving (GET/HEAD `/api/v1/blobs/{hash}/content`) | Always |
| Vault blob upload (PUT `/api/v1/vault/blobs/{hash}`) | Always (`vault.enabled` is unconditionally true) |
| Vault placement pins (`/api/v1/vault/placements`) | Always |
| Personal-state plane (`/api/v1/spaces`, `/api/v1/state/replicate`) | Always |
| Shared-space membership (`GET/POST /api/v1/spaces/{id}/members`, `DELETE /api/v1/spaces/{id}/members/{member}`, ADR-0108) | Always (part of the personal-state plane; the media profile mounts it too) |
| Service recipients (`/api/v1/service-recipients`) | Always |
| Peer membership (`/api/v1/peers`, `/api/v1/peers/{id}`, `/api/v1/peers/{id}/reconcile`) | Always (#762) |
| Device enrolment (`/enrol`, `/membership`) | Always |
| Health and metrics (`/healthz`, `/readyz`, `/metrics`) | Always |
| Backup beat | Always |
| Encrypted-state replication beat | Always |
| Discovery (mDNS / DNS-SD `_mnemosyne._tcp`, instance `mnemosyne`, SRV target `mnemosyne.local.`) | Same conditions as heyarr: a LAN-reachable port, a trusted multicast-capable interface (`http.guest.trusted_nets`), `http.discovery.disabled` unset. heyarr clients browsing `_heyarr._tcp` never see it; a Mnemosyne client browses `_mnemosyne._tcp` |
| `gc_blobs` job type (reclaim orphaned vault bytes) | Worker role only (`mnemosyne worker` / `mnemosyne all`) |
| GC beat (every 6 hours, no startup run) | Worker role only |
| `reconcile_peer` job type (plan vault-blob convergence toward placement-pin desired set) | Worker role only |
| Convergence beat (at startup, then every 5 minutes) | Worker role only |
| `replicate_blob` job type (mTLS blob transfer to named peers, bounded concurrency) | Worker role only |
| `chunk_blob` job type (produce chunk manifests for resumable large-blob transfers) | Worker role only |

**Not mounted on the HTTP surface:** the rest of `resources.API` (the route
function that registers works, assets, libraries, jobs, tokens, devices, events
and sessions) is not mounted on the personal profile. The one piece of it that
is mounted is peer membership (`MountPeers`): `mnemosyne peers add/list/show/
remove/ping/attach/report-inventory` are thin clients over `/api/v1/peers`,
exactly as heyarr's are, and without that route no membership record could ever
be written — so the peer surface, the encrypted-state replication beat,
`reconcile_peer` and `replicate_blob` would all be mounted with no sibling to
reach (#762). Enrolment is admin-scoped in both directions (ADR-0012); the list
is `read`. The only other piece is the device tombstone
(`DELETE /api/v1/identities/devices/{device}`, admin), which
`mnemosyne device revoke` calls (#914); see below.

Tokens are different: `mnemosyne token create` opens the database directly
rather than going through HTTP, so `/api/v1/tokens` stays unmounted. The CLI
loads the same mnemosyne profile as the server, so it opens the same
`mnemosyne.db` — a token minted on the command line is one the server knows.

User pins are the same. `/api/v1/identities/users` is not mounted, so the
first user is pinned on the host with `mnemosyne admin user pin <name>
<ed25519:public-key> --recovery-key <x25519:public-key>` (ADR-0032), which also
opens `mnemosyne.db` directly. A pin is local to one controller: the encrypted
state replication beat carries spaces, changes and wrapped keys, never pinned
identities, so pin the user on each sibling its devices enrol at.

A device paired on the command line enrols itself the way a phone does, with
`mnemosyne device enrol --peer <url>`: it posts its admitting op, a fresh
possession proof and the membership ops it knows to `POST /enrol` (ADR-0067).
No admin token is involved, and the user must already be pinned. A space key
can only be wrapped for an enrolled device (enrol-before-wrap, ADR-0049), so
enrol at the controller the device creates or opens spaces through. A wrapped
key replicated to a sibling is not gated on enrolment there.

Write authorisation is the third such step. An enrolled device carries write
once its key holds a management grant (ADR-0065); `/session/management-grants`
is not mounted, so the host grants it with `mnemosyne admin management grant
<ed25519:device-key> --reason <why>` (and `revoke` / `list`). A device needs
write here to create the spaces it owns, register an executor's service
recipient and grant the executor a space (ADR-0104).

Revocation is the one identity route that is mounted (#914). Uninstalling an
app destroys its keys but not its admission, which stays valid until it
expires, so retiring a device means tombstoning it at each controller it
enrolled at:

```
mnemosyne device revoke <device> --device-dir <dir> --addr https://<node>:7779 --token <admin>
```

`<device>` is the device identity id (as `mnemosyne admin user list` and
`space wrap --dry-run` show it), its `ed25519:<hex>` key, or the same key as
bare hex. The command calls `DELETE /api/v1/identities/devices/<device>`
(admin), and the device stops authenticating at once. It then re-keys every
space wrapped for the revoked device's encryption key that the `--device-dir`
device can open, and reports any it could not as skipped
(`space rotate --revoke`, ADR-0049, ADR-0103). Pass `--no-rotate` to tombstone
only. The tombstone is local to the controller; the re-key replicates like any
other change. Pinning and unpinning users, and admin enrolment of a device,
stay on the host (`admin user pin`) and `POST /enrol`.

Mnemosyne **does not** mount: the rest of the resource API, library/scanner/
ingest, search, acquisition, the MCP surface, render, relay, DLNA, OPDS,
Subsonic, pair relay or any provider integration.

## Giving a new device its spaces (ADR-0049)

Pairing and enrolling a new device admits it to the user's identity but wraps
it no space key, so it lists the user's spaces and opens none of them. One of
the user's devices that holds a space's key wraps it for the new one; the
controller cannot, as it holds no key:

```
# On a device that holds the space, enrolled and write-authorised at the
# controller the new device enrolled at:
mnemosyne space wrap <space-id> --all-devices --dry-run   # which devices lack it
mnemosyne space wrap <space-id> --all-devices             # or --device <device-id>
```

It wraps only for the caller's own user's devices that are enrolled, not
revoked and carry an encryption key; it skips any that already hold the
current key, so it is safe to run again. The copies replicate like any other
wrapped key. Run it once per space.

## Sharing a space (ADR-0108)

The space is the unit of sharing. Only the owner's device changes who a
`personal`, `shared` or `research` space is shared with (any
management-authorised device on a `family` space, or on a space with no
recorded owner); members may not re-share. Adding a member is two steps, and
the CLI does both:

```
# From the owner's enrolled device: record the membership, then wrap the
# space's current key for each of the member's enrolled devices.
mnemosyne space members add <space-id> --user <principal>
mnemosyne space members list <space-id>
```

From the first membership row on, a wrap for an enrolled device whose user is
not a current member is refused with `wrap_recipient_not_member`. Recovery keys
and granted service recipients are not member devices and pass as before; a
recipient the space was created for keeps being re-wrapped.

Removing a member records a tombstone and names the rotation that completes
it. The server cannot rotate (it holds no key), so the removed member's devices
keep the copies they hold until the owner's device re-keys the space without
them. That rotation works for every kind of space, because every client
reads across key epochs through the key history (#698, #706):

```
mnemosyne space members remove <space-id> --user <principal>
# then, with an admin token, the rotation it prints:
mnemosyne space rotate <space-id> --revoke <device-key> [...]
```

## Default configuration

| Setting | Default |
|---------|---------|
| Data directory | `/var/lib/mnemosyne` |
| Listen address | `127.0.0.1:7779` (7778 is heyarr's conventional render-listener port, ADR-0079) |
| Unix socket | `/var/lib/mnemosyne/mnemosyne.sock` |
| Database | `/var/lib/mnemosyne/mnemosyne.db` |
| Profile | `personal` (fixed; cannot be changed) |
| Vault enabled | `true` (fixed; Mnemosyne is the vault service) |

All settings can be overridden via the config file or `MNEMOSYNE_*` environment
variables. The config file format is identical to heyarr's; unused fields are
silently ignored, except the media-only blocks that would make Mnemosyne queue
work it never runs: library entries under `libraries:` are refused at startup
(#961), as are provider entries under `providers:` (#959; an explicitly empty
`libraries: []` or `providers: []` is accepted), `acquisition.fan_out` and `acquisition.peer_pull`. Mnemosyne
reconciles no library, seeds no quality profile and runs no indexer, download
client or metadata provider.

## Running

`mnemosyne all` is the operator default. It runs the controller (personal
profile) and the PersonalWorker in one process, which is what the systemd unit
and the homelab-ops Nix module both use. Run `serve` and `worker` as separate
processes only when they need to run on different machines or at different
resource limits.

```
# Operator default: controller + worker in one process (the systemd ExecStart)
mnemosyne --config /etc/mnemosyne/config.yaml all

# Controller only (no GC, no peer convergence, no blob replication)
mnemosyne --config /etc/mnemosyne/config.yaml serve

# Worker only (pair with a separately running serve process)
mnemosyne --config /etc/mnemosyne/config.yaml worker

# Minimal: built-in defaults, no config file
mnemosyne all

# Inspect the fully resolved configuration
mnemosyne config print

# Manage tokens (opens the database directly; no HTTP server needed)
mnemosyne token create --scope read
mnemosyne token list

# Enrol the sibling at the other site (over the API, with an admin token;
# the key is what `mnemosyne peers list` prints there)
mnemosyne peers add --name peer-b --site site-b --endpoint <host>:<peer-port> --public-key ed25519:<hex>
mnemosyne peers ping peer-b
```

## Two sites, one vault (ADR-0114)

A blob uploaded at one site is kept at the other once each site lists the other
as a sibling. Siblings are named by THIS node's id for the peer (`mnemosyne peers
list`), because peer ids are node-local:

```yaml
placement:
  siblings: ["<this node's id for the other site>"]
  interval: 5m   # how often to ask; "0" stops asking, answering continues
```

Every blob pinned here (an upload's own pin) is then offered to the sibling, and
this node asks the sibling, every `interval`, for the blobs it offers in return.
The destination asks and pulls (`POST /peer/v1/placements`), so a pair where only
one side can reach the other still converges in the direction it can. Both sites
must list each other: neither can make the other hold anything by itself, and a
node asks only the siblings it lists, so a device pin naming a peer that does not
list this node is never acted on there. Unlisting a sibling drops what this node
took from it at the next start; the bytes then go by GC's grace window.

`GET /api/v1/vault/blobs/{hash}/placement` reports where a blob is wanted and
held. `sites_durable` is the number of sites holding the bytes.

## Reclaiming failed vault writes (ADR-0096 amendment, #714)

A vault write uploads its blobs first and then pushes the drive change that
names them. If the push fails (a transport error, a refusal, a key rotation in
between), the uploads stay pinned with nothing naming them. Provisional upload
pins reclaim them:

```yaml
placement:
  provisional_upload_pins: true   # default false
```

With it on, an upload's pin to this node lasts 24 hours unless the writer
confirms it (`POST /api/v1/vault/blobs/confirm`) after its change is accepted.
An unconfirmed pin is then removed, and the blob goes the way of an unpinned
one: released, then reclaimed by GC after its grace window if nothing else
wants it. Confirmed pins, pins recorded while the flag was off, and every pin
from before this release are permanent.

**Leave it off until every client that writes to this vault sends confirm.**
heyarr's own `vault push` does from this release, and `/confirm` is served
whether or not the flag is on. A client that never confirms would see each of
its uploads released a day later. Turning the flag off again stops expiry as
well, so pins already provisional are kept, not reclaimed, until it is back on.

## systemd

The release archive includes `deploy/systemd/mnemosyne.service`. Copy it to
`/etc/systemd/system/`, place a config file at `/etc/mnemosyne/config.yaml`,
create the `mnemosyne` user and group, and enable:

```
useradd --system --home-dir /var/lib/mnemosyne --shell /usr/sbin/nologin mnemosyne
install -d -o mnemosyne -g mnemosyne -m 0700 /var/lib/mnemosyne
install -d -o root -g root -m 0755 /etc/mnemosyne
systemctl daemon-reload
systemctl enable --now mnemosyne
```

The unit writes only to `/var/lib/mnemosyne`. It holds no capabilities, no
supplementary groups, no filesystem access outside its state directory.

## Running alongside heyarr

Mnemosyne and heyarr are independent processes. They share no database, no
socket and no data directory by default. A node can run both, though most
deployments will run one or the other:

- A **personal node** (phone backup, drive sync, vault replication) runs
  Mnemosyne only. It is a small, quiet process with no media library.
- A **media node** (library, ingest, transcode, playback) runs heyarr only.
  heyarr serves no vault: the vault blob upload and placement routes, and the
  `vault` command, are Mnemosyne's alone, and heyarr refuses `vault.enabled`
  (#754). heyarr keeps the encrypted personal-state plane for its own media
  state (playlists, starred, history, reading position).
- A **combined node** runs both on different ports. A person's files go to
  Mnemosyne; the two-site copy of them is Mnemosyne's too (ADR-0114).

On the client side the rule is one app, one device: a phone running both the
heyarr app and the Mnemosyne app is two Voidbind devices, each paired, admitted
and enrolled (`POST /enrol`) on its own, because the two app sandboxes cannot
share a private key (ADR-0107 amendment, #765).

### What an enrolled app may write

An enrolled device authenticates at the read floor (ADR-0067). It writes
without a bearer token wherever it is a writing member (ADR-0128): on a space
whose current key it holds and whose membership admits its user, it may push
changes (with `?key_epoch=N`), and while it is such a member of any space it
may upload vault blobs, confirm its own user's upload pins and record
placement pins. `GET /spaces/{id}/own-devices` reports `member_write` for the
calling device; a node that predates ADR-0128 omits it, and there an app still
needs a write token (`mnemosyne token create <name> --scopes write`). Creating a
space, snapshots, rotation, compaction, membership and unpinning keep the
scopes they had.

A Device presentation is valid for the window its proof names, at most ten
minutes. A 401 after an app idles past it means present a fresh proof, not
enrol again.

## Moving a vault from heyarr to Mnemosyne

A vault that heyarr held before #754 does not move by copying a database. Its
space is wrapped to the devices that wrote it, which are often older devices
or ones about to be retired. The safe path re-seeds a fresh space wrapped to
the device that will sync it, re-uploads the files, and only then retires the
old space. Nothing is re-encrypted in place, and the old space stays readable
until the new one is verified.

1. **Bring Mnemosyne up and pin the user.** Run it as in [Running](#running),
   at every site that will hold the vault. Pin the owner's user identity on
   each one: pins are per controller, and the personal profile mounts no
   user-pinning route.

   ```
   mnemosyne admin user pin <name> <ed25519:user-key> --recovery-key <x25519:recovery-key>
   ```

   For two sites, enrol each as the other's sibling
   ([Two sites, one vault](#two-sites-one-vault-adr-0114)).
2. **Enrol the syncing device.** Pair it into the owner's identity
   (`void-which-binds pair-join`, approved from an existing member device),
   then enrol it at each Mnemosyne node and authorise it for write:

   ```
   mnemosyne device enrol --peer https://<node>    # on the device; no admin token
   mnemosyne admin management grant <ed25519:device-key> --reason "vault sync"   # on the node
   ```

   A device whose keys are in sealed-file custody can't run an unattended
   daemon. Pair a separate software service device for the daemon instead
   (ADR-0021 allows software keys for unattended service devices). Don't try
   to wrap the new space to the old device's key with
   `space create --self=false --recipient <old key>`: enrol-before-wrap refuses
   a recipient that isn't an enrolled device (ADR-0049).
3. **Re-seed a fresh space.** `space create` authenticates with a bearer token,
   not the device credential, so mint a short-lived write token on the node,
   then create the space from the enrolled device against the node's address:

   ```
   mnemosyne token create vault-reseed --scopes write --expires 1d   # on the node
   HEYARR_TOKEN=<token> mnemosyne space create --addr https://<node> \
     --kind personal --recipient <x25519:recovery-key>              # on the device
   ```

   The device key wraps the new space key (`--self`), so run this where the
   device directory is.

   Name the user's recovery key (the one pinned in step 1) explicitly. `--recovery`
   wraps for it only when this machine holds the user identity, and a freshly
   paired sync or service device usually holds just its device key. Without the
   recovery wrap, losing that device's key loses the vault. A pinned recovery key
   passes enrol-before-wrap. Alternatively, run `space create` on a machine that
   holds the user identity and add the sync device as a `--recipient`.

   Point the sync client at the new space with a **new** local index, so it
   re-uploads every file instead of trusting the old index's view of what the
   server holds. Let the full upload finish.
4. **Verify before retiring anything.**
   - `mnemosyne vault ls <space-id>` lists every file.
   - A spot `mnemosyne vault pull` comes back byte-identical.
   - With two sites, every blob reports `sites_durable: 2` on
     `GET /api/v1/vault/blobs/{hash}/placement`.
5. **Stop the old writer, then switch heyarr's vault off.** Disable the sync
   daemon that wrote the old space. Then run heyarr with `vault.enabled: false`,
   the default since #754, at every site. Its vault routes then answer 404, and
   any client still pointing at heyarr fails loudly instead of writing to the
   old space.
6. **Keep the old space for a grace period, then purge it.** The old space's
   changes and blobs stay in heyarr's database and CAS, unreachable but intact,
   so a missed file can still be recovered with the old devices' keys. Removing
   the space alone does **not** free its bytes. Every vault upload recorded a
   placement pin (blob, peer) with no link to its space, and GC counts a pin as
   a live reference (ADR-0096). The purge must therefore also unpin each blob the
   old space referenced (`DELETE /api/v1/vault/placements` with
   `{"blob_hash", "peer_id"}`) before GC can reclaim it after its grace window
   (ADR-0018). That route is part of the vault surface, so after step 5 it is
   reached by running Mnemosyne over the old database, not heyarr. **Stop heyarr
   first** and restart it only after that Mnemosyne process exits: two
   controllers on one SQLite file break the single-writer rule (Invariant 5,
   ADR-0003), whatever routes either one mounts. Nothing yet
   lists a space's blob hashes and there is no `space delete` command, so the
   purge is an operator step, tracked on #754.

Once the new space holds everything, rotating it to revoke a retired device
works for every kind of space (#698, #706). A remaining device reads the
pre-rotation files through the key history.

## Phase plan

This document tracks Phase 1 (ADR-0107). Future phases are tracked in the epic
and the architecture notes; they are not committed here until the spec is
settled.

- **Phase 1 tail (#754):** heyarr sheds the vault: no vault blob upload, no
  placement routes and no `heyarr vault` command on the media profile, and
  `vault.enabled` is refused there. The vault acceptance scenes run Mnemosyne.
- **Phase 1 (merged):** Second binary, personal profile, vault.enabled flag,
  goreleaser packaging, profile-routing tests. Personal-state plane, vault
  upload/pins, blob reads, enrolment, backup and encrypted-state replication
  are live.
- **Phase 1b (this PR):** `mnemosyne worker` and `mnemosyne all` subcommands;
  reconciliation sweep (GC + pin-driven peer convergence via
  `PlanPeerConvergence`); cross-site blob replication via `replicate_blob`;
  chunk-manifest generation via `chunk_blob`. The systemd unit now defaults to
  `mnemosyne all`.
- **Phase 2 (in progress):** ADR-0108 shared-space membership —
  `space_members` record, `GET/POST /api/v1/spaces/{id}/members` and
  `DELETE /api/v1/spaces/{id}/members/{member}`, the membership gate on
  enrol-before-wrap (`wrap_recipient_not_member`), and
  `mnemosyne space members list|add|remove` (shipped). Still open: the
  membership record replicating with the space (ADR-0101 path), the
  two-device acceptance scene. (Member removal now completes with a rotation on
  every kind of space, #706.) Also planned: Mnemosyne-specific Docker image;
  CI acceptance for the personal profile; `mnemosyne fsck` reports vault
  completeness.
- **Phase 3:** Operator guide for a combined personal+media node; peer pairing
  between a Mnemosyne node and a heyarr node. **Album CRDT (merged, #756):** the
  first Mnemosyne-only kind — `internal/personalstate/crdt/album.go` — an
  ordered, deduplicated collection of vault photos inside a space (create, title,
  caption, cover, add / remove / move item, delete), each item a `PhotoManifest`
  (sealed manifest id, thumbnail and sidecar blob ids, plaintext BLAKE3,
  dimensions, capture time). Parity vectors for the Kotlin client are minted into
  `internal/personalstate/crdt/testdata/vectors/album.json`. The server is
  unchanged: it stores opaque changes and snapshots keyed by space and never
  learns the kind (Invariant 6).
