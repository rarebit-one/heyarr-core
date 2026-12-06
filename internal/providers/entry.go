package providers

import "github.com/rarebit-one/heyarr-core/internal/providerconfig"

// The configuration shape lives in internal/providerconfig so that
// internal/config can carry the `providers:` block without linking this
// package (#959). These aliases keep every name here unchanged.
type (
	// Entry is one configured provider (§59).
	Entry = providerconfig.Entry
	// CredentialEntry is the typed credential block (ADR-0031).
	CredentialEntry = providerconfig.CredentialEntry
	// ComicOnlyIndexer restricts a Prowlarr indexer to comic issues.
	ComicOnlyIndexer = providerconfig.ComicOnlyIndexer
	// PathMapping translates a download client's paths into Heyarr's.
	PathMapping = providerconfig.PathMapping
	// Offer is what a fake indexer answers with.
	Offer = providerconfig.Offer
	// OfferedCandidate is one candidate a fake indexer offers.
	OfferedCandidate = providerconfig.OfferedCandidate
)
