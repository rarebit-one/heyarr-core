package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/personalstate/crdt"
)

// Match statuses, one per live gen1 entry. Only RESOLVED statuses count toward
// coverage; everything else blocks a deletion verdict.
const (
	// Resolved: a gen1 hash equals a BOUND gen2 hash (one computed from the
	// live gen2 content, see gen2Bound).
	statusHashMatch = "hash-match" // same path
	statusMoved     = "moved"      // another gen2 path

	// Needs attention: gen2 may not hold these bytes.
	statusHashDiffers  = "hash-differs"  // same path, bound hashes differ
	statusHashConflict = "hash-conflict" // two bound gen2 sources disagree about the same path
	statusSizeDiffers  = "size-differs"  // same path, different size
	statusMissing      = "missing"       // nowhere in gen2 by path or bound hash

	// Unresolved: nothing proves or disproves coverage yet.
	statusSizeMatch          = "size-match"          // same path and size, no comparable hashes
	statusProvisionalMatch   = "provisional-match"   // equals an UNBOUND gen2 hash (index or drive state)
	statusProvisionalDiffers = "provisional-differs" // differs from an unbound gen2 hash, which may be stale
)

// What resolving an unresolved entry needs.
const (
	needGen1Hash = "gen1-hash" // `gen1ls hash` on this entry
	needGen2Hash = "gen2-hash" // `gen1ls gen2hash` of the gen2 path(s), by verified manifest id
)

func resolved(status string) bool { return status == statusHashMatch || status == statusMoved }

func needsAttention(status string) bool {
	switch status {
	case statusHashDiffers, statusHashConflict, statusSizeDiffers, statusMissing:
		return true
	}
	return false
}

// Verdicts, in precedence order. Only verdictCovered is deletion-safe.
const (
	verdictIncomplete    = "incomplete-gen1-listing"       // the gen1 listing cannot be trusted to be whole
	verdictGen2Partial   = "incomplete-gen2-listing"       // gen2ls's live read cannot be trusted to be whole
	verdictNoGen2Listing = "no-authoritative-gen2-listing" // no live `vault ls`; a local snapshot is not freshness proof
	verdictGaps          = "gaps"                          // some gen1 bytes are not in gen2
	verdictUnresolved    = "unresolved"                    // size-only or provisional matches remain
	verdictCovered       = "covered"                       // every live gen1 entry is resolved
)

// gen2Entry is one line of `mnemosyne vault ls --json`.
type gen2Entry struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Conflicted bool   `json:"conflicted"`
}

// indexEntry is one entry of a sync daemon's vault-index.json (gen1 heyarr-kmp
// or gen2 mnemosyne-kmp; same shape). remote_blob is the drive entry's blob:
// the manifest blob id.
type indexEntry struct {
	Path          string `json:"path"`
	PlaintextHash string `json:"plaintext_hash"`
	RemoteBlob    string `json:"remote_blob"`
	Size          int64  `json:"size"`
	MTime         int64  `json:"mtime"`
}

type indexFile struct {
	Entries []indexEntry `json:"entries"`
}

// hashRecord is one line of `gen1ls hash` (gen1, bound by manifest_blob) or
// `gen1ls gen2hash` (gen2, bound by manifest_blob) output.
type hashRecord struct {
	Path          string `json:"path"`
	ManifestBlob  string `json:"manifest_blob,omitempty"`
	Size          int64  `json:"size"`
	PlaintextHash string `json:"plaintext_hash"`
}

// compareInput is everything compare reads.
type compareInput struct {
	Gen1      []entry
	Gen1Stats *listStats // list's stats; nil or incomplete gates the verdict

	// Gen2 is the live `mnemosyne vault ls --json`; Gen2Live is gen2ls's live
	// read of the same drive, with verified current manifest ids. Either is an
	// authoritative listing (gen2ls only when its stats pass the gate); without
	// one there is no coverage verdict.
	Gen2          []gen2Entry
	Gen2Live      []gen2Record
	Gen2LiveStats *gen2Stats
	// Gen2Bound are hashes of gen2 content (`gen1ls gen2hash`), each naming the
	// manifest it was computed from. Like every gen2 hash source it binds only
	// to the manifest gen2ls verified live at that path.
	Gen2Bound []hashRecord
	// Gen2Index and Gen2Drive are local, possibly stale views. A hash from them
	// is BOUND only when it names the very manifest gen2ls verified live at that
	// path with the same size; it is dropped as known-stale when the live
	// manifest differs; with no live record it is provisional.
	Gen2Index []indexEntry
	Gen2Drive []indexEntry

	Gen1Index  []indexEntry // the gen1 daemon's index, if it survived
	Gen1Hashes []hashRecord // `gen1ls hash` output
}

// result is one gen1 entry with its verdict.
type result struct {
	entry
	Status         string   `json:"status"`
	HashSource     string   `json:"hash_source,omitempty"` // where the gen1 hash came from
	Gen2Path       string   `json:"gen2_path,omitempty"`   // the gen2 path a moved entry is at
	Gen2Size       int64    `json:"gen2_size,omitempty"`
	Gen2Hash       string   `json:"gen2_plaintext_hash,omitempty"`
	Gen2HashSource string   `json:"gen2_hash_source,omitempty"` // bound: gen2-content, gen2-live-meta, gen2-live-index, gen2-live-drive; provisional: gen2-index, gen2-drive
	Candidates     []string `json:"candidates,omitempty"`       // gen2 paths that may hold these bytes
	Needs          []string `json:"needs,omitempty"`            // what would resolve it
}

type tally struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

func (t *tally) add(n int64) { t.Count++; t.Bytes += n }

// summary is report.json.
type summary struct {
	Verdict           string           `json:"verdict"`
	DeletionSafe      bool             `json:"deletion_safe"`
	Gen1Complete      bool             `json:"gen1_listing_complete"`
	Gen1Stats         *listStats       `json:"gen1_stats,omitempty"`
	Gen2Authoritative bool             `json:"gen2_listing_authoritative"`
	Gen2ListingSource string           `json:"gen2_listing_source"` // gen2ls, vault-ls, or drive-state (never authoritative)
	Gen2Stats         *gen2Stats       `json:"gen2_stats,omitempty"`
	Gen1Live          int              `json:"gen1_live"`
	Gen1LiveBytes     int64            `json:"gen1_live_bytes"`
	Gen1Deleted       int              `json:"gen1_deleted"`
	Gen1DeletedInGen2 int              `json:"gen1_deleted_present_in_gen2"`
	Gen2Live          int              `json:"gen2_live"`
	Gen2Only          tally            `json:"gen2_only"`
	ByStatus          map[string]tally `json:"by_status"`
	Resolved          tally            `json:"resolved"`
	NeedsAttention    tally            `json:"needs_attention"`
	Unresolved        tally            `json:"unresolved"`
	NeedGen1Hash      int              `json:"need_gen1_hash"`
	NeedGen2Hash      int              `json:"need_gen2_hash"`
	Gen1HashSources   map[string]int   `json:"gen1_hash_sources"`
	Gen2HashSources   map[string]int   `json:"gen2_hash_sources"`
	RestoreBlobs      int              `json:"restore_blobs"`
	RestoreMissing    int              `json:"restore_blobs_absent_from_cas"`
}

// hashKey compares hashes by their hex, so "blake3:AB.." and "ab.." agree.
func hashKey(h string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "blake3:"))
}

// gen2Hashes indexes gen2 hashes by path and by hash, from sources whose size
// agrees with the listing (a size disagreement proves the source stale for that
// path). The first source to name a path wins.
type gen2Hashes struct {
	byPath   map[string]string
	conflict map[string]bool
	source   map[string]string
	at       map[string]string // hash -> the least gen2 path holding it
	counts   map[string]int
}

func newGen2Hashes() *gen2Hashes {
	return &gen2Hashes{byPath: map[string]string{}, conflict: map[string]bool{}, source: map[string]string{}, at: map[string]string{}, counts: map[string]int{}}
}

func (g *gen2Hashes) add(listing map[string]gen2Entry, name, p, hash string, size int64) {
	p = normPath(p)
	le, ok := listing[p]
	if !ok || hash == "" || le.Size != size {
		return
	}
	h := hashKey(hash)
	if prev := g.byPath[p]; prev != "" {
		if prev != h {
			g.conflict[p] = true
		}
		return
	}
	g.byPath[p], g.source[p] = h, name
	g.counts[name]++
	if prev, ok := g.at[h]; !ok || p < prev {
		g.at[h] = p
	}
}

// compare classifies every live gen1 entry against the live gen2 listing.
//
// A gen1 hash is bound to the entry's own manifest by construction: drive
// metadata travels with the write, and `gen1ls hash` output and the gen1 index
// count only when they name the same manifest blob.
//
// A gen2 hash resolves an entry only when it is bound to the manifest gen2ls
// verified live at that path, with the same size: the #41 hash of that very
// write, or an index, drive-state or gen2hash record naming that manifest. A
// hash naming another manifest is stale and dropped; one naming none, or with
// no live record to check it against (a vault ls listing prints no manifest
// ids), is provisional and leaves the entry unresolved. Path and size alone
// never bind: a same-size replacement would match falsely.
func compare(in compareInput) ([]result, summary) {
	var listing []gen2Entry
	source := ""
	authoritative := false
	switch {
	case in.Gen2LiveStats != nil:
		source = "gen2ls"
		for _, r := range in.Gen2Live {
			listing = append(listing, gen2Entry{Path: r.Path, Size: r.Size})
		}
		authoritative = in.Gen2LiveStats.Complete
	case len(in.Gen2) > 0:
		source, listing, authoritative = "vault-ls", in.Gen2, true
	default:
		source = "drive-state"
		for _, de := range in.Gen2Drive {
			listing = append(listing, gen2Entry{Path: de.Path, Size: de.Size})
		}
	}
	gen2 := map[string]gen2Entry{}
	byBaseSize := map[string][]string{}
	for _, g := range listing {
		p := normPath(g.Path)
		g.Path = p
		gen2[p] = g
		k := baseSizeKey(p, g.Size)
		byBaseSize[k] = append(byBaseSize[k], p)
	}

	live := map[string]gen2Record{}
	for _, r := range in.Gen2Live {
		live[normPath(r.Path)] = r
	}
	bound := newGen2Hashes()
	for p, r := range live {
		if r.ManifestVerified {
			bound.add(gen2, "gen2-live-meta", p, r.PlaintextHash, r.Size)
		}
	}
	contentHashes := make([]indexEntry, 0, len(in.Gen2Bound))
	for _, hr := range in.Gen2Bound {
		contentHashes = append(contentHashes, indexEntry{Path: hr.Path, PlaintextHash: hr.PlaintextHash, RemoteBlob: hr.ManifestBlob, Size: hr.Size})
	}
	prov := newGen2Hashes()
	for _, src := range []struct {
		bound, provisional string
		entries            []indexEntry
	}{
		{"gen2-content", "gen2-content-unbound", contentHashes},
		{"gen2-live-index", "gen2-index", in.Gen2Index},
		{"gen2-live-drive", "gen2-drive", in.Gen2Drive},
	} {
		for _, ie := range src.entries {
			p := normPath(ie.Path)
			r, ok := live[p]
			switch {
			case !ok || ie.RemoteBlob == "":
				// Nothing live to bind to, or no manifest named: provisional.
				prov.add(gen2, src.provisional, p, ie.PlaintextHash, ie.Size)
			case r.ManifestVerified && ie.RemoteBlob == r.ManifestBlob && ie.Size == r.Size:
				bound.add(gen2, src.bound, p, ie.PlaintextHash, ie.Size)
			default:
				// It names another manifest (or an unverified one): stale or
				// unprovable for what gen2 holds now, so it is dropped.
			}
		}
	}
	gen2Sources := map[string]int{}
	for _, g := range []*gen2Hashes{bound, prov} {
		for k, v := range g.counts {
			gen2Sources[k] += v
		}
	}

	gen1Bound := map[string]string{} // manifest blob + source -> hash
	for _, ie := range in.Gen1Index {
		if ie.RemoteBlob != "" && ie.PlaintextHash != "" {
			gen1Bound[ie.RemoteBlob+"\x00index"] = hashKey(ie.PlaintextHash)
		}
	}
	for _, hr := range in.Gen1Hashes {
		if hr.ManifestBlob != "" && hr.PlaintextHash != "" {
			gen1Bound[hr.ManifestBlob+"\x00hash"] = hashKey(hr.PlaintextHash)
		}
	}

	sum := summary{
		ByStatus:          map[string]tally{},
		Gen1HashSources:   map[string]int{},
		Gen2HashSources:   gen2Sources,
		Gen2Live:          len(gen2),
		Gen2Authoritative: authoritative,
		Gen2ListingSource: source,
		Gen2Stats:         in.Gen2LiveStats,
		Gen1Stats:         in.Gen1Stats,
		Gen1Complete:      in.Gen1Stats != nil && in.Gen1Stats.Complete,
	}
	seenInGen2 := map[string]bool{}
	var out []result
	for _, e := range in.Gen1 {
		e.Path = normPath(e.Path)
		if e.State == stateDeleted {
			sum.Gen1Deleted++
			if _, ok := gen2[e.Path]; ok {
				sum.Gen1DeletedInGen2++
			}
			continue
		}
		sum.Gen1Live++
		sum.Gen1LiveBytes += e.Size
		r := result{entry: e}
		h := ""
		switch {
		case e.PlaintextHash != "":
			h, r.HashSource = hashKey(e.PlaintextHash), "drive"
		case gen1Bound[e.ManifestBlob+"\x00hash"] != "":
			h, r.HashSource = gen1Bound[e.ManifestBlob+"\x00hash"], "content"
		case gen1Bound[e.ManifestBlob+"\x00index"] != "":
			h, r.HashSource = gen1Bound[e.ManifestBlob+"\x00index"], "gen1-index"
		}
		if h != "" {
			r.PlaintextHash = "blake3:" + h
			sum.Gen1HashSources[r.HashSource]++
		}
		classify(&r, h, gen2, bound, prov, byBaseSize, seenInGen2)

		t := sum.ByStatus[r.Status]
		t.add(e.Size)
		sum.ByStatus[r.Status] = t
		switch {
		case resolved(r.Status):
			sum.Resolved.add(e.Size)
		case needsAttention(r.Status):
			sum.NeedsAttention.add(e.Size)
		default:
			sum.Unresolved.add(e.Size)
		}
		for _, n := range r.Needs {
			switch n {
			case needGen1Hash:
				sum.NeedGen1Hash++
			case needGen2Hash:
				sum.NeedGen2Hash++
			}
		}
		out = append(out, r)
	}
	for p, g := range gen2 {
		if !seenInGen2[p] {
			sum.Gen2Only.add(g.Size)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })

	switch {
	case !sum.Gen1Complete:
		sum.Verdict = verdictIncomplete
	case in.Gen2LiveStats != nil && !in.Gen2LiveStats.Complete:
		sum.Verdict = verdictGen2Partial
	case !authoritative:
		sum.Verdict = verdictNoGen2Listing
	case sum.NeedsAttention.Count > 0:
		sum.Verdict = verdictGaps
	case sum.Unresolved.Count > 0:
		sum.Verdict = verdictUnresolved
	default:
		sum.Verdict = verdictCovered
	}
	sum.DeletionSafe = sum.Verdict == verdictCovered
	return out, sum
}

// classify sets r's status, the gen2 evidence behind it, and what would
// resolve it. h is the gen1 hash ("" when unknown).
func classify(r *result, h string, gen2 map[string]gen2Entry, bound, prov *gen2Hashes, byBaseSize map[string][]string, seen map[string]bool) {
	p := r.Path
	if g, ok := gen2[p]; ok {
		seen[p] = true
		r.Gen2Size = g.Size
		gb, gp := bound.byPath[p], prov.byPath[p]
		switch {
		case bound.conflict[p]:
			r.Status = statusHashConflict
		case h != "" && gb != "":
			r.Gen2Hash, r.Gen2HashSource = "blake3:"+gb, bound.source[p]
			r.Status = statusHashDiffers
			if h == gb {
				r.Status = statusHashMatch
			}
		case g.Size != r.Size:
			r.Status = statusSizeDiffers
		case h != "" && gp != "":
			r.Gen2Hash, r.Gen2HashSource = "blake3:"+gp, prov.source[p]
			r.Status = statusProvisionalDiffers
			if h == gp {
				r.Status = statusProvisionalMatch
			}
			r.Needs = []string{needGen2Hash}
		default:
			r.Status = statusSizeMatch
			if gb != "" {
				r.Gen2Hash, r.Gen2HashSource = "blake3:"+gb, bound.source[p]
			}
			if h == "" {
				r.Needs = append(r.Needs, needGen1Hash)
			}
			if gb == "" {
				r.Needs = append(r.Needs, needGen2Hash)
			}
		}
		return
	}
	if q, ok := bound.at[h]; h != "" && ok {
		r.Status, r.Gen2Path = statusMoved, q
		r.Gen2Hash, r.Gen2HashSource = "blake3:"+h, bound.source[q]
		seen[q] = true
		return
	}
	r.Status = statusMissing
	cands := map[string]bool{}
	if q, ok := prov.at[h]; h != "" && ok {
		cands[q] = true
	}
	for _, q := range byBaseSize[baseSizeKey(p, r.Size)] {
		cands[q] = true
	}
	for q := range cands {
		r.Candidates = append(r.Candidates, q)
	}
	sort.Strings(r.Candidates)
	if len(r.Candidates) > 0 {
		if h == "" {
			r.Needs = append(r.Needs, needGen1Hash)
		}
		r.Needs = append(r.Needs, needGen2Hash)
	}
}

// unresolvedOrQueued reports whether an entry belongs in unresolved.jsonl: a
// hash on either side could still change its verdict.
func unresolvedOrQueued(r result) bool { return len(r.Needs) > 0 }

func baseSizeKey(p string, size int64) string {
	return path.Base(p) + "\x00" + strconv.FormatInt(size, 10)
}

// restoreLine is one blob a restore of an unresolved entry needs.
type restoreLine struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Role    string `json:"role"` // manifest | content | thumbnail | sidecar
	Blob    string `json:"blob"`
	CASPath string `json:"cas_path"` // relative to the CAS root
	Absent  bool   `json:"absent_from_cas,omitempty"`
}

// restoreList names every blob of every entry that is not resolved, with where
// it sits under the CAS root, so the bytes can be copied out of the frozen store
// before anything is deleted.
func restoreList(rs []result) []restoreLine {
	var out []restoreLine
	for _, r := range rs {
		if resolved(r.Status) {
			continue
		}
		absent := map[string]bool{}
		for _, b := range r.MissingBlobs {
			absent[b] = true
		}
		for _, rb := range []struct{ role, blob string }{
			{"manifest", r.ManifestBlob},
			{"content", r.ContentBlob},
			{"thumbnail", r.ThumbnailBlob},
			{"sidecar", r.SidecarBlob},
		} {
			if rb.blob == "" {
				continue
			}
			rel, err := casPath("", rb.blob)
			if err != nil {
				rel = ""
			}
			out = append(out, restoreLine{
				Path: r.Path, Status: r.Status, Role: rb.role, Blob: rb.blob,
				CASPath: rel, Absent: absent[rb.blob],
			})
		}
	}
	return out
}

// driveStateFile is a sync daemon's vault-index.drive.json: the folded drive it
// resumes from, bound to one controller and space. Its drive is the drive
// snapshot format, which mnemosyne-kmp writes byte-identically to Go's.
type driveStateFile struct {
	Version    int             `json:"version"`
	Controller string          `json:"controller"`
	SpaceID    string          `json:"space_id"`
	Drive      json.RawMessage `json:"drive"`
}

// gen2DriveEntries reads a daemon's drive state and returns its resolved live
// tree. It refuses a state bound to another space, because the gen1 and gen2
// daemons share one default path and either may have written the file. The
// result is a local snapshot: supplementary evidence, never freshness proof.
func gen2DriveEntries(b []byte, wantSpace string) ([]indexEntry, error) {
	var st driveStateFile
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	if wantSpace == "" || st.SpaceID != wantSpace {
		return nil, fmt.Errorf("drive state is for space %q, not the gen2 space %q", st.SpaceID, wantSpace)
	}
	if len(st.Drive) == 0 {
		return nil, errors.New("drive state has no drive")
	}
	d, err := crdt.DriveFromSnapshot(st.Drive)
	if err != nil {
		return nil, err
	}
	var out []indexEntry
	for _, e := range d.Resolved() {
		out = append(out, indexEntry{Path: e.Path, PlaintextHash: e.Meta.PlaintextHash, RemoteBlob: e.Blob, Size: e.Size, MTime: e.MTime})
	}
	return out, nil
}

// crossCheckListings compares gen2ls's read with `vault ls --json` when both are
// given. They come from the same drive by the same fold, so any difference
// means gen2 changed between the two reads (or one is not what it claims), and
// no verdict should rest on either: re-run both with the gen2 writers paused.
func crossCheckListings(live []gen2Record, ls []gen2Entry) error {
	a := map[string]int64{}
	for _, r := range live {
		a[normPath(r.Path)] = r.Size
	}
	b := map[string]int64{}
	for _, e := range ls {
		b[normPath(e.Path)] = e.Size
	}
	var diff []string
	for p, sz := range a {
		if bs, ok := b[p]; !ok || bs != sz {
			diff = append(diff, p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			diff = append(diff, p)
		}
	}
	if len(diff) == 0 {
		return nil
	}
	sort.Strings(diff)
	return fmt.Errorf("gen2ls and vault ls disagree on %d paths (first: %q); gen2 changed between the reads", len(diff), diff[0])
}
