package trust_test

import (
	"log/slog"
	"net/http"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/rarebit-one/heyarr-core/internal/api/trust"
	"github.com/rarebit-one/heyarr-core/internal/deviceauth"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/peer/membership"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The route set each mount registers is the contract both services build on:
// heyarr's resource table and Mnemosyne's personal service mount these same
// functions (#954). The handlers' behaviour is driven over HTTP by the
// resource API's tests (internal/api/resources) and by the controller's
// profile tests, which run each profile's real wiring; this pins only what
// registers, and that an absent store leaves its routes out rather than
// mounted and broken.
func TestMountsRegisterTheTrustRoutes(t *testing.T) {
	db := testdb.Migrated(t)
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	queue, err := jobs.New(jobs.Options{Writer: db.Writer(), Reader: db.Reader(), Events: eventLog})
	if err != nil {
		t.Fatal(err)
	}
	members, err := membership.New(membership.Options{
		DB: db, Events: eventLog, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	identities, err := deviceauth.New(deviceauth.Options{Writer: db.Writer(), Reader: db.Reader(), Events: eventLog})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		opts trust.Options
		want []string
	}{
		{
			name: "every store",
			opts: trust.Options{DB: db, Jobs: queue, Membership: members, Identities: identities},
			want: []string{
				"DELETE /identities/devices/{key}",
				"DELETE /peers/{id}",
				"GET /peers",
				"GET /peers/{id}",
				"POST /peers",
				"POST /peers/{id}/reconcile",
			},
		},
		{
			// The list stays: it is what an operator copies this node's key
			// out of, and it reads the table rather than the store.
			name: "no stores",
			opts: trust.Options{DB: db, Jobs: queue},
			want: []string{"GET /peers"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, err := trust.New(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			r := chi.NewRouter()
			api.MountPeers(r)
			api.MountDeviceRevocation(r)
			var got []string
			if err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
				got = append(got, method+" "+route)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("routes = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewRequiresTheDatabaseAndQueue(t *testing.T) {
	db := testdb.Migrated(t)
	if _, err := trust.New(trust.Options{}); err == nil {
		t.Error("New with no database succeeded")
	}
	if _, err := trust.New(trust.Options{DB: db}); err == nil {
		t.Error("New with no job queue succeeded")
	}
}
