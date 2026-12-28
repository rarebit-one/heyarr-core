package mediaworker

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/providers/httpjson"
	"github.com/rarebit-one/heyarr-core/internal/providers/musicbrainz"
	"github.com/rarebit-one/heyarr-core/internal/worker"
	"github.com/rarebit-one/void-which-binds-go/hashing"
)

type albumResolver struct {
	cat     *catalog.Catalog
	store   *cas.FS
	client  *musicbrainz.Client
	fetcher ArtworkFetcher
}

// AlbumHandler resolves a recording against its embedded tags and lookup results.
func AlbumHandler(cat *catalog.Catalog, store *cas.FS, client *musicbrainz.Client, fetcher ArtworkFetcher) worker.HandlerFunc {
	return albumResolver{cat: cat, store: store, client: client, fetcher: fetcher}.handle
}

func (r albumResolver) handle(ctx context.Context, job jobs.Job) error {
	e, err := worker.DecodePayload[catalog.AlbumEvidence](job)
	if err != nil {
		return err
	}
	id, err := r.cat.AlbumRecordingID(ctx, e)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	hash, err := hashing.Parse(e.MatchedDigest)
	if err != nil {
		return err
	}
	path, err := r.store.LocalPath(ctx, hash)
	if err != nil {
		return fmt.Errorf("%w: opening recording: %w", jobs.ErrTransient, err)
	}
	tags := inspectAlbum(ctx, path)
	if tags.probeErr != nil {
		// A lookup cannot establish a final result until the preferred
		// source has been inspected successfully.
		a := catalog.AlbumCandidate{
			AlbumEvidence: e, MetadataVersion: catalog.AlbumMetadataVersion,
			SourceKind: "embedded", Resolution: "unresolved",
			Provenance: "embedded_cover=" + tags.coverStatus + " lookup=deferred",
		}
		if err := r.cat.InsertAlbumCandidate(ctx, a); err != nil {
			return err
		}
		return fmt.Errorf("%w: inspecting recording: %w", jobs.ErrTransient, tags.probeErr)
	}
	lookup, cancel := context.WithTimeout(ctx, 20*time.Second)
	releases, lookupErr := r.client.RecordingAlbums(lookup, id)
	cancel()
	a := catalog.AlbumCandidate{AlbumEvidence: e, MetadataVersion: catalog.AlbumMetadataVersion, SourceKind: "exact_recording", Resolution: "unresolved"}
	status := "embedded_cover=" + tags.coverStatus
	if len(releases) == 0 {
		outcome := "miss"
		if lookupErr != nil {
			outcome = albumFailure(ctx, lookupErr, "error")
			if ctx.Err() != nil {
				return fmt.Errorf("%w: lookup=cancelled: %w", jobs.ErrTransient, ctx.Err())
			}
		}
		a.Provenance = status + " lookup=" + outcome
		a.AuthoritativeNegative = lookupErr == nil
		if !tags.compilation && (tags.facts != (catalog.AlbumCandidate{}) || len(tags.art) > 0) {
			local := tags.facts
			local.AlbumEvidence = e
			local.MetadataVersion = catalog.AlbumMetadataVersion
			local.SourceKind = "embedded"
			local.Resolution = "provisional"
			local.Provenance = a.Provenance
			if err := r.record(ctx, local, tags.art); err != nil {
				return err
			}
		}
		if err := r.cat.InsertAlbumCandidate(ctx, a); err != nil {
			return err
		}
		if lookupErr != nil {
			return fmt.Errorf("%w: %w", jobs.ErrTransient, lookupErr)
		}
		return nil
	}
	chosen, keep := chooseAlbum(tags, releases)
	a.AlbumName, a.AlbumArtist, a.Year = chosen.Title, chosen.Artist, chosen.Year
	a.ReleaseID, a.ReleaseGroupID = chosen.ID, chosen.GroupID
	a.Disc, a.Position, a.TotalTracks = chosen.Disc, chosen.Position, chosen.TotalTracks
	a.Resolution = "resolved"
	if keep {
		f := tags.facts
		a.SourceKind = "embedded"
		a.AlbumName = cmp.Or(f.AlbumName, a.AlbumName)
		a.AlbumArtist = cmp.Or(f.AlbumArtist, a.AlbumArtist)
		a.Year = cmp.Or(f.Year, a.Year)
		a.ReleaseGroupID = cmp.Or(a.ReleaseGroupID, f.ReleaseGroupID)
		a.Disc = cmp.Or(f.Disc, a.Disc)
		a.Position = cmp.Or(f.Position, a.Position)
		a.TotalTracks = cmp.Or(f.TotalTracks, a.TotalTracks)
	} else if tags.facts.AlbumName != "" || tags.facts.ReleaseID != "" || tags.compilation {
		tags.art = nil
		status += " tags=rejected"
	}
	var coverErr error
	art := tags.art
	if len(art) == 0 {
		var remote string
		art, remote, coverErr = r.front(ctx, chosen)
		if coverErr != nil && ctx.Err() != nil {
			return fmt.Errorf("%w: archive_cover=cancelled: %w", jobs.ErrTransient, ctx.Err())
		}
		status += " archive_cover=" + remote
	}
	a.Provenance = status + " lookup=matched"
	if err := r.record(ctx, a, art); err != nil {
		return err
	}
	if coverErr != nil {
		return fmt.Errorf("%w: %w", jobs.ErrTransient, coverErr)
	}
	return nil
}

func (r albumResolver) record(ctx context.Context, a catalog.AlbumCandidate, data []byte) error {
	if len(data) == 0 {
		return r.cat.InsertAlbumCandidate(ctx, a)
	}
	// The generic blob route serves any digest in the media CAS. Stage
	// covers outside its blob tree, including before the catalog commit
	// and if the source becomes stale during resolution.
	covers, err := cas.OpenFS(filepath.Join(r.store.Root(), "album-covers"))
	if err != nil {
		return err
	}
	// CAS errors can contain the full digest in a filesystem path.
	desc, err := covers.Put(ctx, bytes.NewReader(data))
	if err != nil {
		return errors.New("writing private album cover failed")
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return r.cat.InsertAlbumCandidateWithCover(ctx, a, catalog.FetchedArtwork{BlobHash: desc.Hash.String(), Size: desc.Size, MIME: "image/" + format}, data)
}

// Check the parent first. Its deadline can end the request before the
// lookup budget or the artwork client's timeout expires.
func albumFailure(parent context.Context, err error, fallback string) string {
	var he *httpjson.Error
	var ne net.Error
	switch {
	case parent.Err() != nil || errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &he):
		switch {
		case he.Status == http.StatusRequestTimeout:
			return "timeout"
		case he.Status == http.StatusTooManyRequests:
			return "rate_limited"
		case he.Status >= 500 && he.Status < 600:
			return "server_error"
		case he.Status >= 400 && he.Status < 500:
			return "client_error"
		}
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return fallback
}

func (r albumResolver) front(ctx context.Context, a musicbrainz.RecordingAlbum) ([]byte, string, error) {
	body, _, err := r.fetcher.Fetch(ctx, a.FrontCover())
	if err != nil {
		class := albumFailure(ctx, err, "error")
		if class == "client_error" {
			return nil, "unavailable", nil
		}
		return nil, class, err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxArtworkBytes))
	if err != nil {
		return nil, albumFailure(ctx, err, "unreadable"), err
	}
	if status := checkAlbumArt(data); status != "usable" {
		return nil, status, nil
	}
	return data, "usable", nil
}

// Prefer a non-compilation release ID, then album and album artist,
// then official studio albums/singles, other releases, compilations.
// Within each tier choose earliest known date then lexical release UUID.
// The remaining fields order inconsistent duplicates of the same UUID.
func chooseAlbum(t albumTags, rs []musicbrainz.RecordingAlbum) (musicbrainz.RecordingAlbum, bool) {
	f := t.facts
	// A known compilation UUID disqualifies the whole tag set, even
	// when another release has exactly the same album and artist.
	if f.ReleaseID != "" && slices.ContainsFunc(rs, func(a musicbrainz.RecordingAlbum) bool {
		return a.ID == f.ReleaseID && a.Compilation
	}) {
		t.compilation = true
	}
	rank := func(a musicbrainz.RecordingAlbum) int {
		sameID := f.ReleaseID != "" && f.ReleaseID == a.ID
		sameName := strings.EqualFold(f.AlbumName, a.Title) && (f.AlbumArtist == "" || strings.EqualFold(f.AlbumArtist, a.Artist))
		// Compilation tags disqualify embedded evidence, not a studio
		// release independently classified by the recording lookup.
		if a.Compilation {
			return 4
		}
		if !t.compilation {
			if sameID {
				return 0
			}
			if sameName {
				return 1
			}
		}
		if a.Studio {
			return 2
		}
		return 3
	}
	best := slices.MinFunc(rs, func(a, b musicbrainz.RecordingAlbum) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(cmp.Or(a.Date, "~"), cmp.Or(b.Date, "~")), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.GroupID, b.GroupID), cmp.Compare(a.Title, b.Title), cmp.Compare(a.Artist, b.Artist),
			cmp.Compare(a.Disc, b.Disc), cmp.Compare(a.Position, b.Position), cmp.Compare(a.TotalTracks, b.TotalTracks))
	})
	// Partial matches support the selected release without changing its rank.
	matches := f.AlbumName != "" && strings.EqualFold(f.AlbumName, best.Title) ||
		f.AlbumArtist != "" && strings.EqualFold(f.AlbumArtist, best.Artist) ||
		f.Position > 0 && f.Position == best.Position ||
		f.Year > 0 && f.Year == best.Year
	return best, rank(best) < 2 || !t.compilation && !best.Compilation && matches
}

// restoreAlbumCovers rebuilds a missing private CAS after control restore.
// Seek one distinct digest at a time so a normal restart reads only the
// covering index, and never hold a database reader across filesystem I/O.
func restoreAlbumCovers(ctx context.Context, db *sql.DB, store *cas.FS) error {
	covers, err := cas.OpenFS(filepath.Join(store.Root(), "album-covers"))
	if err != nil {
		return err
	}
	var cursor string
	for {
		err := db.QueryRowContext(ctx, `SELECT digest FROM music_album_private_covers
			WHERE digest > ? ORDER BY digest LIMIT 1`, cursor).Scan(&cursor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		hash, err := hashing.Parse(cursor)
		if err != nil {
			return errors.New("invalid private album cover digest")
		}
		ok, err := covers.Has(ctx, hash)
		if err != nil {
			return errors.New("checking private album cover failed")
		}
		if ok {
			continue
		}
		var data []byte
		err = db.QueryRowContext(ctx, `SELECT recovery_bytes FROM music_album_private_covers
			WHERE digest = ? LIMIT 1`, cursor).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			continue // The last candidate disappeared during the scan.
		}
		if err != nil {
			return err
		}
		if _, err := covers.PutExpecting(ctx, bytes.NewReader(data), hash); err != nil {
			return errors.New("restoring private album cover failed")
		}
	}
}
