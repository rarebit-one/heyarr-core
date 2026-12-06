// Package worker executes leased jobs. Workers own computation (spec §9, §75).
//
// It holds what both binaries' workers run on: the job runtime (Registry,
// Runtime, leases and drain), the schema wait, and the fabric handlers —
// gc_blobs and verify_blob, reconcile_peer, replicate_blob and chunk_blob —
// together with Mnemosyne's PersonalWorker, which registers only those. heyarr's
// worker, with the media handlers on top, is internal/app/heyarr/mediaworker
// (ADR-0107, #757); nothing here imports it, so cmd/mnemosyne links none of it.
package worker
