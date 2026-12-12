// Package hoststats records fixed-cardinality counters without attaching
// caller data, error text, paths or identities.
package hoststats

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sudosylabs/execenv"
)

type Counters struct {
	mu    sync.Mutex
	total execenv.OperationalStats
}

func (c *Counters) Snapshot() execenv.OperationalStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

func (c *Counters) Transition(start time.Time, uncertain bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total.Transitions++
	c.total.TransitionNanos += uint64(time.Since(start))
	if uncertain {
		c.total.UnconfirmedTransitions++
	}
}

func (c *Counters) Admission(start time.Time, err error) {
	if !errors.Is(err, execenv.ErrCapacity) && !errors.Is(err, execenv.ErrQuota) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total.CapacityRefusals++
	c.total.RefusedAdmissionNanos += uint64(time.Since(start))
}

// Grant holds only data that expires with an occupancy.
type Grant struct {
	failed atomic.Bool
	cursor atomic.Uint64
	ack    atomic.Uint64
}

func (c *Counters) Cleanup(g *Grant, start time.Time, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total.CleanupAttempts++
	c.total.CleanupNanos += uint64(time.Since(start))
	if g.failed.Swap(err != nil) {
		c.total.CleanupRetries++
	}
	if err != nil {
		c.total.CleanupFailures++
	}
}

func (c *Counters) Recorder(start time.Time, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total.RecorderReadNanos += uint64(time.Since(start))
	if errors.Is(err, execenv.ErrUnavailable) || errors.Is(err, execenv.ErrLagged) || errors.Is(err, execenv.ErrConnection) {
		c.total.RecorderReadFailures++
	}
}

// Observation and Acknowledge are serialized under the epoch control lock.
func (c *Counters) Observation(g *Grant, start time.Time, page execenv.ObservationPage, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total.ObservationScans++
	c.total.ObservationScanNanos += uint64(time.Since(start))
	if err == nil {
		g.cursor.Store(page.HostCursor)
		g.ack.Store(page.AcknowledgedHostCursor)
	}
}
func (g *Grant) Acknowledge(through uint64, err error) error {
	if err == nil {
		g.ack.Store(max(through, g.ack.Load()))
	}
	return err
}
func (g *Grant) AddTo(out *execenv.OperationalStats, r execenv.ControlReceipt) {
	if !r.Confirmed {
		out.UnconfirmedGrants++
	}
	if cursor, ack := g.cursor.Load(), g.ack.Load(); cursor > ack {
		out.PendingObservations += cursor - ack
	}
}
