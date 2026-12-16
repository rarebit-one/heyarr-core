package resources

import (
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/domain/playback"
)

func TestRendererMatroskaOffer(t *testing.T) {
	t.Parallel()
	const short = "http-get:*:video/x-mkv:*"
	const long = "http-get:*:video/x-matroska:*"
	for _, tc := range []struct{ name, sink, source, offer, file string }{
		{"short only", short, "video/x-matroska", "video/x-mkv", "stream.mkv"},
		{"both", short + "," + long, "video/x-matroska", "video/x-matroska", "stream.mkv"},
		{"no declaration", "", "video/x-matroska", "video/x-matroska", "stream.mkv"},
		{"native alias", short, "video/x-mkv", "video/x-mkv", "stream.mkv"},
		{"non HTTP", "rtsp-rtp-udp:*:video/x-mkv:*", "video/x-matroska", "video/x-matroska", "stream.mkv"},
		{"mp4", short, "video/mp4", "video/mp4", "stream.mp4"},
		{"audio", short, "audio/mpeg", "audio/mpeg", "stream.mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			profile := playback.ProfileFromProtocolInfo(tc.sink)
			offer := rendererMIME(tc.source, profile.PreferMKVMIME)
			if offer != tc.offer || renderFilename(offer) != tc.file {
				t.Fatalf("got %q %q, want %q %q", offer, renderFilename(offer), tc.offer, tc.file)
			}
		})
	}
}
