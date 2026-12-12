package observations

import (
	"errors"
	"testing"

	"github.com/sudosylabs/execenv"
)

func captured(body string) Captured {
	return Captured{Event: execenv.ExecutionObservation{Fence: execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}, BasedOnWorkspaceCursor: 7, Operation: execenv.ObservationWriteFile, NodeIdentity: "node", Kind: execenv.ProjectionFile, Path: "file", ExpectedContentVersion: "v1"}, Content: blob(body)}
}
func TestRetainedContentSurvivesReplayUntilAcknowledged(t *testing.T) {
	log := New("grant", "epoch")
	one, two := captured("first"), captured("second")
	if err := log.Append([]Captured{one, two}); err != nil {
		t.Fatal(err)
	}
	page, err := log.Page(0, 128)
	if err != nil || len(page.Observations) != 2 {
		t.Fatalf("page: %+v %v", page, err)
	}
	for i, want := range []string{"first", "second"} {
		event := page.Observations[i]
		if event.HostSequence != uint64(i+1) || event.BasedOnWorkspaceCursor != 7 || event.ExpectedContentVersion != "v1" {
			t.Fatalf("lost original baseline: %+v", event)
		}
		_, body, err := log.Content(*event.Content)
		if err != nil || body != blob(want) {
			t.Fatalf("immutable event: %+v %v", body, err)
		}
	}
	reference := *page.Observations[0].Content
	page.Observations[0].Content.TransferID = "changed"
	replay, err := log.Page(0, 1)
	if err != nil || *replay.Observations[0].Content != reference {
		t.Fatal("page mutated retained envelope")
	}
	foreign := New("other", "epoch")
	if _, _, err := foreign.Content(reference); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("cross-grant reference: %v", err)
	}
	if err := log.Acknowledge(1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := log.Content(reference); !errors.Is(err, execenv.ErrConflict) {
		t.Fatalf("acknowledged bytes retained: %v", err)
	}
	if _, err := log.Page(0, 1); !errors.Is(err, execenv.ErrLagged) {
		t.Fatalf("missing prefix hidden: %v", err)
	}
	if err := log.Acknowledge(3); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatalf("future acknowledgement: %v", err)
	}
	if err := log.Acknowledge(1); err != nil {
		t.Fatal("acknowledgement retry failed")
	}
}
func TestCaptureValidationIsAtomicAndOverflowRetainsEvidence(t *testing.T) {
	log := New("grant", "epoch")
	bad := captured("bad")
	bad.Event.Fence.EnvironmentEpoch = "other"
	if err := log.Append([]Captured{captured("valid"), bad}); !errors.Is(err, execenv.ErrInvalid) {
		t.Fatal(err)
	}
	if log.cursor != 0 || len(log.events) != 0 {
		t.Fatal("partially appended invalid capture")
	}
	if err := log.Append([]Captured{captured("retained")}); err != nil {
		t.Fatal(err)
	}
	page, err := log.Page(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref := *page.Observations[0].Content
	over := make([]Captured, maxRetainedEvents)
	if err := log.Append(over); !errors.Is(err, execenv.ErrLagged) {
		t.Fatalf("unbounded retained events: %v", err)
	}
	_, body, err := log.Content(ref)
	if err != nil || body != blob("retained") {
		t.Fatal("overflow discarded unacknowledged evidence")
	}
	if _, err := log.Page(0, 1); err != nil {
		t.Fatal("overflow made retained prefix inaccessible")
	}
	if _, err := log.Page(1, 1); !errors.Is(err, execenv.ErrLagged) {
		t.Fatal("overflow not reported at end of prefix")
	}
}

func FuzzObservationCursors(f *testing.F) {
	f.Add([]byte{0, 0, 0, 4, 5, 6, 7, 8, 9, 10, 11, 12})
	f.Add([]byte{0, 1, 2, 255, 1, 7, 3, 1, 2, 4, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		log := New("grant", "epoch")
		var cursor, acked uint64
		for _, op := range data[:min(256, len(data))] {
			at := uint64(op>>2) % (cursor + 2)
			switch op % 3 {
			case 0:
				if err := log.Append([]Captured{captured("body")}); err != nil {
					t.Fatal(err)
				}
				cursor++
			case 1:
				err := log.Acknowledge(at)
				if at > cursor {
					if !errors.Is(err, execenv.ErrInvalid) {
						t.Fatal("future ack accepted")
					}
				} else if err != nil {
					t.Fatal(err)
				} else {
					acked = max(acked, at)
				}
			case 2:
				page, err := log.Page(at, 7)
				switch {
				case at < acked:
					if !errors.Is(err, execenv.ErrLagged) {
						t.Fatal("retired prefix visible")
					}
				case at > cursor:
					if !errors.Is(err, execenv.ErrInvalid) {
						t.Fatal("future page accepted")
					}
				default:
					if err != nil || page.HostCursor != cursor || page.AcknowledgedHostCursor != acked || uint64(len(page.Observations)) != min(7, cursor-at) {
						t.Fatalf("cursor mismatch: %v", err)
					}
					for i, event := range page.Observations {
						if event.HostSequence != at+uint64(i)+1 {
							t.Fatal("nonconsecutive page")
						}
					}
				}
			}
			if log.Cursor() != cursor || uint64(len(log.events)) != cursor-acked {
				t.Fatal("retained cursor mismatch")
			}
		}
	})
}
