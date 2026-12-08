# Deployment

Heyarr ships as a single static binary, a hardened systemd unit, and a
distroless container image. Pick one; they install the same thing in the same
places.

**Platform support is asymmetric, and it is stated here so nobody discovers it
by deploying (#204).** Linux is the supported deployment target — the hardened
`systemd` unit is where the confinement §74 expects actually lives. macOS is a
first-class **build and test** target (the release binary, the CI matrix and the
storage fabric all cover `darwin/arm64`) but a **second-class deployment**
target: it gets a supervised `launchd` unit and nothing below it. A site that
needs the containment the systemd unit provides should be a Linux peer.

- **[`reference-linux-host.md`](reference-linux-host.md)** — the reference
  deployment, measured on a real host rather than assumed: filesystem layout,
  the service account/group/ACL model from §74, the recorded
  `systemd-analyze security` score, and what the absence of block cloning on
  that machine actually costs.
- **[`../../deploy/systemd/heyarr.service`](../../deploy/systemd/heyarr.service)** —
  the unit. Read its comments before changing it; two of the directives that
  look missing are absent on purpose.
- **[`../../deploy/docker/Dockerfile`](../../deploy/docker/Dockerfile)** — the
  image. No shell, no package manager, runs as uid 65532.
- **[`macos-launchd.md`](macos-launchd.md)** and
  **[`../../deploy/launchd/one.rarebit.heyarr.plist`](../../deploy/launchd/one.rarebit.heyarr.plist)** —
  a supervised macOS peer. Read the doc first: it is deliberately weaker than the
  systemd unit and says exactly where, so no one deploys a Mac expecting parity
  (#204).
- **[`toolchain.md`](toolchain.md)** — FFmpeg and ffprobe: optional, pinned by
  digest, and what a node without them can still do (ADR-0023).
- **[`schema-adoption-rehearsal.md`](schema-adoption-rehearsal.md)** — rehearse
  adopting a Mnemosyne database copy into the fabric and personal schema chains
  before it happens for real (ADR-0131).

## Two invariants worth knowing before you start

**Heyarr expects OS-level containment as well as application-level
capabilities** (§74). Do not run it as root, and do not give it write access to
a library it is only meant to read. The unit does both for you; a hand install
has to do it deliberately.

**It refuses to serve the library unauthenticated on a routable address**
(ADR-0011). This is a refusal to start, not a warning, and it holds inside the
container too — a published port with `http.auth.enabled=false` will not run.
If a deployment appears to hang at startup, read the first error line: it is
usually this, and it is telling you something true.

## Verifying

`scripts/acceptance.sh` — `make demo` — is how you verify a build, including on
the host you just deployed to. See the README's *Verifying a build*, and
`reference-linux-host.md` for running it against a packaged binary on a machine
with no Go toolchain.
