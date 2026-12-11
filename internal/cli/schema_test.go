package cli

import (
	"testing"

	"github.com/spf13/cobra"
)

// The Mnemosyne binary's commands compare against the personal profile's
// schema, and heyarr's against the legacy chain (#975). Both are the legacy
// chain until the switch, so this pins the wiring, not the outcome.
func TestEachBinaryNamesItsProfile(t *testing.T) {
	if !Mnemosyne.Personal || Heyarr.Personal {
		t.Errorf("Mnemosyne.Personal = %v, Heyarr.Personal = %v; want true, false", Mnemosyne.Personal, Heyarr.Personal)
	}
	var seen Options
	NewRoot(Options{}, Mnemosyne, func(opts Options, _ *string) []*cobra.Command { seen = opts; return nil })
	if !seen.personal {
		t.Error("NewRoot did not hand the Mnemosyne binary's commands the personal profile")
	}
}
