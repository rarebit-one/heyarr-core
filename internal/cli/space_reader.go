package cli

import (
	"context"

	apiclient "github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
)

// SpaceReader is the device-side decrypt path behind heyarr's Personal MCP read
// tools (§73) and anything else that reads a space's CRDT on this device: it
// opens a space by unwrapping the space key with this device's key, decrypts
// the changes the controller holds, and merges them — all locally, so the
// controller only ever serves ciphertext.
type SpaceReader struct {
	ctx  context.Context
	c    *apiclient.Client
	cust client.Custody
}

// NewSpaceReader reads spaces through c, unwrapping with cust.
func NewSpaceReader(ctx context.Context, c *apiclient.Client, cust client.Custody) SpaceReader {
	return SpaceReader{ctx: ctx, c: c, cust: cust}
}

// Playlist opens the space, decrypts its changes and merges them into the
// playlist's ordered ids.
func (r SpaceReader) Playlist(spaceID string) ([]string, error) {
	mgr, err := openSpace(r.ctx, r.c, r.cust, spaceID)
	if err != nil {
		return nil, err
	}
	changes, err := r.c.Changes(r.ctx, spaceID)
	if err != nil {
		return nil, err
	}
	decoded, err := statesync.DecodeAll(mgr, changes)
	if err != nil {
		return nil, err
	}
	st := crdt.New()
	st.Apply(decoded...)
	return st.IDs(), nil
}

// Starred opens the space, decrypts its changes as star/unstar operations, and
// folds them into the add-wins OR-Set — all on this device (§46, §72).
func (r SpaceReader) Starred(spaceID string) ([]string, error) {
	changes, err := decodeSpaceChanges[crdt.StarChange](r, spaceID)
	if err != nil {
		return nil, err
	}
	s := crdt.NewStarSet()
	s.Apply(changes...)
	return s.StarredIDs(), nil
}

// PlayLog opens the space, decrypts its changes as play events, and folds them
// into the grow-only play log — all decrypted on this device (§46, §72).
func (r SpaceReader) PlayLog(spaceID string) (*crdt.PlayLog, error) {
	changes, err := decodeSpaceChanges[crdt.PlayChange](r, spaceID)
	if err != nil {
		return nil, err
	}
	log := crdt.NewPlayLog()
	log.Apply(changes...)
	return log, nil
}

// ReadingPositions opens the space, decrypts its writes as position updates,
// and folds them into the per-publication LWW register — all on this device
// (§45, §72).
func (r SpaceReader) ReadingPositions(spaceID string) (*crdt.ReadingPositions, error) {
	changes, err := decodeSpaceChanges[crdt.PositionChange](r, spaceID)
	if err != nil {
		return nil, err
	}
	positions := crdt.NewReadingPositions()
	positions.Apply(changes...)
	return positions, nil
}

// decodeSpaceChanges is the shared device-side decrypt path for a typed CRDT
// read: open the space by unwrapping its key with this device's key, fetch the
// opaque changes the controller holds, and decrypt+decode them into CRDT changes
// of type T ready to fold. The controller only ever serves ciphertext.
func decodeSpaceChanges[T any](r SpaceReader, spaceID string) ([]T, error) {
	mgr, err := openSpace(r.ctx, r.c, r.cust, spaceID)
	if err != nil {
		return nil, err
	}
	changes, err := r.c.Changes(r.ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return statesync.DecodeAllChanges[T](mgr, changes)
}
