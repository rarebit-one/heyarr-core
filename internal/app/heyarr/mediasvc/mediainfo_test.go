package mediasvc

import (
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/media"
)

// mediaInfo, the mapping heyarr's service reports its resolved toolchain
// through, lists every tool, available or not (ADR-0023, #959): a node with
// none still lists ffprobe, ffmpeg and pdftoppm, each saying it is unavailable
// and why. That the endpoint carries it is the controller's test
// (TestSystemReportsTheServicesMediaToolchain).
func TestHeyarrReportsEveryMediaToolEvenWhenAbsent(t *testing.T) {
	t.Parallel()
	tc, err := media.Resolve(t.Context(), media.NoToolchain())
	if err != nil {
		t.Fatal(err)
	}
	info := mediaInfo(tc)
	if len(info) != 3 {
		t.Fatalf("reported %d tools, want 3: %+v", len(info), info)
	}
	seen := map[string]bool{}
	for _, tool := range info {
		seen[tool.Name] = true
		if tool.Available {
			t.Errorf("%s reported available on a node with no toolchain", tool.Name)
		}
		if tool.Detail == "" {
			t.Errorf("%s gives no reason it is unavailable", tool.Name)
		}
	}
	for _, name := range []string{"ffprobe", "ffmpeg", "pdftoppm"} {
		if !seen[name] {
			t.Errorf("%s not reported", name)
		}
	}
}
