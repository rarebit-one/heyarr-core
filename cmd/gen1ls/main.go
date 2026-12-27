// Command gen1ls is a one-off, read-only audit tool: it proves (or disproves)
// that a frozen gen1 heyarr vault is contained in its Mnemosyne successor
// before the last gen1 copy is deleted (heyarr-core#754).
//
//	gen1ls spaces  --db heyarr.db
//	gen1ls list    --db heyarr.db --cas <cas root> --space <id> --out gen1.jsonl --stats-out gen1.stats.json
//	gen1ls gen2ls  --addr <node> --token-file <f> --space <gen2 id> --out gen2.jsonl --stats-out gen2.stats.json
//	gen1ls compare --gen1 gen1.jsonl --gen1-stats gen1.stats.json
//	               (--gen2-live gen2.jsonl --gen2-live-stats gen2.stats.json | --gen2 vault-ls.json) [--gen2-hashes …]
//	               [--gen2-index …] [--gen2-drive … --gen2-space <id>] [--gen1-index …] [--gen1-hashes …] --out-dir <dir>
//	gen1ls hash    --db heyarr.db --cas <cas root> --space <id> --in unresolved.jsonl --out gen1-hashes.jsonl
//	gen1ls gen2hash --addr <node> --token-file <f> --space <gen2 id> --live gen2.jsonl --in unresolved.jsonl --out gen2-hashes.jsonl
//
// spaces reads no key. list opens the space key with this machine's device
// custody and decrypts only drive changes and manifests, never file content.
// compare needs no key. hash is the one command that decrypts gen1 content,
// only for entries compare queued for a gen1 hash, and keeps the plaintext in
// memory. gen2ls reads the live gen2 node with GETs only, authenticating as
// `mnemosyne vault ls` does, and fetches manifests (capped) but never content.
// gen2hash is the gen2 counterpart of hash: it decrypts gen2 content, only for
// entries compare queued for a gen2 hash, by the manifest ids gen2ls verified.
//
// It opens the database read-only and never writes to it or to the CAS. Every
// output is created owner-only and refuses to overwrite.
//
// Exit status: 0 success; 1 error; 3 a gate held — a listing is incomplete,
// or compare's verdict is anything but "covered".
//
// A 0 from compare with "deletion_safe": true in report.json is NECESSARY but
// NOT SUFFICIENT to delete gen1. It describes gen2 only as of gen2ls's final
// recheck; a saved result goes stale the moment gen2 changes. Deleting gen1
// also requires: gen2 writers paused; a fresh gen2ls and compare run while
// they are paused; manual verification of the space ids and entry counts;
// explicit owner approval; and the other site's rescue copy kept until all of
// that is verified.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rarebit-one/void-which-binds-go/device"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/client"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/custody"
)

func main() {
	err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr)
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "gen1ls:", err)
	var g gateError
	if errors.As(err, &g) {
		os.Exit(3)
	}
	os.Exit(1)
}

// gateError is a run that completed and wrote its outputs, but whose result
// must not be acted on: an incomplete listing, or no deletion-safe verdict.
type gateError struct{ msg string }

func (g gateError) Error() string { return g.msg }

const usage = `usage: gen1ls <spaces|list|gen2ls|compare|hash|gen2hash> [flags]   (gen1ls <cmd> -h for flags)`

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "spaces":
		return runSpaces(ctx, args[1:], stdout, stderr)
	case "list":
		return runList(ctx, args[1:], stderr, selectDeviceCustody)
	case "compare":
		return runCompare(args[1:], stdout, stderr)
	case "hash":
		return runHash(ctx, args[1:], stderr, selectDeviceCustody)
	case "gen2hash":
		return runGen2hash(ctx, args[1:], stdout, stderr, selectDeviceCustody)
	case "gen2ls":
		return runGen2ls(ctx, args[1:], stdout, stderr, selectDeviceCustody, time.Now)
	default:
		return errors.New(usage)
	}
}

// custodyFunc opens this machine's custody; tests substitute a fixture key.
type custodyFunc func(ctx context.Context, configPath, deviceDir string) (client.Custody, error)

// selectDeviceCustody is the vault CLI's device branch (internal/cli
// selectCustodyWith): the configured backend over the device directory.
func selectDeviceCustody(ctx context.Context, configPath, deviceDir string) (client.Custody, error) {
	cfg, err := config.LoadFromContext(ctx, configPath)
	if err != nil {
		return nil, err
	}
	if cfg.Vault.Unwrapper == custody.SealedFile {
		return nil, errors.New("the configured unwrapper is an executor's sealed file; gen1ls opens a device's custody only")
	}
	if deviceDir == "" {
		if deviceDir, err = device.DefaultDir(); err != nil {
			return nil, err
		}
	}
	opts, err := cli.DeviceCustodyOptions(cfg, deviceDir, os.Stderr)
	if err != nil {
		return nil, err
	}
	return custody.Select(opts)
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("gen1ls "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func required(fs *flag.FlagSet, names ...string) error {
	for _, n := range names {
		if fs.Lookup(n).Value.String() == "" {
			return fmt.Errorf("%s: --%s is required", fs.Name(), n)
		}
	}
	return nil
}

func runSpaces(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("spaces", stderr)
	db := fs.String("db", "", "the frozen heyarr.db")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(fs, "db"); err != nil {
		return err
	}
	st, err := openStore(ctx, *db)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	ss, err := st.spaces(ctx)
	if err != nil {
		return err
	}
	return writeJSON(stdout, ss)
}

func runList(ctx context.Context, args []string, stderr io.Writer, open custodyFunc) error {
	fs := newFlags("list", stderr)
	var (
		db        = fs.String("db", "", "the frozen heyarr.db")
		cas       = fs.String("cas", "", "the frozen CAS root (the directory holding blobs/blake3/…)")
		space     = fs.String("space", "", "the gen1 vault space id (from gen1ls spaces)")
		out       = fs.String("out", "", "where to write the gen1 listing (JSONL, created 0600, never overwritten)")
		statsOut  = fs.String("stats-out", "", "where to write the listing's stats and completeness gate (JSON, 0600); compare requires it")
		cfgPath   = fs.String("config", "", "heyarr config for the custody backend (default: as the heyarr CLI resolves it)")
		deviceDir = fs.String("device-dir", "", "this machine's device key directory (default: the platform default)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(fs, "db", "cas", "space", "out", "stats-out"); err != nil {
		return err
	}
	st, err := openStore(ctx, *db)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	cust, err := open(ctx, *cfgPath, *deviceDir)
	if err != nil {
		return fmt.Errorf("opening this device's custody: %w", err)
	}
	entries, stats, err := listSpace(ctx, st, *cas, *space, cust)
	if err != nil {
		return err
	}
	if err := writeJSONLFile(*out, entries); err != nil {
		return err
	}
	if err := writeJSONFile(*statsOut, stats); err != nil {
		return err
	}
	if err := writeJSON(stderr, stats); err != nil {
		return err
	}
	if !stats.Complete {
		return gateError{fmt.Sprintf("the gen1 listing is INCOMPLETE (%v); outputs are written for investigation, but no coverage verdict can rest on them", stats.IncompleteReasons)}
	}
	return nil
}

func runCompare(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("compare", stderr)
	var (
		gen1      = fs.String("gen1", "", "gen1ls list output (JSONL)")
		gen1Stats = fs.String("gen1-stats", "", "gen1ls list --stats-out (its completeness gate)")
		gen2      = fs.String("gen2", "", "an authoritative listing: live `mnemosyne vault ls <space> --json` output")
		gen2Live  = fs.String("gen2-live", "", "an authoritative listing: gen1ls gen2ls --out (with --gen2-live-stats); binds hashes to verified current manifests")
		gen2LiveS = fs.String("gen2-live-stats", "", "gen1ls gen2ls --stats-out (its completeness gate)")
		gen2Hash  = fs.String("gen2-hashes", "", "optional: gen1ls gen2hash output (bound only to manifests gen2ls verified)")
		gen2Index = fs.String("gen2-index", "", "optional: the gen2 sync daemon's vault-index.json (provisional hashes)")
		gen2Drive = fs.String("gen2-drive", "", "optional: the gen2 sync daemon's vault-index.drive.json (provisional hashes; a stand-in listing that yields no verdict)")
		gen2Space = fs.String("gen2-space", "", "the gen2 space id --gen2-drive must be bound to")
		gen1Index = fs.String("gen1-index", "", "optional: the gen1 sync daemon's vault-index.json, if it survived")
		gen1Hash  = fs.String("gen1-hashes", "", "optional: gen1ls hash output (JSONL)")
		outDir    = fs.String("out-dir", "", "a new directory for report.json, entries.jsonl, unresolved.jsonl and restore.jsonl")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(fs, "gen1", "gen1-stats", "out-dir"); err != nil {
		return err
	}
	if *gen2 == "" && *gen2Live == "" && *gen2Drive == "" {
		return errors.New("compare: --gen2-live (gen2ls) or --gen2 (live vault ls --json) is required for a verdict; --gen2-drive alone gives a preview only")
	}
	if (*gen2Live == "") != (*gen2LiveS == "") {
		return errors.New("compare: --gen2-live and --gen2-live-stats go together")
	}
	var in compareInput
	var err error
	if in.Gen1, err = readJSONL[entry](*gen1); err != nil {
		return err
	}
	var stats listStats
	if err := readJSONFile(*gen1Stats, &stats); err != nil {
		return err
	}
	stats.gate() // recompute: the file is evidence, not authority
	in.Gen1Stats = &stats
	if *gen2 != "" {
		if err := readJSONFile(*gen2, &in.Gen2); err != nil {
			return err
		}
	}
	if *gen2Live != "" {
		if in.Gen2Live, err = readJSONL[gen2Record](*gen2Live); err != nil {
			return err
		}
		var gs gen2Stats
		if err := readJSONFile(*gen2LiveS, &gs); err != nil {
			return err
		}
		gs.gate() // recompute: the file is evidence, not authority
		in.Gen2LiveStats = &gs
		if *gen2 != "" {
			if err := crossCheckListings(in.Gen2Live, in.Gen2); err != nil {
				return err
			}
		}
	}
	if *gen2Hash != "" {
		if in.Gen2Bound, err = readJSONL[hashRecord](*gen2Hash); err != nil {
			return err
		}
	}
	if *gen2Drive != "" {
		b, err := os.ReadFile(*gen2Drive) // #nosec G304 -- an input file the operator named
		if err != nil {
			return err
		}
		if in.Gen2Drive, err = gen2DriveEntries(b, *gen2Space); err != nil {
			return fmt.Errorf("%s: %w", *gen2Drive, err)
		}
	}
	for _, ix := range []struct {
		path string
		dst  *[]indexEntry
	}{{*gen2Index, &in.Gen2Index}, {*gen1Index, &in.Gen1Index}} {
		if ix.path == "" {
			continue
		}
		var f indexFile
		if err := readJSONFile(ix.path, &f); err != nil {
			return err
		}
		*ix.dst = f.Entries
	}
	if *gen1Hash != "" {
		if in.Gen1Hashes, err = readJSONL[hashRecord](*gen1Hash); err != nil {
			return err
		}
	}
	results, sum := compare(in)
	restore := restoreList(results)
	sum.RestoreBlobs = len(restore)
	for _, r := range restore {
		if r.Absent {
			sum.RestoreMissing++
		}
	}
	var queued []result
	for _, r := range results {
		if unresolvedOrQueued(r) {
			queued = append(queued, r)
		}
	}
	if err := os.Mkdir(*outDir, 0o700); err != nil {
		return fmt.Errorf("--out-dir must not exist yet: %w", err)
	}
	if err := writeJSONLFile(filepath.Join(*outDir, "entries.jsonl"), results); err != nil {
		return err
	}
	if err := writeJSONLFile(filepath.Join(*outDir, "restore.jsonl"), restore); err != nil {
		return err
	}
	if err := writeJSONLFile(filepath.Join(*outDir, "unresolved.jsonl"), queued); err != nil {
		return err
	}
	if err := writeJSONFile(filepath.Join(*outDir, "report.json"), sum); err != nil {
		return err
	}
	if err := writeJSON(stdout, sum); err != nil {
		return err
	}
	if !sum.DeletionSafe {
		return gateError{fmt.Sprintf("verdict %q: NOT deletion-safe (resolved %d, needs attention %d, unresolved %d of %d live gen1 entries)",
			sum.Verdict, sum.Resolved.Count, sum.NeedsAttention.Count, sum.Unresolved.Count, sum.Gen1Live)}
	}
	return nil
}

func runHash(ctx context.Context, args []string, stderr io.Writer, open custodyFunc) error {
	fs := newFlags("hash", stderr)
	var (
		db        = fs.String("db", "", "the frozen heyarr.db")
		cas       = fs.String("cas", "", "the frozen CAS root")
		space     = fs.String("space", "", "the gen1 vault space id")
		in        = fs.String("in", "", "compare's unresolved.jsonl; only entries queued for a gen1 hash are read")
		out       = fs.String("out", "", "where to write the hashes (JSONL, created 0600)")
		cfgPath   = fs.String("config", "", "heyarr config for the custody backend")
		deviceDir = fs.String("device-dir", "", "this machine's device key directory")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := required(fs, "db", "cas", "space", "in", "out"); err != nil {
		return err
	}
	queued, err := readJSONL[result](*in)
	if err != nil {
		return err
	}
	want, skipped := gen1HashQueue(queued)
	st, err := openStore(ctx, *db)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	cust, err := open(ctx, *cfgPath, *deviceDir)
	if err != nil {
		return fmt.Errorf("opening this device's custody: %w", err)
	}
	fmt.Fprintf(stderr, "decrypting the content of %d entries to hash it (in memory only); %d not queued for a gen1 hash, skipped\n", len(want), skipped)
	recs, errs := hashEntries(ctx, st, *cas, *space, cust, want)
	for _, e := range errs {
		fmt.Fprintln(stderr, "hash:", e)
	}
	if err := writeJSONLFile(*out, recs); err != nil {
		return err
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d of %d entries could not be hashed", len(errs), len(want))
	}
	return nil
}

func writeJSONFile(path string, v any) error {
	f, err := createPrivate(path)
	if err != nil {
		return err
	}
	if err := writeJSON(f, v); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// createPrivate creates path owner-only and refuses to replace anything: the
// outputs hold plaintext paths.
func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- an output path the operator named; O_EXCL never replaces a file
}

func writeJSONLFile[T any](path string, items []T) error {
	f, err := createPrivate(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, it := range items {
		if err := enc.Encode(it); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func readJSONFile(path string, v any) error {
	b, err := os.ReadFile(path) // #nosec G304 -- an input file the operator named
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func readJSONL[T any](path string) ([]T, error) {
	f, err := os.Open(path) // #nosec G304 -- an input file the operator named
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []T
	dec := json.NewDecoder(f)
	for {
		var v T
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, v)
	}
}
