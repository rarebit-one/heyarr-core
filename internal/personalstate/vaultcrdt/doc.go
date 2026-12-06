// Package vaultcrdt is the client-side, plaintext merge logic for the CRDT kinds
// a vault space holds: the vault DRIVE, a path-keyed map whose heads and history
// are derived from an accumulated write set (drive.go, ADR-0095), and the photo
// ALBUM, Mnemosyne's ordered, deduplicated collection of vault photos on the
// drive's write-set lattice (album.go, ADR-0107/0108, #756). The `k` tags that
// let them share one space are in kind.go (ADR-0113).
//
// They are Mnemosyne's, so they live apart from personalstate/crdt (heyarr's
// playlist, starred, history and reading position), which lets the link guard
// hold that heyarr does not link them (#960). They follow that package's
// discipline — every merge a semilattice join, on plaintext, on the device only
// (Invariant 6) — and share its (At, Writer) total order ([crdt.PosKey]) and its
// composite snapshot ([crdt.Composite]). Their cross-language parity vectors
// stay with the other kinds' in personalstate/crdt/testdata/vectors, the one
// directory a non-Go port copies.
package vaultcrdt
