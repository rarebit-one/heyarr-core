package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/google/uuid"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
)

// SelfPeerSource answers this node's peer id, creating the peer row on first
// use (ADR-0010). It is the one implementation: the media catalog's SelfPeer
// delegates to it, and a ledger built without the catalog (#975) is handed one
// as its Options.SelfPeer, so the first upload on a fresh database finds the
// self row rather than an unknown peer.
//
// The peer model exists from Milestone 1 with exactly one peer (ADR-0010), so
// that Milestone 4 is a protocol addition rather than a schema migration plus a
// rewrite of every read-path query. The unique index on is_self is what makes
// creating the row safe to race: a loser re-reads rather than creating a second
// self. The id is cached once read.
type SelfPeerSource struct {
	db     *sqlite.DB
	events *events.Log
	clock  Clock
	name   string
	site   string
	log    *slog.Logger

	mu     sync.Mutex
	cached string
}

// SelfPeerOptions configures a SelfPeerSource. DB, Events and Name are
// required; Name and Site describe this node, and are used only when the self
// peer row does not exist yet.
type SelfPeerOptions struct {
	DB     *sqlite.DB
	Events *events.Log
	Name   string
	Site   string
	// Clock defaults to the system clock.
	Clock Clock
	// Logger defaults to discarding.
	Logger *slog.Logger
}

// NewSelfPeerSource returns a SelfPeerSource. It refuses a missing database,
// event log or peer name.
func NewSelfPeerSource(o SelfPeerOptions) (*SelfPeerSource, error) {
	if o.DB == nil || o.Events == nil || o.Name == "" {
		return nil, errors.New("corestore: a self peer source needs DB, Events and a peer name")
	}
	clock := o.Clock
	if clock == nil {
		clock = systemClock{}
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &SelfPeerSource{db: o.DB, events: o.Events, clock: clock, name: o.Name, site: o.Site, log: logger}, nil
}

// SelfPeer returns this node's peer id, creating the row on first use.
func (s *SelfPeerSource) SelfPeer(ctx context.Context) (string, error) {
	s.mu.Lock()
	cached := s.cached
	s.mu.Unlock()
	if cached != "" {
		return cached, nil
	}

	id, err := s.fromDB(ctx)
	if err != nil {
		return "", err
	}
	if id == "" {
		if id, err = s.create(ctx); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	s.cached = id
	s.mu.Unlock()
	return id, nil
}

func (s *SelfPeerSource) fromDB(ctx context.Context) (string, error) {
	var id string
	err := s.db.Reader().QueryRowContext(ctx, `SELECT id FROM peers WHERE is_self = 1`).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("catalog: reading the self peer: %w", err)
	}
	return id, nil
}

func (s *SelfPeerSource) create(ctx context.Context) (string, error) {
	id := uuid.Must(uuid.NewV7()).String()
	now := s.clock.Now()

	var ev events.Event
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		// enrolled_at is deliberately NOT written here, even though 00020 adds
		// it. This statement runs in the worker and the peer as well as the
		// controller, and those roles start against the LOWEST schema they can
		// work at rather than the newest — so a column from the newest
		// migration is a column that may not exist yet when this runs. Readers
		// treat a NULL enrolled_at as created_at, which for the self peer is
		// the same instant: the row appearing IS when this node joined.
		res, err := tx.ExecContext(ctx, `
			INSERT INTO peers (id, name, site, mode, is_self, created_at)
			VALUES (?, ?, ?, 'full', 1, ?)
			ON CONFLICT (name) DO NOTHING`,
			id, s.name, s.site, now.Format(timestampFormat))
		if err != nil {
			return fmt.Errorf("catalog: registering this peer: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("catalog: registering this peer: %w", err)
		}
		if n == 0 {
			// A peer with this name already exists but is not marked self.
			// That is a configuration mistake worth naming rather than
			// silently adopting.
			return fmt.Errorf("catalog: a peer named %q already exists and is not this node — "+
				"peer.name must be unique within an instance", s.name)
		}
		// The same payload shape peer enrolment emits (M4-04). This is the
		// self peer, but a subscriber asking "what peers does this system know
		// about" watches one type and must not have to parse two shapes of it
		// depending on which code path wrote the row. public_key is empty
		// here by construction: the row exists before the keypair does, which
		// is why peer.identity_established is a separate transition.
		ev, err = s.events.EmitTx(ctx, tx, events.TypePeerRegistered, "peer", id,
			map[string]any{
				"transition": events.PeerTransitionEnrolled,
				"peer_id":    id,
				"name":       s.name,
				"site":       s.site,
				"mode":       "full",
				"endpoint":   "",
				"public_key": "",
				"is_self":    true,
			})
		return err
	})
	if err != nil {
		// Losing the race is ordinary: another role created the row first.
		if existing, readErr := s.fromDB(ctx); readErr == nil && existing != "" {
			return existing, nil
		}
		return "", err
	}
	s.events.Publish(ev)
	s.log.Info("registered this peer", "peer_id", id, "name", s.name, "site", s.site)
	return id, nil
}

// LedgerOptions configures OpenLedger: a Store whose self peer is a
// SelfPeerSource for Name and Site. DB, Events, Name and Media are required.
type LedgerOptions struct {
	DB     *sqlite.DB
	Events *events.Log
	// Name and Site describe this node, used only when its peer row does not
	// exist yet (ADR-0010).
	Name string
	Site string
	// Media is the ledger's media side: MediaTables on a database on the
	// legacy shared migration chain, NoMedia on Mnemosyne's own chains (#975).
	Media             Media
	Clock             Clock
	Logger            *slog.Logger
	LocalStore        LocalHolder
	PlacementSiblings []string
}

// OpenLedger is what every process that opens the ledger without the media
// catalog does (#959): a SelfPeerSource for this node, and a Store over it.
func OpenLedger(o LedgerOptions) (*Store, error) {
	self, err := NewSelfPeerSource(SelfPeerOptions{
		DB: o.DB, Events: o.Events, Name: o.Name, Site: o.Site, Clock: o.Clock, Logger: o.Logger,
	})
	if err != nil {
		return nil, err
	}
	return New(Options{
		DB: o.DB, Events: o.Events, SelfPeer: self.SelfPeer, Media: o.Media,
		Clock: o.Clock, Logger: o.Logger,
		LocalStore: o.LocalStore, PlacementSiblings: o.PlacementSiblings,
	})
}

// OpenSharedChainLedger opens the ledger for a database on the legacy shared
// migration chain (#975), heyarr's: its media tables exist and a media node
// uses them, so its Media is MediaTables. Production callers use
// OpenChainLedger with their schema set's media, which picks this for heyarr
// and NoMedia for Mnemosyne.
func OpenSharedChainLedger(db *sqlite.DB, eventLog *events.Log, name, site string, log *slog.Logger) (*Store, error) {
	return OpenChainLedger(db, eventLog, name, site, log, MediaTables{})
}

// OpenChainLedger opens the ledger with the media definition the database's
// schema calls for (#975): MediaTables on the legacy chain, whose media tables
// exist, and NoMedia on Mnemosyne's own chains, which build none. The caller
// takes media from its schema set (schemaset.Set.Media), so the choice is
// made in one place and follows the schema.
func OpenChainLedger(db *sqlite.DB, eventLog *events.Log, name, site string, log *slog.Logger, media Media) (*Store, error) {
	return OpenLedger(LedgerOptions{
		DB: db, Events: eventLog, Name: name, Site: site, Logger: log, Media: media,
	})
}
