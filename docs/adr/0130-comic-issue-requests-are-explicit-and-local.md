# ADR-0130: Comic issue requests are explicit and local

A comic issue cannot be identified by a general book title alone. Callers may
explicitly request an ASCII series, positive issue number and that issue's
publication year. This assertion creates a `comic-issue:` Work distinct from
ordinary books; numbered book titles and historical Works are never inferred or
silently migrated. A title must spell the series and issue, and its year must
match the asserted publication year. The typed identity is immutable.

A search candidate must name the complete series followed by the issue and the
same publication year. Competing issue numbers, conflicting years, unsupported
Unicode and ambiguous packs are rejected. Before ingest, exactly one comic
archive filename in the transfer must satisfy the same gate. Its hash is
recorded as filename-match evidence: reconciliation, publication listing and
playback planning must only expose the current matching blob. This is a filename
assertion, not inspection of a comic's pages or proof of copyright, edition,
volume or publisher. Mislabeled archives and reprints with ambiguous years can
still be wrong; a later stronger identity system must supersede this evidence.

Until peers negotiate support for this identity, typed comic issue acquisition
and hold operations stay local. Existing untyped issue wants remain unchanged,
including their historical risks; an operator must audit and replace them rather
than enable a broad indexer assuming these new guards protect old requests.
Missing year, files with unnumbered names, ranges, and non-ASCII text fail
closed. The stricter rules can exclude legitimate releases. A future typed
catalog identity with stable provider IDs and readable archive metadata could
make those cases safe and carry evidence between peers.
