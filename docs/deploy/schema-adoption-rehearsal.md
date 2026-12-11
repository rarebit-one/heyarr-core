# Schema adoption rehearsal

Before any Mnemosyne database is adopted by the fabric and personal schema
chains ([ADR-0131](../adr/0131-schema-ownership-is-split-into-chains-and-adopted-by-stamping.md),
#975), the adoption is rehearsed on a **copy** of that database. The rehearsal
never opens the live file.

## Take the copy

Take a consistent, checkpointed snapshot of the database through your usual
backup path, so the main file stands on its own: no `-wal` or `-journal` beside
it, or only empty ones. The rehearsal refuses a snapshot with a non-empty
`-wal` or `-journal`, because the main file alone would be an older database
(the WAL holds newer pages) or a torn one (a hot rollback journal holds the
pages to restore).

## Run it

You need a checkout of this repository at the release under test, and Go. The
rehearsal compiles only the baseline package and its dependencies, so a small
machine copes. One core is enough:

```sh
GOMAXPROCS=1 go test -tags rehearsal -count=1 -timeout 2h -v \
    ./internal/persistence/sqlite/baseline/rehearsal \
    -args -db=/path/to/snapshot.db -work=/path/to/empty-dir
```

- `-db` is the snapshot. It is read only: the report shows its sha256 before
  and after.
- `-work` is an empty directory on a disk with room for one more copy. It must
  not be the snapshot's own directory, even through a symlink. The working
  copy and `rehearsal-report.json` are written there. The run refuses a `-work`
  that already holds a file of the snapshot's name, a `-wal`, `-shm` or
  `-journal` of that name (SQLite would replay it into the copy), or a
  `rehearsal-report.json`. To rerun, empty the directory or use a new one.

The report is written whenever the rehearsal ran, whether it passed or not. A
run refused before it started writes nothing, and the test fails with the
reason.

The run copies the snapshot, reports the copy, adopts the copy, adopts it
again, and reports the result. Hashing and `integrity_check` read the whole
file, so a large database takes minutes.

## Read the report

The test passes only when all of these hold:

| Field | Pass |
|---|---|
| `source.untouched` | `true` |
| `source.copy_matches` | `true` (the working copy is the snapshot's exact bytes) |
| `before.legacy_applied` | `count` 77, `max` 81; `missing`, `extra` and `rolled_back` empty |
| `before.fingerprint_matches_legacy_head` | `true` (the strict adoption gate) |
| `before.owned_matches` | `true` |
| `before.integrity_check` / `foreign_key_violations` / `auto_vacuum` | `["ok"]` / `0` / `2` |
| `adoption.outcome` / `adoption.second` | `adopted` / `already adopted` (a legacy copy must be adopted by this run) |
| `after.legacy_unchanged` and an empty `after.unapplied` | `true` and `[]` |
| `after.fenced` | `true` (the legacy table records the fence, so no legacy binary opens the database) |

`before.media_rows` and `before.jobs` are for information. They show whether
the legacy media tables hold rows, and which job types sit in the queue.

If one of those counts cannot be read, because a media column it uses has
drifted, it is listed in `before.unavailable` and the rehearsal carries on,
so the refusal and fingerprints are still reported.

When adoption is refused, `adoption.error` says why. If the whole-schema
fingerprint differs but `owned_matches` is `true`, only media tables drifted.
That is evidence for relaxing the gate, not a reason to work around it.

The report holds counts, version numbers, job types and fingerprints, and
names the snapshot by its base name only. Remove the working copy once the
report has been recorded.

## The cutover

The whole cutover below is rehearsed with real binaries by `make upgrade-drill`
(`scripts/upgrade-drill.sh`): two sites on the release in production
(`OLD_REF`, default v0.5.48) are moved one at a time to the release under test,
with the fence and the rollback exercised between them, and a legacy database
of production size adopted under a time budget. CI runs it on the pull requests
that can change an upgrade, and on demand.

From the release that moves Mnemosyne onto the chains, its controller adopts
the database on its first start: the same strict checks this rehearsal runs,
then the stamp and the fence, in one transaction. A database it cannot adopt
is refused and left as it was, and the controller does not start.

For each site, one at a time:

1. Stop Mnemosyne, and take a consistent snapshot of the live database, as a
   file-level copy or with the **previous** binary's backup. Keep it: it is the
   rollback. The new release's one-shot commands (`backup`, `token`, `admin`,
   `fsck`, ...) refuse a database its controller has not adopted yet, so they
   cannot adopt it by accident before the snapshot exists.
2. Rehearse that snapshot with a checkout at the release you are about to run.
   Go on only if the test passes, including `after.fenced`.
3. Start the new release. Its `GET /api/v1/system` reports the fabric chain's
   version as `schema_version` and both chains under `schema_chains`, with no
   unapplied migrations.

Rollback is restoring the step 1 snapshot and running the previous binary. An
earlier binary refuses an adopted database rather than writing to it: its
controller reports the schema as newer than itself, its worker waits for a
migration it finds unapplied and then stops, and its recovery refuses the
backup. Restoring the snapshot is what makes it start again.
