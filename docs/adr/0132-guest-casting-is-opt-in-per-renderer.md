# 0132. Guest casting is opt-in per renderer

**Status** Proposed

## Why

The trusted-network guest lease already allows playback (§54, §68, ADR-0094).
A push to a shared screen can interrupt another viewer. Giving every guest
write access would also permit registration, network reports and library changes.

## Decision

Only operators choose screens. On a server already configured for trusted
guests, set the following list under the existing HTTP guest section. Copy
exact UDNs from `GET /api/v1/renderers`. The default is an empty list.

```yaml
http:
  guest:
    renderer_udns:
      - "uuid:example-screen"
```

A native guest with a current play lease can request REST playback of a
guest-visible asset on one of those screens. A guest cannot override codec
refusals. The renderer must positively report STOPPED or NO_MEDIA_PRESENT.
Check again after planning. Discovery reports still require a writer.

Serialize local REST and MCP commands per opted-in UDN. After successful
play, keep the direct source address and a digest of the issued track URL
in memory for at most six hours. Pause, resume, seek and stop require the
same source and a live playing or paused track with exactly that URI.
A restart forgets ownership. A TV unable to report TrackURI needs its own
remote. UPnP offers no atomic check-and-set against external controllers.

Source addresses have the same trust limits as the guest lease. Clients
behind one proxy or NAT can share an address. Only enable this on a trusted
LAN where that boundary makes sense. Use enrolled clients when device-level
identity is needed. Revisit if clients can present session-specific credentials.
