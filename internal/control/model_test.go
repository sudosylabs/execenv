package control

import (
	"errors"
	"testing"

	"github.com/sudosylabs/execenv"
)

// The independent model admits only increasing revisions, exact retries,
// and a fresh epoch following replacement. Failed effects keep their fence.
func FuzzCommandReplay(f *testing.F) {
	f.Add([]byte{1, 1, 17, 34, 2, 0x83, 3, 68, 4, 0xff, 1})
	f.Add([]byte{0x81, 1, 1, 2, 0x23, 3, 4, 0xff, 1})
	f.Fuzz(func(t *testing.T, seq []byte) {
		s := New("grant")
		old, _ := s.Peek()
		for _, x := range seq[:min(len(seq), 512)] {
			if x == 0xff {
				s = New("grant")
				old, _ = s.Peek()
				continue
			}
			req := execenv.ControlRequest{Fence: old.Fence, State: []execenv.ControlState{execenv.ControlRunning, execenv.ControlFrozen, execenv.ControlRevoked, execenv.ControlRunning}[(x>>4)&3]}
			req.Fence.FenceRevision = uint64(x&15) + 1
			if x&64 != 0 {
				req.Fence.EnvironmentEpoch = "stale"
			}
			same := req.Fence == old.Fence && req.State == old.State
			effect := false
			got, err := s.Execute(t.Context(), req, func() error {
				effect = true
				if x&128 != 0 {
					return execenv.ErrUnavailable
				}
				return nil
			})
			permitted := req.Fence.EnvironmentEpoch == s.Epoch() && (same || old.State != execenv.ControlRevoked && req.Fence.FenceRevision > old.Fence.FenceRevision)
			shouldRun := permitted && !(same && old.Confirmed)
			if effect != shouldRun {
				t.Fatalf("admission mismatch for command %d", x)
			}
			if shouldRun {
				old = execenv.ControlReceipt{State: req.State, Fence: req.Fence, Confirmed: x&128 == 0}
			}
			if got != old || (err == nil) != (permitted && old.Confirmed) {
				t.Fatalf("receipt mismatch after command %d", x)
			}
			if !old.Confirmed && old.State != execenv.ControlRevoked {
				if err := s.Run(t.Context(), old.Fence, func() error { t.Fatal("unconfirmed fence ran"); return nil }); !errors.Is(err, execenv.ErrFrozen) {
					t.Fatal(err)
				}
			}
		}
	})
}
