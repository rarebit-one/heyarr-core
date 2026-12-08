# Schema adoption rehearsal

Before any Mnemosyne database is adopted by the fabric and personal schema
chains ([ADR-0131](../adr/0131-schema-ownership-is-split-into-chains-and-adopted-by-stamping.md),
#975), the adoption is rehearsed on a **copy** of that database. The rehearsal
never opens the live file.

## Take the copy

Take a consistent, checkpointed snapshot of the database through your usual
backup path, so the main file stands on its own and there is no `-wal` beside
it (or the `-wal` is empty). The rehearsal refuses a snapshot with a non-empty
`-wal`, because the main file alone would be an older database.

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
  not be the snapshot's own directory. The working copy and
  `rehearsal-report.json` are written there.

The run copies the snapshot, reports the copy, adopts the copy, adopts it
again, and reports the result. Hashing and `integrity_check` read the whole
file, so a large database takes minutes.

## Read the report

The test passes only when all of these hold:

| Field | Pass |
|---|---|
| `source.untouched` | `true` |
| `before.legacy_applied` | `count` 77, `max` 81; `missing`, `extra` and `rolled_back` empty |
| `before.fingerprint_matches_legacy_head` | `true` (the strict adoption gate) |
| `before.owned_matches` | `true` |
| `before.integrity_check` / `foreign_key_violations` / `auto_vacuum` | `["ok"]` / `0` / `2` |
| `adoption.outcome` / `adoption.second` | `adopted` / `already adopted` |
| `after.legacy_unchanged` and an empty `after.unapplied` | `true` and `[]` |

`before.media_rows` and `before.jobs` are for information. They show whether
the legacy media tables hold rows, and which job types sit in the queue.

When adoption is refused, `adoption.error` says why. If the whole-schema
fingerprint differs but `owned_matches` is `true`, only media tables drifted.
That is evidence for relaxing the gate, not a reason to work around it.

The report holds counts, version numbers, job types and fingerprints, and
names the snapshot by its base name only. Remove the working copy once the
report has been recorded.
