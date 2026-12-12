package agent

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/sudosylabs/execenv"
	guestv1 "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
)

func TestThawSynchronizesWallClockBeforeReopening(t *testing.T) {
	s := &server{frozen: true}
	var clock time.Time
	failed := true
	s.setClock = func(now time.Time) error {
		if !s.frozen {
			t.Fatal("clock adjusted after reopening")
		}
		if failed {
			return execenv.ErrUnavailable
		}
		clock = now
		return nil
	}
	req := connect.NewRequest(&guestv1.ThawRequest{})
	if _, err := s.Thaw(t.Context(), req); err == nil || !s.frozen {
		t.Fatal("missing timestamp reopened guest")
	}
	want := time.Date(2030, 1, 1, 1, 2, 3, 400, time.UTC)
	req.Msg.HostTime = timestamppb.New(want)
	if _, err := s.Thaw(t.Context(), req); err == nil || !s.frozen {
		t.Fatal("clock failure reopened guest")
	}
	failed = false
	if _, err := s.Thaw(t.Context(), req); err != nil || s.frozen || !clock.Equal(want) {
		t.Fatalf("thaw: %v, frozen %v, clock %v", err, s.frozen, clock)
	}
	// Replaying a successful call cannot wind the running clock back.
	req.Msg.HostTime = timestamppb.New(want.Add(-time.Hour))
	if _, err := s.Thaw(t.Context(), req); err != nil || !clock.Equal(want) {
		t.Fatalf("replayed clock: %v, %v", clock, err)
	}
}
