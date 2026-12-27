package musicbrainz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/rarebit-one/heyarr-core/internal/domain/secret"
	"github.com/rarebit-one/heyarr-core/internal/providers/httpjson"
)

// RecordingAlbum describes one appearance of the exact recording.
type RecordingAlbum struct {
	ID, GroupID, Title, Artist, Date  string
	Year, Disc, Position, TotalTracks int
	Studio, Compilation               bool
}

// FrontCover uses the same Archive endpoint as album enrichment.
func (a RecordingAlbum) FrontCover() secret.Value {
	return secret.Value(fmt.Sprintf("%s/%s/front", coverArtBase, a.ID))
}

type recordingEdition struct {
	release
	Status string
	Group  struct {
		ID        string
		Primary   string   `json:"primary-type"`
		Secondary []string `json:"secondary-types"`
	} `json:"release-group"`
	Media []struct {
		Position int
		Count    int `json:"track-count"`
		Tracks   []struct {
			Position  int
			Recording struct{ ID string }
		}
	}
}

// RecordingAlbums uses the configured client's ordinary limited round trip.
// Unlike discovery this needs release groups and the recording's track slots.
// A 404 or an explicitly empty list is a definitive miss. A malformed or
// mismatched response must never become a permanent negative.
func (c *Client) RecordingAlbums(ctx context.Context, id string) ([]RecordingAlbum, error) {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != strings.ToLower(id) {
		return nil, errors.New("invalid recording UUID")
	}
	var result struct {
		ID       string
		Releases []recordingEdition
	}
	path := fmt.Sprintf("%s/recording/%s?fmt=json&inc=releases+release-groups+media+artist-credits", c.endpoint, parsed)
	if err := c.get(ctx, path, "recording albums", &result); err != nil {
		var he *httpjson.Error
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	if !strings.EqualFold(result.ID, id) || result.Releases == nil {
		return nil, errors.New("invalid recording album response")
	}
	var out []RecordingAlbum
	for _, r := range result.Releases {
		rid, err := uuid.Parse(r.ID)
		if err != nil || strings.TrimSpace(r.Title) == "" {
			continue
		}
		a := RecordingAlbum{ID: rid.String(), GroupID: r.Group.ID, Title: strings.TrimSpace(r.Title), Artist: r.artistName(), Date: r.Date, Year: max(0, releaseYear(r.Date))}
		a.Studio = strings.EqualFold(r.Status, "Official") && (strings.EqualFold(r.Group.Primary, "Album") || strings.EqualFold(r.Group.Primary, "Single")) && len(r.Group.Secondary) == 0
		for _, kind := range r.Group.Secondary {
			if strings.EqualFold(kind, "Compilation") {
				a.Compilation = true
			}
		}
		// Recording lookups return only matching tracks, sometimes without a
		// nested recording. If repeated, keep the first disc and position.
		for _, m := range r.Media {
			for _, track := range m.Tracks {
				if track.Recording.ID != "" && !strings.EqualFold(track.Recording.ID, id) {
					continue
				}
				if m.Position > 0 && track.Position > 0 && (a.Disc == 0 || m.Position < a.Disc || m.Position == a.Disc && track.Position < a.Position) {
					a.Disc, a.Position = m.Position, track.Position
				}
			}
			a.TotalTracks += max(0, m.Count)
		}
		out = append(out, a)
	}
	if len(out) == 0 && len(result.Releases) != 0 {
		return nil, errors.New("no valid recording releases")
	}
	return out, nil
}
