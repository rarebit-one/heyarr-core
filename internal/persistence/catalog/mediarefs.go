package catalog

import "github.com/rarebit-one/heyarr-core/internal/persistence/corestore"

// What "a media record references this blob" means, and the rest of the media
// side of release intent, GC and peer convergence, is defined once in the
// shared ledger: corestore.MediaTables, which answers from the media tables
// (assets, scanned library files, derived thumbnails) with neutral SQL (#959).
// The media catalog uses that same type, rather than a heyarr copy, so a
// Mnemosyne database still on the shared chain and a media node can never
// disagree about what keeps a blob.

// Media is corestore.MediaTables: heyarr's corestore.Media. catalog.New builds
// the ledger with it, so release intent and GC on a media node weigh assets,
// scanned library files and ready thumbnails.
type Media = corestore.MediaTables
