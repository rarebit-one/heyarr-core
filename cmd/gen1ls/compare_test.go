package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
)

const (
	h1 = "blake3:1111111111111111111111111111111111111111111111111111111111111111"
	h2 = "blake3:2222222222222222222222222222222222222222222222222222222222222222"
	m1 = "blake3:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	m2 = "blake3:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var completeStats = &listStats{Complete: true}

// mG is the manifest gen2ls verified live for every lv record; bh hashes name
// it, so they bind.
const mG = "blake3:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

func lv(p string, size int64) gen2Record {
	return gen2Record{Path: p, Size: size, ManifestBlob: mG, ManifestVerified: true}
}

func bh(p string, size int64, hash string) hashRecord {
	return hashRecord{Path: p, ManifestBlob: mG, Size: size, PlaintextHash: hash}
}

func live(p string, size int64, hash, manifest string) entry {
	return entry{State: stateLive, Path: p, Size: size, PlaintextHash: hash, ManifestBlob: manifest}
}

func TestCompareClassifies(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		in         compareInput
		wantStatus string
		wantNeeds  []string
		wantGen2   string
		wantCands  int
	}{
		{
			name:       "bound hashes equal",
			in:         compareInput{Gen1: []entry{live("a", 1, h1, m1)}, Gen2Live: []gen2Record{lv("a", 1)}, Gen2Bound: []hashRecord{bh("a", 1, h1)}},
			wantStatus: statusHashMatch,
		},
		{
			name:       "bound hashes differ",
			in:         compareInput{Gen1: []entry{live("a", 1, h1, m1)}, Gen2Live: []gen2Record{lv("a", 1)}, Gen2Bound: []hashRecord{bh("a", 1, h2)}},
			wantStatus: statusHashDiffers,
		},
		{
			// Blocker 1: a gen1 hash with no gen2 hash is NOT resolved by path+size.
			name:       "gen1 hash, no gen2 hash: unresolved, queued for a gen2 hash",
			in:         compareInput{Gen1: []entry{live("a", 1, h1, m1)}, Gen2: []gen2Entry{{Path: "a", Size: 1}}},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen2Hash},
		},
		{
			name:       "no hash either side: queued for both",
			in:         compareInput{Gen1: []entry{live("a", 1, "", m1)}, Gen2: []gen2Entry{{Path: "a", Size: 1}}},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen1Hash, needGen2Hash},
		},
		{
			name:       "bound gen2 hash, no gen1 hash: queued for a gen1 hash",
			in:         compareInput{Gen1: []entry{live("a", 1, "", m1)}, Gen2Live: []gen2Record{lv("a", 1)}, Gen2Bound: []hashRecord{bh("a", 1, h1)}},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen1Hash},
		},
		{
			// Blocker 2: an index hash is not bound to the manifest gen2 holds now.
			name:       "gen2 index hash equal: provisional only",
			in:         compareInput{Gen1: []entry{live("a", 1, h1, m1)}, Gen2: []gen2Entry{{Path: "a", Size: 1}}, Gen2Index: []indexEntry{{Path: "a", PlaintextHash: h1, Size: 1, RemoteBlob: m2}}},
			wantStatus: statusProvisionalMatch, wantNeeds: []string{needGen2Hash},
		},
		{
			name:       "gen2 index hash differs: provisional, may be stale",
			in:         compareInput{Gen1: []entry{live("a", 1, h1, m1)}, Gen2: []gen2Entry{{Path: "a", Size: 1}}, Gen2Index: []indexEntry{{Path: "a", PlaintextHash: h2, Size: 1}}},
			wantStatus: statusProvisionalDiffers, wantNeeds: []string{needGen2Hash},
		},
		{
			name:       "size differs",
			in:         compareInput{Gen1: []entry{live("a", 1, "", m1)}, Gen2: []gen2Entry{{Path: "a", Size: 2}}},
			wantStatus: statusSizeDiffers,
		},
		{
			name:       "a bound gen2 hash whose size disagrees with the listing is ignored",
			in:         compareInput{Gen1: []entry{live("a", 1, h1, m1)}, Gen2Live: []gen2Record{lv("a", 1)}, Gen2Bound: []hashRecord{bh("a", 9, h1)}},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen2Hash},
		},
		{
			name:       "gen1 index hash bound to the manifest",
			in:         compareInput{Gen1: []entry{live("a", 1, "", m1)}, Gen2Live: []gen2Record{lv("a", 1)}, Gen2Bound: []hashRecord{bh("a", 1, h1)}, Gen1Index: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m1}}},
			wantStatus: statusHashMatch,
		},
		{
			name:       "a stale gen1 index (another manifest) is not trusted",
			in:         compareInput{Gen1: []entry{live("a", 1, "", m1)}, Gen2Live: []gen2Record{lv("a", 1)}, Gen2Bound: []hashRecord{bh("a", 1, h1)}, Gen1Index: []indexEntry{{Path: "a", PlaintextHash: h1, RemoteBlob: m2}}},
			wantStatus: statusSizeMatch, wantNeeds: []string{needGen1Hash},
		},
		{
			name:       "moved: a bound hash at another path",
			in:         compareInput{Gen1: []entry{live("old/a", 1, h1, m1)}, Gen2Live: []gen2Record{lv("new/a", 1)}, Gen2Bound: []hashRecord{bh("new/a", 1, h1)}},
			wantStatus: statusMoved, wantGen2: "new/a",
		},
		{
			name:       "a provisional hash at another path is a candidate, not a move",
			in:         compareInput{Gen1: []entry{live("old/a", 1, h1, m1)}, Gen2: []gen2Entry{{Path: "new/b", Size: 1}}, Gen2Index: []indexEntry{{Path: "new/b", PlaintextHash: h1, Size: 1}}},
			wantStatus: statusMissing, wantCands: 1, wantNeeds: []string{needGen2Hash},
		},
		{
			name:       "missing, with a same-name same-size candidate",
			in:         compareInput{Gen1: []entry{live("x/a.jpg", 7, "", m1)}, Gen2: []gen2Entry{{Path: "y/a.jpg", Size: 7}}},
			wantStatus: statusMissing, wantCands: 1, wantNeeds: []string{needGen1Hash, needGen2Hash},
		},
		{
			name:       "missing outright",
			in:         compareInput{Gen1: []entry{live("a", 1, "", m1)}, Gen2: []gen2Entry{{Path: "b", Size: 2}}},
			wantStatus: statusMissing,
		},
		{
			name:       "NFC: a decomposed gen2 path matches a composed gen1 path",
			in:         compareInput{Gen1: []entry{live("café.txt", 1, h1, m1)}, Gen2Live: []gen2Record{lv("/café.txt", 1)}, Gen2Bound: []hashRecord{bh("café.txt", 1, h1)}},
			wantStatus: statusHashMatch,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.in.Gen1Stats = completeStats
			if tc.in.Gen2Live != nil {
				tc.in.Gen2LiveStats = liveOK
			}
			rs, sum := compare(tc.in)
			if len(rs) != 1 {
				t.Fatalf("results = %+v", rs)
			}
			r := rs[0]
			if r.Status != tc.wantStatus || !slices.Equal(r.Needs, tc.wantNeeds) || r.Gen2Path != tc.wantGen2 || len(r.Candidates) != tc.wantCands {
				t.Fatalf("got status=%s needs=%v gen2=%q cands=%v", r.Status, r.Needs, r.Gen2Path, r.Candidates)
			}
			if sum.DeletionSafe != resolved(tc.wantStatus) {
				t.Fatalf("deletion_safe=%v for a lone %s entry (verdict %s)", sum.DeletionSafe, tc.wantStatus, sum.Verdict)
			}
		})
	}
}

// TestStaleSameSizeGen2SnapshotDoesNotMatch is the reviewer's case: gen2's
// local drive state and index were written when the path held the gen1 bytes;
// it was since replaced by different bytes of the SAME size. The live listing
// cannot see the difference, so the stale hashes must not resolve the entry.
func TestStaleSameSizeGen2SnapshotDoesNotMatch(t *testing.T) {
	t.Parallel()
	d := crdt.NewDrive()
	if _, err := d.PutMeta("p/x.jpg", m1, 10, 0, crdt.DriveMeta{PlaintextHash: h1}); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	state := `{"version":2,"controller":"https://node.example","space_id":"S2","cursor":7,"drive":` + string(snap) + `}`
	stale, err := gen2DriveEntries([]byte(state), "S2")
	if err != nil {
		t.Fatal(err)
	}

	in := compareInput{
		Gen1:      []entry{live("p/x.jpg", 10, h1, m1)},
		Gen1Stats: completeStats,
		Gen2:      []gen2Entry{{Path: "p/x.jpg", Size: 10}}, // live: same path, same size, new bytes
		Gen2Drive: stale,
		Gen2Index: []indexEntry{{Path: "p/x.jpg", PlaintextHash: h1, RemoteBlob: m1, Size: 10}},
	}
	rs, sum := compare(in)
	if rs[0].Status != statusProvisionalMatch || sum.DeletionSafe || sum.Verdict != verdictUnresolved {
		t.Fatalf("stale snapshot: status=%s verdict=%s deletion_safe=%v; a stale same-size hash must stay provisional",
			rs[0].Status, sum.Verdict, sum.DeletionSafe)
	}

	// A content hash with no live manifest to bind to stays provisional.
	in.Gen2Bound = []hashRecord{{Path: "p/x.jpg", ManifestBlob: m2, Size: 10, PlaintextHash: h2}}
	if rs, sum = compare(in); sum.DeletionSafe || rs[0].Status == statusHashDiffers || rs[0].Status == statusHashMatch {
		t.Fatalf("unbound content hash resolved the entry: status=%s verdict=%s", rs[0].Status, sum.Verdict)
	}

	// gen2ls's live read names the replacement's manifest (m2); the content
	// hash of m2 binds, the stale views naming m1 are dropped: the bytes differ.
	in.Gen2, in.Gen2Live, in.Gen2LiveStats = nil, []gen2Record{{Path: "p/x.jpg", Size: 10, ManifestBlob: m2, ManifestVerified: true}}, liveOK
	rs, sum = compare(in)
	if rs[0].Status != statusHashDiffers || rs[0].Gen2HashSource != "gen2-content" || sum.Verdict != verdictGaps || sum.DeletionSafe {
		t.Fatalf("with a bound hash: status=%s source=%s verdict=%s", rs[0].Status, rs[0].Gen2HashSource, sum.Verdict)
	}
}

func TestVerdictGates(t *testing.T) {
	t.Parallel()
	covered := compareInput{
		Gen1:          []entry{live("a", 1, h1, m1)},
		Gen2Live:      []gen2Record{lv("a", 1)},
		Gen2LiveStats: liveOK,
		Gen2Bound:     []hashRecord{bh("a", 1, h1)},
	}
	cases := []struct {
		name  string
		edit  func(*compareInput)
		want  string
		safe  bool
		count int // resolved entries
	}{
		{"every entry bound-hash-matched", func(*compareInput) {}, verdictCovered, true, 1},
		{"no stats", func(in *compareInput) { in.Gen1Stats = nil }, verdictIncomplete, false, 1},
		{"incomplete listing", func(in *compareInput) { in.Gen1Stats = &listStats{Rejected: 1} }, verdictIncomplete, false, 1},
		// A local snapshot is no proof of what gen2 holds now: no verdict.
		{"drive state only, no live listing", func(in *compareInput) {
			in.Gen2Live, in.Gen2LiveStats = nil, nil
			in.Gen2Drive = []indexEntry{{Path: "a", Size: 1, PlaintextHash: h1, RemoteBlob: mG}}
		}, verdictNoGen2Listing, false, 0},
		{"vault ls listing: gen2hash records cannot bind (no manifest ids)", func(in *compareInput) {
			in.Gen2Live, in.Gen2LiveStats = nil, nil
			in.Gen2 = []gen2Entry{{Path: "a", Size: 1}}
		}, verdictUnresolved, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in := covered
			in.Gen1Stats = completeStats
			tc.edit(&in)
			if in.Gen1Stats != nil {
				in.Gen1Stats.gate()
			}
			_, sum := compare(in)
			if sum.Verdict != tc.want || sum.DeletionSafe != tc.safe || sum.Resolved.Count != tc.count {
				t.Fatalf("verdict=%s safe=%v resolved=%d", sum.Verdict, sum.DeletionSafe, sum.Resolved.Count)
			}
		})
	}
}

func TestListStatsGate(t *testing.T) {
	t.Parallel()
	for _, s := range []listStats{
		{MissingParents: 1}, {Rejected: 1}, {ManifestErrors: 1}, {SizeMismatches: 1},
	} {
		s.Complete = true // a tampered or stale stats file
		s.gate()
		if s.Complete || len(s.IncompleteReasons) != 1 {
			t.Fatalf("%+v passed the gate", s)
		}
	}
	var ok listStats
	ok.gate()
	if !ok.Complete {
		t.Fatal("a clean listing failed the gate")
	}
}

func TestCompareSummaryAndRestore(t *testing.T) {
	t.Parallel()
	const c = "blake3:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	in := compareInput{
		Gen1: []entry{
			live("kept", 10, h1, m1),
			{State: stateLive, Path: "lost", Size: 100, ManifestBlob: m2, ContentBlob: c, MissingBlobs: []string{c}},
			live("sizeonly", 7, "", m1),
			{State: stateDeleted, Path: "old", Size: 5},
			{State: stateDeleted, Path: "back", Size: 5},
		},
		Gen1Stats:     completeStats,
		Gen2Live:      []gen2Record{lv("kept", 10), lv("sizeonly", 7), lv("back", 5), lv("new", 3)},
		Gen2LiveStats: liveOK,
		Gen2Bound:     []hashRecord{bh("kept", 10, h1)},
	}
	rs, sum := compare(in)
	if sum.Gen1Live != 3 || sum.Gen1LiveBytes != 117 || sum.Gen1Deleted != 2 || sum.Gen1DeletedInGen2 != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.Resolved != (tally{1, 10}) || sum.NeedsAttention != (tally{1, 100}) || sum.Unresolved != (tally{1, 7}) || sum.Gen2Only != (tally{2, 8}) {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.Verdict != verdictGaps || sum.DeletionSafe {
		t.Fatalf("verdict = %s", sum.Verdict)
	}
	// Restore names every blob of everything not resolved: lost (2) + sizeonly (1).
	rl := restoreList(rs)
	if len(rl) != 3 {
		t.Fatalf("restore = %+v", rl)
	}
	var lostContent restoreLine
	for _, l := range rl {
		if l.Path == "lost" && l.Role == "content" {
			lostContent = l
		}
	}
	if !lostContent.Absent || lostContent.CASPath != filepath.Join("blobs", "blake3", "cc", "cc", strings.TrimPrefix(c, "blake3:")) {
		t.Fatalf("lost content line = %+v", lostContent)
	}
}

func TestGen2DriveStateIsBoundToItsSpace(t *testing.T) {
	t.Parallel()
	d := crdt.NewDrive()
	if _, err := d.Put("p/y.txt", m1, 4, 0); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	state := []byte(`{"version":2,"space_id":"S2","drive":` + string(snap) + `}`)
	if _, err := gen2DriveEntries(state, "S1"); err == nil {
		t.Fatal("a drive state bound to another space was accepted")
	}
	if _, err := gen2DriveEntries(state, ""); err == nil {
		t.Fatal("a drive state was accepted with no space to bind it to")
	}
	des, err := gen2DriveEntries(state, "S2")
	if err != nil || len(des) != 1 || des[0].RemoteBlob != m1 {
		t.Fatalf("entries = %+v (%v)", des, err)
	}
}

func TestGen1HashQueueSkipsWhatAGen1HashCannotHelp(t *testing.T) {
	t.Parallel()
	rs := []result{
		{entry: live("a", 1, "", m1), Needs: []string{needGen1Hash, needGen2Hash}},
		{entry: live("b", 1, h1, m1), Needs: []string{needGen2Hash}}, // already hashed
		{entry: live("c", 1, "", m2), Needs: []string{needGen2Hash}},
		{entry: live("d", 1, "", m2)}, // nothing queued
	}
	want, skipped := gen1HashQueue(rs)
	if len(want) != 1 || want[0].Path != "a" || skipped != 3 {
		t.Fatalf("want=%+v skipped=%d", want, skipped)
	}
}

func TestReadOnlyDSNPropagatesWALStatErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := filepath.Join(dir, "heyarr.db")
	writeFile(t, db, "")
	// A symlink loop: stat fails with something other than "does not exist".
	if err := os.Symlink(db+"-wal", db+"-wal"); err != nil {
		t.Fatal(err)
	}
	if dsn, err := readOnlyDSN(db); err == nil {
		t.Fatalf("dsn = %q: an unreadable WAL path was taken as no WAL", dsn)
	}
	if _, err := openStore(context.Background(), db); err == nil {
		t.Fatal("openStore opened a database whose WAL could not be checked")
	}
}

// TestListGatesAnUnreadableManifest: a manifest the CAS lost makes the listing
// incomplete; list still writes its outputs but exits through the gate, and
// compare refuses a verdict even when the stats file is edited to "complete".
func TestListGatesAnUnreadableManifest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "m/x.txt", []byte("xx"), crdt.DriveMeta{})
	f.freeze()
	p, _ := casPath(f.casRoot, f.blobs["m/x.txt"])
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	open := func(context.Context, string, string) (client.Custody, error) { return f.cust, nil }
	var stderr bytes.Buffer
	gen1, stats := filepath.Join(out, "gen1.jsonl"), filepath.Join(out, "gen1.stats.json")
	err := runList(context.Background(), []string{"--db", f.dbPath, "--cas", f.casRoot, "--space", f.space, "--out", gen1, "--stats-out", stats}, &stderr, open)
	var g gateError
	if !errors.As(err, &g) {
		t.Fatalf("err = %v, want the incompleteness gate", err)
	}
	if _, err := os.Stat(gen1); err != nil {
		t.Fatal("list did not write its listing for investigation")
	}

	b, _ := os.ReadFile(stats)
	tampered := filepath.Join(out, "tampered.json")
	writeFile(t, tampered, strings.Replace(string(b), `"complete": false`, `"complete": true`, 1))
	gen2 := filepath.Join(out, "gen2.json")
	writeFile(t, gen2, `[{"path":"m/x.txt","size":2,"conflicted":false}]`)
	var sumOut bytes.Buffer
	err = runCompare([]string{"--gen1", gen1, "--gen1-stats", tampered, "--gen2", gen2, "--out-dir", filepath.Join(out, "r")}, &sumOut, &stderr)
	if !errors.As(err, &g) {
		t.Fatalf("err = %v, want the verdict gate", err)
	}
	var sum summary
	if err := json.Unmarshal(sumOut.Bytes(), &sum); err != nil || sum.Verdict != verdictIncomplete || sum.DeletionSafe {
		t.Fatalf("summary = %s (%v)", sumOut.String(), err)
	}
}

// TestListGatesARejectedChange: a malformed drive change in the frozen log
// (here, a put naming a non-canonical blob id) is skipped by the fold, so the
// listing may be missing a file; it must fail the completeness gate.
func TestListGatesARejectedChange(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	d := crdt.NewDrive()
	f.put(d, "ok.txt", []byte("ok"), crdt.DriveMeta{})
	f.change(crdt.DriveChange{Kind: crdt.KindDrive, Op: crdt.OpPut, Path: "bad.txt", Blob: "not-a-blob", Size: 3, At: 99, Writer: "w"})
	f.freeze()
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
	if stats.Rejected != 1 || stats.Complete || len(got) != 1 {
		t.Fatalf("got %+v, stats %+v: a rejected change must fail the gate", got, stats)
	}
}
