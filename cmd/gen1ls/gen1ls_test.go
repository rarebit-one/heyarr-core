package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/encryption"
	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/spaces"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/statesync"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/vaultframe"
)

var testNow = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// fixture is a frozen gen1 vault built the way a gen1 client wrote one: a
// personal space wrapped for one device, sealed files in a CAS, and encrypted
// drive changes in a heyarr.db with the real migrated schema.
type fixture struct {
	t       *testing.T
	dir     string
	dbPath  string
	casRoot string
	db      *sql.DB
	sdb     *sqlite.DB
	mgr     *client.Manager
	cust    client.Custody
	space   string
	heads   []string
	seq     int
	plain   map[string][]byte // path -> plaintext, for the hash test
	blobs   map[string]string // path -> manifest blob
	content map[string]string // path -> content blob
	closeDB func()

	rotateRecipient client.Recipient
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{
		t: t, dir: dir, dbPath: filepath.Join(dir, "heyarr.db"), casRoot: filepath.Join(dir, "cas"),
		plain: map[string][]byte{}, blobs: map[string]string{}, content: map[string]string{},
	}
	ctx := context.Background()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: f.dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	f.db = db.Writer()
	f.sdb = db
	f.closeDB = func() { _ = db.Close() }
	t.Cleanup(f.closeDB)

	priv, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r, err := client.ParseRecipient(encryption.FormatPublicKey(priv.PublicKey().Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	f.cust = client.NewKeyUnwrapper(priv)
	f.mgr = client.New()
	sp, wrapped, err := f.mgr.Create(spaces.KindPersonal, testNow, []client.Recipient{r})
	if err != nil {
		t.Fatal(err)
	}
	f.space = sp.ID
	f.exec(`INSERT INTO encrypted_spaces (id, kind, created_at) VALUES (?, ?, ?)`, sp.ID, string(sp.Kind), testNow.Format(time.RFC3339))
	for _, w := range wrapped {
		f.exec(`INSERT INTO wrapped_keys (id, space_id, recipient, wrapped, created_at, epoch) VALUES (?, ?, ?, ?, ?, 0)`,
			"wk-"+w.Recipient[len(w.Recipient)-8:], sp.ID, w.Recipient, w.Wrapped, testNow.Format(time.RFC3339))
	}
	f.rotateRecipient = r
	return f
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fixture) putBlob(b []byte) string {
	f.t.Helper()
	h := hashing.New()
	_, _ = h.Write(b)
	id := h.Sum().String()
	p, err := casPath(f.casRoot, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// seal seals plaintext as a gen1 client did: frames into a content blob, the
// manifest into its own blob. It returns the manifest blob id.
func (f *fixture) seal(path string, plaintext []byte) string {
	f.t.Helper()
	sk, ok := f.mgr.SpaceKey(f.space)
	if !ok {
		f.t.Fatal("space not open")
	}
	var buf bytes.Buffer
	m, err := vaultframe.Seal(sk, bytes.NewReader(plaintext), &buf)
	if err != nil {
		f.t.Fatal(err)
	}
	f.content[path] = f.putBlob(buf.Bytes())
	sealed, err := vaultframe.SealManifest(sk, m)
	if err != nil {
		f.t.Fatal(err)
	}
	id := f.putBlob(sealed)
	f.plain[path] = plaintext
	f.blobs[path] = id
	return id
}

// change encrypts v as the next change in the log, parented on the heads.
func (f *fixture) change(v any, extraParents ...string) {
	f.t.Helper()
	ec, err := statesync.EncodeChange(f.mgr, f.space, append(append([]string{}, f.heads...), extraParents...), v)
	if err != nil {
		f.t.Fatal(err)
	}
	f.seq++
	f.exec(`INSERT INTO encrypted_changes (change_id, space_id, parents, ciphertext, created_at, seq) VALUES (?, ?, ?, ?, ?, ?)`,
		ec.ChangeID, f.space, strings.Join(ec.Parents, ","), ec.Ciphertext,
		testNow.Add(time.Duration(f.seq)*time.Second).Format(time.RFC3339), f.seq)
	f.heads = []string{ec.ChangeID}
}

func (f *fixture) put(d *crdt.Drive, path string, plaintext []byte, meta crdt.DriveMeta) {
	f.t.Helper()
	id := f.seal(path, plaintext)
	c, err := d.PutMeta(path, id, int64(len(plaintext)), testNow.Unix(), meta)
	if err != nil {
		f.t.Fatal(err)
	}
	f.change(c)
}

// rotate moves the space to a fresh key epoch, as heyarr-core#706 does, so the
// changes before it are readable only through the key history.
func (f *fixture) rotate() {
	f.t.Helper()
	rot, err := f.mgr.Rotate(f.space, []client.Recipient{f.rotateRecipient})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO space_key_history (space_id, epoch, sealed_prev, created_at) VALUES (?, ?, ?, ?)`,
		f.space, rot.Epoch, rot.SealedPrev, testNow.Format(time.RFC3339))
	for _, w := range rot.Wrapped {
		f.exec(`UPDATE wrapped_keys SET wrapped = ?, epoch = ? WHERE space_id = ? AND recipient = ?`, w.Wrapped, rot.Epoch, f.space, w.Recipient)
	}
}

// freeze closes the writer so the database is checkpointed to one file, as a
// cold snapshot of a stopped controller would be.
func (f *fixture) freeze() {
	f.t.Helper()
	f.closeDB()
	for _, side := range []string{"-wal", "-shm"} {
		if fi, err := os.Stat(f.dbPath + side); err == nil && fi.Size() > 0 && side == "-wal" {
			f.t.Fatalf("the fixture left a non-empty WAL behind")
		}
	}
}

func sumFile(t *testing.T, p string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// standardVault writes the scenario most tests read:
//
//	docs/a.txt         live, no hash
//	docs/b.txt         put then deleted
//	photos/c.jpg       live, with a recorded plaintext hash and a thumbnail
//	notes/d.md         two concurrent writes: a winner and a relocated conflicted copy
//	gone/e.bin         live, content blob lost from the CAS
//	an album change    a foreign kind sharing the space
//	— a key rotation between the first and the later writes
func standardVault(t *testing.T) *fixture {
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "docs/a.txt", []byte("alpha"), crdt.DriveMeta{})
	f.put(d, "docs/b.txt", []byte("bravo"), crdt.DriveMeta{})
	del, err := d.Delete("docs/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.change(del)
	f.rotate()

	thumb := f.putBlob([]byte("sealed thumbnail stand-in"))
	ph := hashing.New()
	_, _ = ph.Write([]byte("charlie"))
	f.put(d, "photos/c.jpg", []byte("charlie"), crdt.DriveMeta{Mime: "image/jpeg", PlaintextHash: ph.Sum().String(), Thumbnail: thumb})

	// Two writers who did not see each other: a conflict on notes/d.md.
	d1, d2 := crdt.NewDrive(), crdt.NewDrive()
	f.put(d1, "notes/d.md", []byte("delta one"), crdt.DriveMeta{})
	f.put(d2, "notes/d.md", []byte("delta two!"), crdt.DriveMeta{})

	f.put(d, "gone/e.bin", []byte("echo"), crdt.DriveMeta{})
	p, _ := casPath(f.casRoot, f.content["gone/e.bin"])
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}

	f.change(map[string]any{"k": "album", "op": "add", "album": "x"})
	f.freeze()
	return f
}

func TestListDecryptsTheFrozenVault(t *testing.T) {
	t.Parallel()
	f := standardVault(t)
	before := sumFile(t, f.dbPath)

	ctx := context.Background()
	st, err := openStore(ctx, f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	got, stats, err := listSpace(ctx, st, f.casRoot, f.space, f.cust)
	if err != nil {
		t.Fatal(err)
	}

	byPath := map[string]entry{}
	for _, e := range got {
		byPath[e.Path] = e
	}
	if stats.Live != 5 || stats.Deleted != 1 || stats.Foreign != 1 || stats.Rejected != 0 {
		t.Fatalf("stats = %+v, want 5 live, 1 deleted, 1 foreign, 0 rejected", stats)
	}
	if !stats.Complete || stats.KeyEpoch != 1 || stats.EntriesMissing != 1 || stats.ManifestErrors != 0 {
		t.Fatalf("stats = %+v", stats)
	}

	a := byPath["docs/a.txt"]
	if a.State != stateLive || a.Size != 5 || a.ManifestBlob != f.blobs["docs/a.txt"] || a.ContentBlob != f.content["docs/a.txt"] {
		t.Fatalf("docs/a.txt = %+v (written before the rotation, it must still open through the key history)", a)
	}
	if b := byPath["docs/b.txt"]; b.State != stateDeleted || b.ManifestBlob != f.blobs["docs/b.txt"] || b.ContentBlob != f.content["docs/b.txt"] {
		t.Fatalf("docs/b.txt = %+v, want deleted with its last blobs", b)
	}
	c := byPath["photos/c.jpg"]
	if !strings.HasPrefix(c.PlaintextHash, "blake3:") || c.Mime != "image/jpeg" || c.ThumbnailBlob == "" {
		t.Fatalf("photos/c.jpg = %+v, want its recorded metadata", c)
	}
	if e := byPath["gone/e.bin"]; len(e.MissingBlobs) != 1 || e.MissingBlobs[0] != f.content["gone/e.bin"] {
		t.Fatalf("gone/e.bin = %+v, want its content blob reported missing", e)
	}
	var conflicted int
	for p := range byPath {
		if strings.HasPrefix(p, "notes/d") {
			conflicted++
		}
	}
	if conflicted != 2 {
		t.Fatalf("want notes/d.md and its relocated conflicted copy, got %v", keys(byPath))
	}

	if after := sumFile(t, f.dbPath); after != before {
		t.Fatal("listing changed the database file")
	}
	for _, side := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(f.dbPath + side); err == nil {
			t.Fatalf("listing created %s beside a WAL-less database", side)
		}
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestStoreIsReadOnly(t *testing.T) {
	t.Parallel()
	f := standardVault(t)
	st, err := openStore(context.Background(), f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.db.Exec(`DELETE FROM encrypted_changes`); err == nil {
		t.Fatal("a write through the store succeeded")
	}
}

func TestListRefusesAnotherDevice(t *testing.T) {
	t.Parallel()
	f := standardVault(t)
	priv, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := openStore(ctx, f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	_, _, err = listSpace(ctx, st, f.casRoot, f.space, client.NewKeyUnwrapper(priv))
	if err == nil || !strings.Contains(err.Error(), "holds no wrapped copy") {
		t.Fatalf("err = %v, want a refusal naming the missing wrap", err)
	}
}

func TestListFlagsAnIncompleteLog(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := crdt.NewDrive()
	// A parent the database does not hold: a compacted or truncated log.
	f.heads = []string{"blake3:" + strings.Repeat("ab", 32)}
	f.put(d, "x.txt", []byte("x"), crdt.DriveMeta{})
	f.freeze()
	ctx := context.Background()
	st, err := openStore(ctx, f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	_, stats, err := listSpace(ctx, st, f.casRoot, f.space, f.cust)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Complete || stats.MissingParents != 1 {
		t.Fatalf("stats = %+v, want an incomplete log", stats)
	}
}

// TestPreEpochSchema reads a database from before migration 00057: no epoch
// column on wrapped_keys and no space_key_history table.
func TestPreEpochSchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "heyarr.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE encrypted_spaces (id TEXT PRIMARY KEY, kind TEXT NOT NULL, created_at TEXT NOT NULL) STRICT`,
		`CREATE TABLE wrapped_keys (id TEXT PRIMARY KEY, space_id TEXT NOT NULL, recipient TEXT NOT NULL, wrapped BLOB NOT NULL, created_at TEXT NOT NULL) STRICT`,
		`CREATE TABLE encrypted_changes (change_id TEXT PRIMARY KEY, space_id TEXT NOT NULL, parents TEXT NOT NULL DEFAULT '', ciphertext BLOB NOT NULL, created_at TEXT NOT NULL) STRICT`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	priv, _ := encryption.GenerateKey()
	r, _ := client.ParseRecipient(encryption.FormatPublicKey(priv.PublicKey().Bytes()))
	mgr := client.New()
	sp, wrapped, err := mgr.Create(spaces.KindPersonal, testNow, []client.Recipient{r})
	if err != nil {
		t.Fatal(err)
	}
	d := crdt.NewDrive()
	c, _ := d.Put("old.txt", "blake3:"+strings.Repeat("cd", 32), 3, 0)
	ec, err := statesync.EncodeChange(mgr, sp.ID, nil, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO encrypted_spaces VALUES (?, ?, ?)`, []any{sp.ID, string(sp.Kind), "t"}},
		{`INSERT INTO wrapped_keys VALUES (?, ?, ?, ?, ?)`, []any{"w", sp.ID, wrapped[0].Recipient, wrapped[0].Wrapped, "t"}},
		{`INSERT INTO encrypted_changes VALUES (?, ?, '', ?, ?)`, []any{ec.ChangeID, sp.ID, ec.Ciphertext, "t"}},
	} {
		if _, err := db.Exec(q.q, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	ctx := context.Background()
	st, err := openStore(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if st.hasEpoch || st.hasHistory {
		t.Fatalf("probe saw epoch=%v history=%v on a pre-00057 schema", st.hasEpoch, st.hasHistory)
	}
	got, stats, err := listSpace(ctx, st, filepath.Join(dir, "cas"), sp.ID, client.NewKeyUnwrapper(priv))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "old.txt" || stats.KeyEpoch != 0 {
		t.Fatalf("got %+v stats %+v", got, stats)
	}
}

func TestReadOnlyDSN(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "with space?#.db")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dsn, err := readOnlyDSN(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "mode=ro") || !strings.Contains(dsn, "immutable=1") || strings.Contains(dsn, "?#") {
		t.Fatalf("no-WAL dsn = %q, want mode=ro, immutable=1 and an escaped path", dsn)
	}
	if err := os.WriteFile(p+"-wal", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dsn, _ = readOnlyDSN(p)
	if strings.Contains(dsn, "immutable") {
		t.Fatalf("a database with a WAL must not be opened immutable (it would skip the WAL): %q", dsn)
	}
}

func TestHashReadsOnlyTheNamedEntries(t *testing.T) {
	t.Parallel()
	f := standardVault(t)
	ctx := context.Background()
	st, err := openStore(ctx, f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	want := []entry{
		{Path: "docs/a.txt", ManifestBlob: f.blobs["docs/a.txt"]},
		{Path: "gone/e.bin", ManifestBlob: f.blobs["gone/e.bin"]}, // content lost
	}
	recs, errs := hashEntries(ctx, st, f.casRoot, f.space, f.cust, want)
	if len(recs) != 1 || len(errs) != 1 {
		t.Fatalf("recs=%+v errs=%v, want one hash and one error", recs, errs)
	}
	h := hashing.New()
	_, _ = h.Write(f.plain["docs/a.txt"])
	if recs[0].PlaintextHash != h.Sum().String() || recs[0].ManifestBlob != f.blobs["docs/a.txt"] {
		t.Fatalf("hash = %+v, want %s", recs[0], h.Sum())
	}
}

func TestHashSpansManyFrames(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), (hashChunk+3*vaultframe.FrameSize+17)/16)
	d := crdt.NewDrive()
	f.put(d, "big.bin", big, crdt.DriveMeta{})
	f.freeze()
	ctx := context.Background()
	st, err := openStore(ctx, f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	recs, errs := hashEntries(ctx, st, f.casRoot, f.space, f.cust, []entry{{Path: "big.bin", ManifestBlob: f.blobs["big.bin"]}})
	if len(errs) != 0 || len(recs) != 1 {
		t.Fatalf("recs=%v errs=%v", recs, errs)
	}
	h := hashing.New()
	_, _ = h.Write(big)
	if recs[0].PlaintextHash != h.Sum().String() {
		t.Fatal("a multi-chunk hash differs from the plaintext's")
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestWALReplayFromACopiedSnapshot copies heyarr.db with its -wal and -shm
// while the writer still holds commits only in the WAL, as a snapshot of a live
// controller would, and checks the copy lists everything (opened mode=ro, not
// immutable, so the WAL is replayed).
func TestWALReplayFromACopiedSnapshot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "w/one.txt", []byte("one"), crdt.DriveMeta{})
	f.put(d, "w/two.txt", []byte("two"), crdt.DriveMeta{})

	dst := t.TempDir()
	for _, side := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(f.dbPath + side)
		if err != nil {
			t.Fatalf("reading %s: %v", side, err)
		}
		if side == "-wal" && len(b) == 0 {
			t.Fatal("the fixture's WAL is empty: this test would not exercise WAL replay")
		}
		writeFile(t, filepath.Join(dst, "heyarr.db"+side), string(b))
	}
	f.freeze()

	copyPath := filepath.Join(dst, "heyarr.db")
	dsn, err := readOnlyDSN(copyPath)
	if err != nil || strings.Contains(dsn, "immutable") {
		t.Fatalf("dsn = %q (%v), want a non-immutable open beside a WAL", dsn, err)
	}
	ctx := context.Background()
	st, err := openStore(ctx, copyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	got, stats, err := listSpace(ctx, st, f.casRoot, f.space, f.cust)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Live != 2 || stats.Changes != 2 || len(got) != 2 || got[0].ContentBlob == "" {
		t.Fatalf("got %+v, stats %+v: commits held only in the WAL were not replayed", got, stats)
	}
}

// TestVaultLsContract pins gen2Entry to the shape `mnemosyne vault ls --json`
// emits (internal/cli vaultEntryView), read from its source so a rename there
// fails here instead of silently reading every gen2 entry as empty.
func TestVaultLsContract(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join("..", "..", "internal", "cli", "vault_cmd.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "vaultEntryView" {
			return true
		}
		for _, fld := range ts.Type.(*ast.StructType).Fields.List {
			if fld.Tag != nil && len(fld.Names) == 1 {
				tag, _ := strconv.Unquote(fld.Tag.Value)
				tags[fld.Names[0].Name] = strings.Split(reflect.StructTag(tag).Get("json"), ",")[0]
			}
		}
		return false
	})
	ours := reflect.TypeOf(gen2Entry{})
	for i := range ours.NumField() {
		fld := ours.Field(i)
		want := strings.Split(fld.Tag.Get("json"), ",")[0]
		if tags[fld.Name] != want {
			t.Errorf("vaultEntryView.%s is tagged %q, gen2Entry reads %q", fld.Name, tags[fld.Name], want)
		}
	}
}
