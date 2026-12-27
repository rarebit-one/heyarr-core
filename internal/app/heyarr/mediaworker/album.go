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
	"net/http"
	"path/filepath"
	"slices"
	"strings"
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
			outcome = "error"
			if errors.Is(lookupErr, context.DeadlineExceeded) {
				outcome = "timeout"
			}
		}
		a.Provenance = status + " lookup=" + outcome
		a.AuthoritativeNegative = lookupErr == nil
		if !tags.compilation && (tags.facts.AlbumName != "" || len(tags.art) > 0) {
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
	desc, err := covers.Put(ctx, bytes.NewReader(data))
	if err != nil {
		return err
	}
	_, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return err
	}
	return r.cat.InsertAlbumCandidateWithCover(ctx, a, catalog.FetchedArtwork{BlobHash: desc.Hash.String(), Size: desc.Size, MIME: "image/" + format})
}

func (r albumResolver) front(ctx context.Context, a musicbrainz.RecordingAlbum) ([]byte, string, error) {
	body, _, err := r.fetcher.Fetch(ctx, a.FrontCover())
	if err != nil {
		var he *httpjson.Error
		if errors.As(err, &he) && he.Status < 500 && he.Status != http.StatusTooManyRequests && he.Status != http.StatusRequestTimeout {
			return nil, "unavailable", nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "timeout", err
		}
		return nil, "error", err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxArtworkBytes))
	if err != nil {
		return nil, "unreadable", err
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
		sameID := f.ReleaseID == a.ID
		sameName := strings.EqualFold(f.AlbumName, a.Title) && (f.AlbumArtist == "" || strings.EqualFold(f.AlbumArtist, a.Artist))
		if a.Compilation || t.compilation && (sameID || f.ReleaseID == "" && sameName) {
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
	return best, rank(best) < 2
}
