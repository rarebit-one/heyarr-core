// Package placementsync is how a site learns which blobs a sibling site wants
// kept here too (ADR-0114, #662): the asking cycle and its client. The wire
// shape it asks in is the fabric's (fabric/peer/placementwire).
//
// # The destination asks
//
// A device pins a vault blob at the site it talks to. Replication is a
// destination pull (ADR-0030), so a pin naming ANOTHER site is a fact the other
// site has to learn before its own planner can do anything about it. This
// package carries that fact the same way the bytes travel: the destination B
// asks the source A, over A's peer surface, "which of what you hold do you want
// me to keep?", records the answer as its own desire, and pulls. A never calls
// B. Between one-way-reachable sites the question and the fetch therefore
// succeed or fail together, rather than one of them always running the wrong
// way (ADR-0038).
//
// # A hash range, replaced whole
//
// An exchange covers one range of the hash space, and B replaces everything A
// offered it inside that range with the answer. A withdrawn placement is simply
// absent from the next answer; a lost or repeated exchange changes nothing; no
// side keeps session state. B sends a digest of what it already took, and A
// answers "unchanged" when the digests match, so a converged pair costs one small
// request per range per cycle.
//
// # No peer ids on the wire
//
// Peer ids are node-local (ADR-0012): A's id for B is not B's. So the request
// names nobody. A knows who is asking from the certificate (ADR-0033), and B
// knows whom it asked.
//
// # The asker's claim rides along
//
// `held` is B's complete claim about its OWN disk in the range, on B's own
// connection. A folds it into its `replicas` as an inventory,
// and marks any of B's present replicas in the range it omits as missing, which
// is what lets A say a blob is durable at two sites and stop saying so when it
// is not.
package placementsync
