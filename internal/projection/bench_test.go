package projection

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/guesttree"
	"github.com/sudosylabs/execenv/internal/tree"
)

func benchmarkEntries(n int, nested bool) execenv.ProjectionInitialization {
	init := execenv.ProjectionInitialization{Fence: execenv.ProjectionFence{ExecutionGrantID: "grant", EnvironmentEpoch: "epoch", FenceRevision: 1}, MutationID: "init"}
	for i := range n {
		name := fmt.Sprintf("d%d", i)
		entry := execenv.ProjectionEntry{EntryID: name, Path: name, Kind: execenv.ProjectionDirectory}
		if nested && i%4 != 0 {
			entry.Path = fmt.Sprintf("d%d/%s", i-i%4, name)
		}
		init.Entries = append(init.Entries, entry)
	}
	return init
}

func BenchmarkInitialization(b *testing.B) {
	for _, n := range []int{1000, 2000, 4000, 8000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			req := benchmarkEntries(n, false)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := New().Initialize(req, func(tree.Tree) error { return nil }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func benchmarkPlan(b *testing.B, n, k int, kind string) (*State, execenv.ProjectionApply, *guesttree.Snapshot) {
	b.Helper()
	s := New()
	init := benchmarkEntries(n, kind == "move")
	if _, err := s.Initialize(init, func(tree.Tree) error { return nil }); err != nil {
		b.Fatal(err)
	}
	actual := &guesttree.Snapshot{Nodes: make(map[string]guesttree.Node, n)}
	for name, node := range s.nodes {
		actual.Nodes[name] = guesttree.Node{Identity: node.Identity, Kind: node.Kind}
	}
	req := execenv.ProjectionApply{Fence: init.Fence, MutationID: "batch", ThroughWorkspaceCursor: uint64(k)}
	for i := range k {
		name := fmt.Sprintf("new%d", i)
		m := execenv.ProjectionMutation{JournalCursor: uint64(i + 1), EntryID: name, Path: name, Kind: execenv.ProjectionDirectory, Operation: execenv.ProjectionCreate}
		switch kind {
		case "move":
			m.Operation = execenv.ProjectionMove
			m.EntryID = fmt.Sprintf("d%d", 4*i)
			m.Path, m.DestinationPath = m.EntryID, name
		case "overwrite", "echo":
			actual.Nodes[name] = guesttree.Node{Identity: name, Kind: m.Kind}
			m.Overwrite = kind == "overwrite"
			if kind == "echo" {
				binding := execenv.ObservationProjection{Fence: req.Fence, HostSequence: m.JournalCursor, Mutation: m}
				err := s.RegisterObservation(binding, func(seq uint64) (execenv.ExecutionObservation, error) {
					return execenv.ExecutionObservation{Fence: req.Fence, HostSequence: seq, NodeIdentity: name, Kind: m.Kind, Path: name, Operation: execenv.ObservationCreateDirectory}, nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		}
		req.Mutations = append(req.Mutations, m)
	}
	return s, req, actual
}

// Stop before publishing so every iteration starts with the same baseline.
var benchmarkStop = errors.New("measured")

func BenchmarkProjection(b *testing.B) {
	for _, n := range []int{2000, 8000} {
		for _, k := range []int{8, 32, 128} {
			for _, kind := range []string{"plan", "create", "move", "overwrite", "echo"} {
				b.Run(fmt.Sprintf("%d/%d/%s", n, k, kind), func(b *testing.B) {
					s, req, actual := benchmarkPlan(b, n, k, kind)
					b.ReportAllocs()
					for b.Loop() {
						_, err := s.Apply(req, func(p Plan) error {
							if kind != "plan" {
								if _, err := p.Prepare(actual); err != nil {
									return err
								}
							}
							return benchmarkStop
						})
						if err != benchmarkStop {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

// Measure live heap while the commit owns the entire plan, separately
// from total allocation. Run this benchmark alone with -benchtime=1x.
// At 2,000 entries the budget for 128 creates is 8 MiB each for retained
// and allocated bytes through this boundary, excluding disk preparation.
func BenchmarkRetainedPlan(b *testing.B) {
	for _, k := range []int{8, 32, 128} {
		b.Run(fmt.Sprint(k), func(b *testing.B) {
			s, req, _ := benchmarkPlan(b, 2000, k, "plan")
			var peak, allocated uint64
			for b.Loop() {
				var start, end runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&start)
				_, err := s.Apply(req, func(p Plan) error {
					runtime.GC()
					runtime.ReadMemStats(&end)
					if end.HeapAlloc > start.HeapAlloc {
						peak = max(peak, end.HeapAlloc-start.HeapAlloc)
					}
					allocated = max(allocated, end.TotalAlloc-start.TotalAlloc)
					runtime.KeepAlive(p)
					return benchmarkStop
				})
				if err != benchmarkStop {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(peak), "live-B")
			b.ReportMetric(float64(allocated), "allocated-B")
		})
	}
}
