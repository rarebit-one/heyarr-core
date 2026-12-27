package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
)

type albumTags struct {
	facts       catalog.AlbumCandidate
	compilation bool
	art         []byte
	coverStatus string
	probeErr    error
}

func albumNumber(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return max(0, n)
}

func parseAlbumTags(tags map[string]string) albumTags {
	// Some containers differ only by tag spelling. Resolve aliases in a
	// stable order even if both spellings occur.
	normalized := make(map[string]string)
	fold := strings.NewReplacer("_", "", " ", "", "-", "")
	for _, k := range slices.Sorted(maps.Keys(tags)) {
		key := fold.Replace(strings.ToLower(k))
		if normalized[key] == "" {
			normalized[key] = strings.TrimSpace(tags[k])
		}
	}
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := normalized[k]; v != "" {
				return v
			}
		}
		return ""
	}
	track, total, _ := strings.Cut(get("track", "tracknumber"), "/")
	disc, _, _ := strings.Cut(get("disc", "discnumber"), "/")
	year, _, _ := strings.Cut(get("date", "year"), "-")
	if total == "" {
		total = get("tracktotal", "totaltracks")
	}
	flag := strings.ToLower(get("compilation", "cpil"))
	return albumTags{
		compilation: flag == "1" || flag == "true" || flag == "yes" || strings.Contains(strings.ToLower(get("musicbrainzalbumtype", "releasetype")), "compilation"),
		facts: catalog.AlbumCandidate{
			AlbumName: get("album"), AlbumArtist: get("albumartist"), Year: albumNumber(year),
			ReleaseID: strings.ToLower(get("musicbrainzalbumid", "musicbrainzreleaseid")), ReleaseGroupID: strings.ToLower(get("musicbrainzreleasegroupid")),
			Disc: albumNumber(disc), Position: albumNumber(track), TotalTracks: albumNumber(total),
		},
		coverStatus: "missing",
	}
}

// limitedOutput stops the command once its output exceeds the budget.
type limitedOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		b.overflow = true
		return 0, io.ErrShortWrite
	}
	return b.buf.Write(p)
}

func inspectAlbum(ctx context.Context, path string) albumTags {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var probe struct {
		Format  struct{ Tags map[string]string }
		Streams []struct {
			Index       int
			Disposition struct {
				Attached int `json:"attached_pic"`
			}
			Tags struct{ Comment, Title string }
		}
	}
	var output limitedOutput
	output.limit = 1 << 20
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-show_entries", "format_tags:stream=index:stream_disposition=attached_pic:stream_tags=comment,title", "-of", "json", path) // #nosec G204 -- CAS path derived from a parsed digest
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		if output.overflow {
			return albumTags{coverStatus: "probe_oversized"}
		}
		return albumTags{coverStatus: "probe_failed", probeErr: err}
	}
	if err := json.Unmarshal(output.buf.Bytes(), &probe); err != nil {
		return albumTags{coverStatus: "probe_failed", probeErr: err}
	}
	t := parseAlbumTags(probe.Format.Tags)
	for _, s := range probe.Streams {
		if s.Disposition.Attached == 0 {
			continue
		}
		label := strings.ToLower(s.Tags.Comment + " " + s.Tags.Title)
		if strings.Contains(label, "back") || !strings.Contains(label, "front") {
			continue
		}
		output.buf.Reset()
		output.overflow = false
		output.limit = maxArtworkBytes
		cmd = exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-protocol_whitelist", "file", "-i", path, "-map", "0:"+strconv.Itoa(s.Index), "-frames:v", "1", "-c:v", "copy", "-f", "image2pipe", "pipe:1") // #nosec G204 -- CAS path and numeric stream index
		cmd.Stdout = &output
		if err := cmd.Run(); err != nil {
			t.coverStatus = "malformed"
			if output.overflow {
				t.coverStatus = "oversized"
			} else if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() < 0 || ctx.Err() != nil {
				return albumTags{coverStatus: "extraction_failed", probeErr: err}
			}
			continue
		}
		t.coverStatus = checkAlbumArt(output.buf.Bytes())
		if t.coverStatus == "usable" {
			t.art = output.buf.Bytes()
			break
		}
	}
	return t
}

func checkAlbumArt(data []byte) string {
	if len(data) >= maxArtworkBytes {
		return "oversized"
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return "malformed"
	}
	if cfg.Width > maxThumbnailDimension || cfg.Height > maxThumbnailDimension || cfg.Width > maxThumbnailPixels/cfg.Height {
		return "oversized"
	}
	if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
		return "malformed"
	}
	return "usable"
}
