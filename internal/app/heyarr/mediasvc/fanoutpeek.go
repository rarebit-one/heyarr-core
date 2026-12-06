package mediasvc

// fanoutpeek.go is the origin's end of asking its siblings what they did with
// an acquire op it published (ADR-0119 #924 amendment): the reader behind
// acquisition status. The sibling's answer is on the peer surface, in the
// controller core (fanoutanswers.go). A read for display at both ends; nothing
// is written and nothing decides anything from it.

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/rarebit-one/heyarr-core/internal/api/resources"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/peer/mtls"
	"github.com/rarebit-one/heyarr-core/internal/peer/siblingfanout"
)

// fanOutTargets lists the siblings an origin asks: the peers it converges its
// catalog op-log with, which are the ones its acquire ops reach.
func fanOutTargets(members *membership.Store) siblingfanout.Targets {
	return func(ctx context.Context) ([]siblingfanout.Target, error) {
		ms, err := members.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("controller: listing peers for fan-out outcomes: %w", err)
		}
		var out []siblingfanout.Target
		for _, m := range ms {
			if m.IsSelf || !syncsCatalogOps(m.Mode) {
				continue
			}
			out = append(out, siblingfanout.Target{
				Peer:     mtls.Peer{PeerID: m.PeerID, Name: m.Name, PublicKey: m.PublicKey},
				Endpoint: m.Endpoint,
			})
		}
		return out, nil
	}
}

// siblingFanOut adapts siblingfanout.Reader to resources.SiblingFanOut.
type siblingFanOut struct{ r *siblingfanout.Reader }

func newSiblingFanOut(material *mtls.Material, members *membership.Store, log *slog.Logger) siblingFanOut {
	return siblingFanOut{r: siblingfanout.NewReader(siblingfanout.Options{
		Fetch:   siblingfanout.NewClient(material, log),
		Targets: fanOutTargets(members),
		Logger:  log,
	})}
}

func (s siblingFanOut) Outcomes(ctx context.Context, opHash string) ([]resources.SiblingOutcome, error) {
	got, err := s.r.Outcomes(ctx, opHash)
	if err != nil {
		return nil, err
	}
	out := make([]resources.SiblingOutcome, 0, len(got))
	for _, o := range got {
		out = append(out, resources.SiblingOutcome{
			PeerID: o.PeerID, Name: o.Name, Site: o.Site, Reachable: o.Reachable,
			Outcome: o.Outcome, Detail: o.Detail, AppliedAt: o.AppliedAt, State: o.State,
			ReportedUnsourced: o.ReportedUnsourced, AskedAt: o.AskedAt,
		})
	}
	return out, nil
}
