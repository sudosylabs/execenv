package agent

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

const (
	testAgent = 50
	testGroup = "/execenv-workload"
)

// fakeProc is the /proc of a simulated guest. A missing entry is a process
// that has already exited.
type fakeProc map[int]fakeTask

type fakeTask struct {
	cgroup  string
	parent  int
	cmdline string
	cwd     string
}

func (p fakeProc) task(pid int) (fakeTask, error) {
	task, ok := p[pid]
	if !ok {
		return fakeTask{}, os.ErrNotExist
	}
	return task, nil
}
func (p fakeProc) cgroup(pid int) (string, error) { t, err := p.task(pid); return t.cgroup, err }
func (p fakeProc) parent(pid int) (int, error)    { t, err := p.task(pid); return t.parent, err }
func (p fakeProc) cmdline(pid int) ([]byte, error) {
	t, err := p.task(pid)
	return []byte(t.cmdline), err
}
func (p fakeProc) cwd(pid int) (string, error) { t, err := p.task(pid); return t.cwd, err }

func fork(parent, child int) kernelEvent {
	return kernelEvent{Kind: kernelFork, Parent: parent, PID: child, TGID: child}
}
func execOf(pid int) kernelEvent { return kernelEvent{Kind: kernelExec, PID: pid, TGID: pid} }
func exitOf(pid int, status uint32) kernelEvent {
	return kernelEvent{Kind: kernelExit, PID: pid, TGID: pid, Status: status}
}

// run feeds events, letting each step change the simulated /proc first.
func run(t *testing.T, tr *tracker, proc fakeProc, steps ...func(fakeProc) kernelEvent) []execenv.ProcessEvent {
	t.Helper()
	var out []execenv.ProcessEvent
	for _, step := range steps {
		if event, ok := tr.handle(step(proc)); ok {
			out = append(out, event)
		}
	}
	return out
}

func set(pid int, task fakeTask, event kernelEvent) func(fakeProc) kernelEvent {
	return func(p fakeProc) kernelEvent { p[pid] = task; return event }
}
func gone(pid int, event kernelEvent) func(fakeProc) kernelEvent {
	return func(p fakeProc) kernelEvent { delete(p, pid); return event }
}
func same(event kernelEvent) func(fakeProc) kernelEvent {
	return func(fakeProc) kernelEvent { return event }
}

func summary(events []execenv.ProcessEvent) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		switch e.Kind {
		case execenv.ProcessStarted:
			line := "start"
			if e.Unread {
				line += " unread"
			}
			for _, arg := range e.Argv {
				line += " " + arg
			}
			out = append(out, line)
		case execenv.ProcessExited:
			if e.ExitCode != nil {
				out = append(out, "exit "+string(rune('0'+*e.ExitCode)))
			} else {
				out = append(out, "signal "+string(rune('0'+e.Signal)))
			}
		case execenv.ProcessDropped:
			out = append(out, "dropped")
		}
	}
	return out
}

func newTestTracker(proc fakeProc) *tracker {
	return newTracker(proc, testGroup, testAgent, "/workspace", "/run/execenv/home")
}

// The helper's child first runs the workload bootstrap, which replaces
// itself with the shell: only the shell is recorded. Its commands are, and
// a fork that never starts a program is part of its parent.
func TestTrackerRecordsTheShellAndItsCommands(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	tr.launched = func(pid int) (launch, bool) {
		if pid == 10 {
			return launch{tag: "shell", argv: []string{"/bin/sh", "-l"}, dir: "/workspace"}, true
		}
		return launch{tag: "never"}, true
	}
	shell := fakeTask{cgroup: testGroup, parent: testAgent, cmdline: "/usr/local/libexec/execenv-guest\x00workload-exec\x00/bin/sh\x00-l\x00", cwd: "/workspace"}
	events := run(t, tr, proc,
		set(10, shell, fork(testAgent, 10)),
		same(execOf(10)),
		set(10, fakeTask{cgroup: testGroup, parent: testAgent, cmdline: "/bin/sh\x00-l\x00", cwd: "/workspace"}, execOf(10)),
		set(11, fakeTask{cgroup: testGroup, parent: 10, cwd: "/workspace"}, fork(10, 11)),
		set(11, fakeTask{cgroup: testGroup, parent: 10, cmdline: "ls\x00-la\x00", cwd: "/workspace/src"}, execOf(11)),
		gone(11, exitOf(11, 2<<8)),
		set(12, fakeTask{cgroup: testGroup, parent: 10}, fork(10, 12)),
		gone(12, exitOf(12, 0)),
		gone(10, exitOf(10, 1)),
	)
	if got, want := summary(events), []string{"start /bin/sh -l", "start ls -la", "exit 2", "signal 1"}; !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if events[0].ParentPID != testAgent || events[1].ParentPID != 10 || events[1].Dir != "/workspace/src" || events[1].PID != 11 {
		t.Fatalf("details: %+v", events)
	}
	// The process Start created carries its tag; what it starts does not.
	if events[0].Tag != "shell" || events[1].Tag != "" {
		t.Fatalf("tags = %q, %q; want shell and none", events[0].Tag, events[1].Tag)
	}
}

// Every workload process knows the tag of the started process it descends
// from, while it runs and after it ends; a reused pid forgets it, and what
// no started process ran has none.
func TestTrackerTagsDescendants(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	tr.launched = func(pid int) (launch, bool) {
		if pid == 10 {
			return launch{tag: "build"}, true
		}
		return launch{}, false
	}
	run(t, tr, proc,
		set(10, fakeTask{cgroup: testGroup, parent: testAgent, cmdline: "/usr/local/libexec/execenv-guest\x00workload-exec\x00make\x00"}, fork(testAgent, 10)),
		same(execOf(10)),
		set(10, fakeTask{cgroup: testGroup, parent: testAgent, cmdline: "make\x00"}, execOf(10)),
		set(11, fakeTask{cgroup: testGroup, parent: 10, cmdline: "cc\x00"}, fork(10, 11)),
		same(execOf(11)),
		set(12, fakeTask{cgroup: testGroup, parent: 11}, fork(11, 12)),
		gone(12, exitOf(12, 0)),
		set(20, fakeTask{cgroup: testGroup, parent: 1, cmdline: "cron\x00"}, execOf(20)),
	)
	for pid, want := range map[int]string{10: "build", 11: "build", 12: "build", 20: "", 99: ""} {
		if got := tr.tagOf(pid); got != want {
			t.Fatalf("tagOf(%d) = %q, want %q", pid, got, want)
		}
	}
	run(t, tr, proc, set(12, fakeTask{cgroup: testGroup, parent: 20}, fork(20, 12)))
	if got := tr.tagOf(12); got != "" {
		t.Fatalf("a reused pid kept the ended process's tag %q", got)
	}
}

func TestTrackerKeepsTagsWhenLaunchAndDescendantExitBeforeProcRead(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	tr.launched = func(pid int) (launch, bool) {
		if pid == 10 {
			return launch{tag: "writer", argv: []string{"sh"}, dir: "/workspace"}, true
		}
		return launch{}, false
	}
	// All three have already exited by the time the tracker reads their
	// fork events. Only PID 10 has a launch record from the helper.
	events := run(t, tr, proc,
		same(fork(testAgent, 10)),
		same(execOf(10)), // workload bootstrap
		same(execOf(10)), // sh
		same(fork(10, 11)),
		same(exitOf(11, 0)),
		same(exitOf(10, 0)),
		same(fork(testAgent, 12)),
		same(execOf(12)),
		same(exitOf(12, 0)),
	)
	if got, want := summary(events), []string{"start sh", "exit 0"}; !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	tr.launched = nil // the helper has since discarded its launch record
	for pid, want := range map[int]string{10: "writer", 11: "writer", 12: ""} {
		if got := tr.tagOf(pid); got != want {
			t.Errorf("tagOf(%d) after exit = %q, want %q", pid, got, want)
		}
	}
}

// Processes outside the workload hierarchy, the helper and init among them,
// are never recorded; threads are not processes.
func TestTrackerFiltersByWorkloadHierarchy(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	events := run(t, tr, proc,
		set(20, fakeTask{cgroup: "/", parent: 1, cmdline: "mkfs\x00"}, fork(1, 20)),
		same(execOf(20)),
		gone(20, exitOf(20, 0)),
		set(21, fakeTask{cgroup: "/execenv-workload-other", parent: 1, cmdline: "x\x00"}, execOf(21)),
		set(30, fakeTask{cgroup: testGroup + "/nested", parent: 1, cmdline: "y\x00", cwd: "/etc"}, execOf(30)),
		same(kernelEvent{Kind: kernelExit, PID: 31, TGID: 30}),
		gone(30, exitOf(30, 0)),
	)
	if got, want := summary(events), []string{"start y", "exit 0"}; !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if events[0].Dir != "" {
		t.Fatalf("directory outside the workspace reported: %q", events[0].Dir)
	}
}

// A process that ends before it is read is recorded as unread, and a
// descendant is known by lineage even when its /proc entry is gone.
func TestTrackerRecordsUnreadProcesses(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	events := run(t, tr, proc,
		set(40, fakeTask{cgroup: testGroup, parent: 1, cmdline: "sh\x00"}, execOf(40)),
		same(fork(40, 41)),
		same(execOf(41)),
		same(exitOf(41, 0)),
		set(42, fakeTask{cgroup: testGroup, parent: 40}, fork(40, 42)),
		same(execOf(42)),
	)
	if got, want := summary(events), []string{"start sh", "start unread", "exit 0", "start unread"}; !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if events[1].ParentPID != 40 || events[1].Argv != nil || events[1].Dir != "" {
		t.Fatalf("unread details: %+v", events[1])
	}
}

// A process Start created that ends before it is read is still reported
// with the command the helper ran and its tag; another unread one is not.
func TestTrackerFillsAnUnreadStartedProcess(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	tr.launched = func(pid int) (launch, bool) {
		if pid == 50 {
			return launch{tag: "job", argv: []string{"/bin/true", "job"}, dir: "/workspace/src"}, true
		}
		return launch{}, false
	}
	events := run(t, tr, proc,
		set(50, fakeTask{cgroup: testGroup, parent: testAgent, cmdline: "/usr/local/libexec/execenv-guest\x00workload-exec\x00/bin/true\x00job\x00"}, fork(testAgent, 50)),
		same(execOf(50)),
		gone(50, execOf(50)),
		same(exitOf(50, 0)),
	)
	if got, want := summary(events), []string{"start /bin/true job", "exit 0"}; !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	if e := events[0]; e.Unread || e.Tag != "job" || e.Dir != "/workspace/src" {
		t.Fatalf("filled start = %+v", e)
	}
}

// A reused PID pairs by order: each exit follows its own start.
func TestTrackerOrdersReusedPIDs(t *testing.T) {
	proc := fakeProc{}
	tr := newTestTracker(proc)
	events := run(t, tr, proc,
		set(60, fakeTask{cgroup: testGroup, parent: 1, cmdline: "first\x00"}, execOf(60)),
		gone(60, exitOf(60, 0)),
		same(exitOf(60, 0)),
		set(60, fakeTask{cgroup: testGroup, parent: 1, cmdline: "second\x00"}, fork(1, 60)),
		same(execOf(60)),
		set(60, fakeTask{cgroup: testGroup, parent: 1, cmdline: "third\x00"}, execOf(60)),
		gone(60, exitOf(60, 3<<8)),
		same(kernelEvent{Kind: kernelLost}),
	)
	if got, want := summary(events), []string{"start first", "exit 0", "start second", "start third", "exit 3", "dropped"}; !slices.Equal(got, want) {
		t.Fatalf("events = %q, want %q", got, want)
	}
	for _, e := range events[:5] {
		if e.PID != 60 {
			t.Fatalf("pid: %+v", e)
		}
	}
}

type sliceReader struct{ events []kernelEvent }

func (r *sliceReader) next() (kernelEvent, error) {
	if len(r.events) == 0 {
		return kernelEvent{}, errors.New("closed")
	}
	event := r.events[0]
	r.events = r.events[1:]
	return event, nil
}
func (r *sliceReader) close() error { return nil }

func TestKernelProcessesSkipsUnrecordedEvents(t *testing.T) {
	proc := fakeProc{70: {cgroup: testGroup, parent: 1, cmdline: "run\x00"}}
	source := &kernelProcesses{reader: &sliceReader{events: []kernelEvent{fork(1, 70), execOf(70), {Kind: kernelExit, PID: 71, TGID: 70}}}, tracker: newTestTracker(proc)}
	event, err := source.Next()
	if err != nil || event.Kind != execenv.ProcessStarted || event.Argv[0] != "run" {
		t.Fatalf("first: %+v %v", event, err)
	}
	if _, err := source.Next(); err == nil {
		t.Fatal("thread exit recorded")
	}
}

func TestEndedWriterTagSurvivesPIDReuse(t *testing.T) {
	tracker := newTestTracker(fakeProc{})
	const pid = 10
	tracker.member[pid] = &member{tag: "earlier"}
	tracker.end(pid)
	tracker.handle(fork(testAgent, pid))
	for i := 0; i < keptEnded-1; i++ {
		id := 100 + i
		tracker.member[id] = &member{tag: "another"}
		tracker.end(id)
	}
	tracker.member[pid] = &member{tag: "recent"}
	tracker.end(pid)
	if got := tracker.tagOf(pid); got != "recent" {
		t.Fatalf("most recently ended writer tag: got %q, want recent", got)
	}
}

func TestTrackerWaitsForLastThread(t *testing.T) {
	for _, order := range [][]int{{30, 31, 32}, {31, 32, 30}, {31, 30, 32}} {
		tr := newTestTracker(fakeProc{30: {cgroup: testGroup, parent: 1, cmdline: "threaded\x00"}})
		tr.handle(execOf(30))
		tr.member[30].tag = "owner"
		for _, tid := range []int{31, 32} {
			tr.handle(kernelEvent{Kind: kernelFork, PID: tid, TGID: 30, Parent: 30})
		}
		for i, tid := range order {
			event := kernelEvent{Kind: kernelExit, PID: tid, TGID: 30, At: time.Unix(int64(i), 0)}
			if tid == 30 {
				event.Status = 3 << 8
			}
			got, ok := tr.handle(event)
			if i < len(order)-1 {
				if ok || tr.member[30] == nil || tr.tagOf(30) != "owner" {
					t.Fatalf("premature group exit after %v", order[:i+1])
				}
			} else if !ok || got.PID != 30 || got.ExitCode == nil || *got.ExitCode != 3 || !got.At.Equal(event.At) || tr.member[30] != nil {
				t.Fatalf("group exit after %v = %+v, %v", order, got, ok)
			}
		}
	}
}

func TestTrackerExecDropsOldThreadMembership(t *testing.T) {
	tr := newTestTracker(fakeProc{30: {cgroup: testGroup, parent: 1, cmdline: "program\x00"}})
	tr.handle(execOf(30))
	tr.handle(kernelEvent{Kind: kernelFork, PID: 31, TGID: 30, Parent: 30})
	tr.handle(exitOf(30, 0))
	tr.handle(execOf(30))
	if _, ok := tr.handle(exitOf(30, 0)); !ok {
		t.Fatal("worker exec inherited stale thread membership")
	}
}
