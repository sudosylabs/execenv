package isolated

import (
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/control"
)

// Lose runs stop before the control publishes the loss. A hub snapshot taken
// in between must still list the grant as lost: a watched grant missing from
// the snapshot ends its watch as revoked, and GrantLost never arrives.
func TestInfoReportsLossBeforeTheControlPublishesIt(t *testing.T) {
	// The state stop(ErrLost) leaves under e.mu.
	e := &environment{id: "g", control: control.New("g"), revoked: true, lost: true}
	if _, lost := e.control.Peek(); lost {
		t.Fatal("the control published the loss; the test no longer covers the window")
	}
	info, listed := e.info()
	if !listed || info.State != execenv.GrantLost {
		t.Fatalf("info() = %v, listed %v; want GrantLost", info.State, listed)
	}
}
