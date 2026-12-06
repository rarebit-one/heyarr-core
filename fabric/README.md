# fabric

`github.com/rarebit-one/heyarr-core/fabric` is the part of heyarr-core that
heyarr and Mnemosyne genuinely share, as its own Go module so that a second
repository can import it (#757, [ADR-0107](../docs/adr/0107-personal-media-is-a-second-service-that-mounts-only-the-personal-plane.md) Phase 4).

| Package | What it is |
|---|---|
| `storagefabric/cas` | the content-addressed blob store: bytes in, BLAKE3 digest out (spec §17, ADR-0006) |
| `storagefabric/chunking` | content-defined chunk boundaries, pure arithmetic over a byte stream (spec §15) |
| `storagefabric/manifests` | chunk manifests for a stored blob (spec §16) |
| `storagefabric/integrity` | scrub, quarantine and repair of stored blobs (ADR-0018) |
| `storagefabric/pieces` | fixed-size piece maps for swarm transfer (ADR-0042) |
| `peer/identity` | a peer's Ed25519 identity, a thin shim over void-which-binds-go (ADR-0012) |
| `peer/endpoint` | validating and normalising where a peer is reachable |
| `peer/mtls` | the peer transport: self-signed certificates, key pinning and nothing else (ADR-0012) |
| `peer/inventory` | what a peer holds, and its wire shape |
| `peer/catalog` | the catalog snapshot wire format (spec §52) |
| `peer/placementwire` | the two-site placement exchange's wire contract: ranges, digests, the question and the answer (ADR-0114) |
| `catalogop` | the signed editorial catalog op-log (ADR-0073): ops and their evaluation, not their storage |

## Rules

- **It depends on neither service.** Nothing here imports heyarr-core's
  `internal/` tree or Mnemosyne's code: the module graph would be circular, and
  a shared package that reached into one service would hand it to the other.
  `fabric/.golangci.yml` (depguard) and `scripts/fabric-guard.sh` enforce it.
- **heyarr-core builds against this tree, never a published version.** The root
  `go.mod` replaces this module with `./fabric`, so the fabric a heyarr release
  ships is the one in the same commit.
- **No replace directives here.** A replace is ignored when another module
  imports this one, so fabric would build in this repository and nowhere else.
- **It is AGPL-3.0, like the rest of the repository.** `LICENSE` and `COPYRIGHT`
  are the root's, byte for byte, because a module is published as its own
  directory.

What moves here next, and what is blocked, is tracked on #757.

```bash
cd fabric && go test -race ./...   # or `make test` from the root, which runs both modules
```
