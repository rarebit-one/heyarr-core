# ADR-0131: Schema ownership is split into chains, and an existing database is adopted by stamping

**Status:** Accepted
**Date:** 2026-12-08
**Refs:** [#975](https://github.com/rarebit-one/heyarr-core/issues/975), [#757](https://github.com/rarebit-one/heyarr-core/issues/757)
**Builds on:** [ADR-0107](0107-personal-media-is-a-second-service-that-mounts-only-the-personal-plane.md)

## Context

One legacy goose chain (`goose_db_version`, 77 migrations through 81) builds
every table for both binaries, so a Mnemosyne database carries the media
schema it never uses. Several legacy files mix ownership (`00002_core.sql`
creates principals, peers and blobs beside works and assets), so no subset of
them can be renamed into a personal chain.

## Decision

Tables are owned by three chains, each with its own version table, all in the
one SQLite file:

- **fabric** (`fabric_schema_version`): the storage ledger (blobs, replicas,
  chunks, durability, quarantine, inventory), peers and control backups,
  placement intent (`placement_pins`, `peer_placements`, `blob_releases`),
  identity and authentication (principals, tokens, leases, enrolment,
  management grants), the job queue and the event log;
- **personal** (`personal_schema_version`): the encrypted personal-state plane;
- **media**: everything else, still on the legacy chain.

The fabric and personal baselines are the **stored DDL** of the owned objects,
copied from a database the legacy chain brought to its head, in its creation
order. A fresh database built by fabric then personal therefore matches a
legacy one's owned schema byte for byte, and a golden test fails when an owned
table changes in one chain and not the other. While heyarr still runs the
legacy chain, a change to an owned table lands in both.

A legacy database is **adopted, never replayed**. Adoption requires the exact
legacy applied set and the legacy-head schema fingerprint. It creates the two
version tables and stamps the baselines in one transaction, with no other
DDL. `goose_db_version` and the media tables stay, inert.

Ownership questions settled on the way:

1. **The catalog op log** (`catalog_ops`, `work_tombstones`) is media. Every
   op is keyed by a media work, and applying a delete removes a `works` row.
2. **The peer catalog snapshot** (`peer_snapshots`, and the rows it reads) is
   media. It is the media catalogue, and nothing in this repo consumes it.
   Stage 2 first gives both routes a per-service seam, so Mnemosyne answers
   503: today a sibling's pushed catalog op would mutate a Mnemosyne database.
3. **Placement intent** is fabric. The shared ledger's GC and convergence read
   it on every database, and release intent must stay in the same transaction
   as pins and media-reference checks.
4. **Identity, tokens and leases** are fabric, because both controllers
   authenticate through them. The personal-state tables are personal. heyarr
   stays on the legacy chain for all of #975.
5. **`jobs`** is fabric. Job kinds are data: a worker claims only the types it
   registered, and adoption copies no rows.
6. **Legacy media rows** on an adopted database (seeded `quality_profiles`)
   are left inert. They are outside the owned fingerprint.

## Consequences

- Neither binary links the chains until Stage 2 switches Mnemosyne over, and
  heyarr's own split is a later decision. Until then, owned DDL is maintained
  in two chains.
- Rollback of an adoption is a snapshot restore and the previous binary,
  never a Down migration.

## Revisit when

- heyarr leaves the legacy chain. Its chain set (fabric and media, plus
  personal if its controller still mounts personal-state routes) is decided
  then.
- A database is refused adoption over media-table drift that is shown to be
  harmless. The strict whole-schema gate relaxes to the owned fingerprint only
  with that evidence.
