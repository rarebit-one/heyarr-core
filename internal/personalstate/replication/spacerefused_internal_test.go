package replication

import (
	"fmt"
	"net/http"
	"testing"
)

// A 4xx about the space moves the reconcile on to the target's next space; an
// answer that speaks for the whole target (not you, not now, or a server
// failure) ends the pass for that target, as before (#1009).
func TestWhichAnswersRefuseOnlyTheSpace(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusBadRequest:            true, // the change itself, e.g. too large
		http.StatusNotFound:              true, // the target does not hold the space
		http.StatusConflict:              true, // key epoch, base or history
		http.StatusRequestEntityTooLarge: true,
		http.StatusUnauthorized:          false,
		http.StatusForbidden:             false,
		http.StatusRequestTimeout:        false,
		http.StatusTooManyRequests:       false,
		http.StatusInternalServerError:   false,
		http.StatusServiceUnavailable:    false,
	} {
		err := fmt.Errorf("pushing: %w", &postError{status: status, msg: "answer"})
		if got := spaceRefused(err); got != want {
			t.Errorf("status %d: spaceRefused = %v, want %v", status, got, want)
		}
	}
	if spaceRefused(fmt.Errorf("dial: connection refused")) {
		t.Error("a transport error counted as a refusal of one space")
	}
}
