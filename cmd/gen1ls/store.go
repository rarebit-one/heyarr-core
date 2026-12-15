package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
)

// store reads a frozen heyarr.db. It never writes: the connection is opened
// read-only and query-only, and the schema it expects is probed rather than
// migrated, because the frozen file may predate later migrations (the key-epoch
// column and key-history table arrived with migration 00057).
type store struct {
	db         *sql.DB
	hasEpoch   bool // wrapped_keys.epoch (00057)
	hasHistory bool // space_key_history (00057)
	hasSnaps   bool // encrypted_snapshots (00039)
}

// readOnlyDSN builds the SQLite URI for path. A database with a non-empty WAL
// beside it is opened mode=ro so SQLite replays the WAL (that needs a writable
// directory for the -shm, so copy the db, -wal and -shm out of a read-only
// snapshot first). Only a WAL that does not exist, or is empty, adds
// immutable=1, which reads straight off read-only media and creates no side
// files. Any other error checking for it (permission, a symlink loop, I/O) is
// returned: guessing "no WAL" there would silently skip committed changes.
func readOnlyDSN(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err != nil {
		return "", err
	}
	q := "mode=ro&_pragma=query_only(1)"
	fi, err := os.Stat(abs + "-wal")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		q += "&immutable=1"
	case err != nil:
		return "", fmt.Errorf("checking for a WAL beside the database: %w", err)
	case fi.Size() == 0:
		q += "&immutable=1"
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: q}
	return u.String(), nil
}

func openStore(ctx context.Context, path string) (*store, error) {
	dsn, err := readOnlyDSN(path)
	if err != nil {
		return nil, fmt.Errorf("gen1ls: database %s: %w", path, err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("gen1ls: opening %s read-only (a WAL on read-only media needs the db, -wal and -shm copied to a private directory first): %w", path, err)
	}
	s := &store{db: db}
	for _, t := range []string{"encrypted_spaces", "wrapped_keys", "encrypted_changes"} {
		ok, err := s.tableExists(ctx, t)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		if !ok {
			_ = db.Close()
			return nil, fmt.Errorf("gen1ls: %s has no %s table; is it a heyarr state database?", path, t)
		}
	}
	if s.hasHistory, err = s.tableExists(ctx, "space_key_history"); err != nil {
		return nil, err
	}
	if s.hasSnaps, err = s.tableExists(ctx, "encrypted_snapshots"); err != nil {
		return nil, err
	}
	if s.hasEpoch, err = s.columnExists(ctx, "wrapped_keys", "epoch"); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) tableExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n)
	return n > 0, err
}

func (s *store) columnExists(ctx context.Context, table, column string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	return n > 0, err
}

// recipientInfo is one wrapped copy of a space key: who it is for and which key
// epoch it seals. The recipient is a public "x25519:<hex>" id.
type recipientInfo struct {
	Recipient string `json:"recipient"`
	Epoch     int    `json:"epoch"`
}

// spaceInfo is what the peer knew about a space without any key: its kind, how
// many changes and snapshots it holds, its key epoch, and who can open it.
type spaceInfo struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	Changes    int             `json:"changes"`
	Snapshots  int             `json:"snapshots"`
	KeyEpoch   int             `json:"key_epoch"`
	Recipients []recipientInfo `json:"recipients"`
}

func (s *store) spaces(ctx context.Context) ([]spaceInfo, error) {
	out, err := s.spaceRows(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out {
		id := out[i].ID
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM encrypted_changes WHERE space_id = ?`, id).Scan(&out[i].Changes); err != nil {
			return nil, err
		}
		if out[i].Snapshots, err = s.snapshotCount(ctx, id); err != nil {
			return nil, err
		}
		if out[i].KeyEpoch, err = s.keyEpoch(ctx, id); err != nil {
			return nil, err
		}
		if out[i].Recipients, err = s.recipients(ctx, id); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *store) spaceRows(ctx context.Context) ([]spaceInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind FROM encrypted_spaces ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []spaceInfo
	for rows.Next() {
		var si spaceInfo
		if err := rows.Scan(&si.ID, &si.Kind); err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

func (s *store) snapshotCount(ctx context.Context, spaceID string) (int, error) {
	if !s.hasSnaps {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM encrypted_snapshots WHERE space_id = ?`, spaceID).Scan(&n)
	return n, err
}

// keyEpoch is the space's current epoch, derived as the schema defines it:
// MAX(epoch) of its history rows, 0 when it has none (00057).
func (s *store) keyEpoch(ctx context.Context, spaceID string) (int, error) {
	if !s.hasHistory {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(epoch), 0) FROM space_key_history WHERE space_id = ?`, spaceID).Scan(&n)
	return n, err
}

func (s *store) recipients(ctx context.Context, spaceID string) ([]recipientInfo, error) {
	q := `SELECT recipient, epoch FROM wrapped_keys WHERE space_id = ? ORDER BY recipient`
	if !s.hasEpoch {
		q = `SELECT recipient, 0 FROM wrapped_keys WHERE space_id = ? ORDER BY recipient`
	}
	rows, err := s.db.QueryContext(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []recipientInfo{}
	for rows.Next() {
		var r recipientInfo
		if err := rows.Scan(&r.Recipient, &r.Epoch); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// wrappedFor returns the space key copy sealed for recipient, and its epoch.
func (s *store) wrappedFor(ctx context.Context, spaceID, recipient string) (wrapped []byte, epoch int, found bool, err error) {
	q := `SELECT wrapped, epoch FROM wrapped_keys WHERE space_id = ? AND recipient = ?`
	if !s.hasEpoch {
		q = `SELECT wrapped, 0 FROM wrapped_keys WHERE space_id = ? AND recipient = ?`
	}
	err = s.db.QueryRowContext(ctx, q, spaceID, recipient).Scan(&wrapped, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	return wrapped, epoch, true, nil
}

// history returns the space's key chain up to and including epoch, as
// spaceopen.History does from the API.
func (s *store) history(ctx context.Context, spaceID string, epoch int) ([]client.HistoryEntry, error) {
	if epoch == 0 || !s.hasHistory {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT epoch, sealed_prev FROM space_key_history WHERE space_id = ? AND epoch <= ? ORDER BY epoch`, spaceID, epoch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []client.HistoryEntry
	for rows.Next() {
		var h client.HistoryEntry
		if err := rows.Scan(&h.Epoch, &h.SealedPrev); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// changes returns every encrypted change the peer held for the space. Order
// does not matter to the drive CRDT; it is fixed only so runs are reproducible.
func (s *store) changes(ctx context.Context, spaceID string) ([]protocol.EncryptedChange, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT change_id, parents, ciphertext FROM encrypted_changes WHERE space_id = ? ORDER BY created_at, change_id`, spaceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []protocol.EncryptedChange
	for rows.Next() {
		var (
			ec      protocol.EncryptedChange
			parents string
		)
		if err := rows.Scan(&ec.ChangeID, &parents, &ec.Ciphertext); err != nil {
			return nil, err
		}
		ec.SpaceID = spaceID
		for _, p := range strings.Split(parents, ",") {
			if p != "" {
				ec.Parents = append(ec.Parents, p)
			}
		}
		out = append(out, ec)
	}
	return out, rows.Err()
}
