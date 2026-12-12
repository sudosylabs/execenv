package hoststats_test

import (
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/hoststats"
	"github.com/sudosylabs/execenv/internal/wire"
)

func TestOperationalReport(t *testing.T) {
	var c hoststats.Counters
	var grant hoststats.Grant
	start := time.Now().Add(-time.Millisecond)
	c.Transition(start, true)
	c.Admission(start, execenv.ErrCapacity)
	c.Recorder(start, execenv.ErrUnavailable)
	c.Observation(&grant, start, execenv.ObservationPage{HostCursor: 12, AcknowledgedHostCursor: 4}, nil)
	_ = grant.Acknowledge(7, nil)
	c.Cleanup(&grant, start, execenv.ErrUnavailable)
	c.Cleanup(&grant, start, nil)
	got := c.Snapshot()
	grant.AddTo(&got, execenv.ControlReceipt{})
	if got.CleanupRetries != 1 || got.CleanupFailures != 1 || got.TransitionNanos == 0 || got.UnconfirmedTransitions != 1 || got.UnconfirmedGrants != 1 || got.PendingObservations != 5 || got.RecorderReadFailures != 1 || got.CapacityRefusals != 1 {
		t.Fatalf("%+v", got)
	}
	encoded := wire.ReportTo(execenv.Report{Operations: got})
	if wire.ReportFrom(encoded).Operations != got {
		t.Fatal("wire dropped counters")
	}
	encoded.Operations = nil
	if wire.ReportFrom(encoded).Operations != (execenv.OperationalStats{}) {
		t.Fatal("old host reported activity")
	}
}
