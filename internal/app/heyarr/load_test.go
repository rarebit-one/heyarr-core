package heyarr

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/testutil/rolelog"
)

// The providers block left config.Validate for heyarr's own loader (#959), so
// config does not link the provider registry into Mnemosyne. heyarr must
// still refuse a bad block before anything starts, on every path that loads:
// Load itself, the roles, and a CLI subcommand through the root's Loader.
func TestHeyarrStillRefusesABadProvidersBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heyarr.yaml")
	if err := os.WriteFile(path, []byte("providers:\n  - name: broken\n    type: no-such-kind\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(path); err == nil || !strings.HasPrefix(err.Error(), "config: ") {
		t.Fatalf("Load = %v, want a config: error naming the provider", err)
	}

	for _, args := range [][]string{{"all"}, {"config", "print"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out bytes.Buffer
			stderr := &rolelog.Buffer{}
			cmd := NewRootCommand(cli.Options{Stdout: &out, Stderr: stderr, ShutdownGrace: 2 * time.Second})
			cmd.SetArgs(append([]string{"--config", path}, args...))
			if err := cmd.ExecuteContext(context.Background()); err == nil {
				t.Fatalf("heyarr %s accepted a provider of an unknown kind", strings.Join(args, " "))
			}
			if strings.Contains(stderr.String(), "heyarr starting") {
				t.Error("the process logged a startup line before rejecting the configuration")
			}
		})
	}
}

// A valid block still loads through heyarr's loader.
func TestHeyarrLoadsAValidProvidersBlock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heyarr.yaml")
	body := "providers:\n  - name: aggregator\n    type: prowlarr\n    endpoint: http://localhost:9696\n    api_key: key\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].Name != "aggregator" {
		t.Fatalf("providers = %+v", cfg.Providers)
	}
}
