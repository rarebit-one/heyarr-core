package mediasvc

// fanoutanswers.go is the sibling's end of an origin asking what it did with an
// acquire op the origin published (ADR-0119 #924 amendment): the answer on this
// node's peer surface. The origin's reader is heyarr's (fanoutpeek.go). A read
// for display; nothing is written and nothing decides anything from it.
//
// It is heyarr's: an acquire op is media fan-out, and the answer reads the
// wants it reached. The profile-neutral core asks the service for it
// (service.Service.PeerFanOut); Mnemosyne has none, and its peer route answers
// 503 (#959, #757).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
)

// fanOutAnswers adapts the catalog to peerapi.FanOutSource: this node's
// outcomes for the acquire ops one sibling signed, with the state of the want
// each reached.
type fanOutAnswers struct {
	cat  *catalog.Catalog
	site string
}

func (f fanOutAnswers) FanOutFrom(ctx context.Context, signer, opHash string, limit int) (peerapi.FanOutAnswer, error) {
	entries, err := f.cat.ListFanOut(ctx, catalog.FanOutQuery{Signer: signer, OpHash: opHash, Limit: limit})
	if err != nil {
		return peerapi.FanOutAnswer{}, err
	}
	out := peerapi.FanOutAnswer{Site: f.site, Applications: make([]peerapi.FanOutApplication, 0, len(entries))}
	for _, e := range entries {
		a := peerapi.FanOutApplication{
			OpHash: e.OpHash, Outcome: string(e.Outcome), Detail: e.Detail,
			AppliedAt: e.AppliedAt.UTC().Format(time.RFC3339), ReportedUnsourced: e.Reported,
		}
		if e.DesiredItemID != "" {
			rec, err := f.cat.Acquisition(ctx, e.DesiredItemID)
			switch {
			case errors.Is(err, catalog.ErrNoAcquisition):
			case err != nil:
				return peerapi.FanOutAnswer{}, fmt.Errorf("controller: reading the want behind %s: %w", e.OpHash, err)
			default:
				a.State = rec.State.Name()
			}
		}
		out.Applications = append(out.Applications, a)
	}
	return out, nil
}
