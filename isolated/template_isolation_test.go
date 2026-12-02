//go:build isolation && linux

package isolated

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/execenvtest"
)

// liveShapedHost is a live host that builds a template of the live grant's
// size and waits until it is ready.
func liveShapedHost(t *testing.T, slots int) *Host {
	t.Helper()
	requireLive(t)
	kernel := os.Getenv("EXECENV_FIXTURE_KERNEL")
	rootfs := os.Getenv("EXECENV_FIXTURE_ROOTFS")
	hash, err := Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	host, err := New(Config{
		WorkDir:  t.TempDir(),
		Capacity: liveGrant.Times(int64(slots + 1)),
		Defaults: liveGrant,
		Images:   []Image{{ID: "default", Kernel: kernel, Rootfs: rootfs, Hash: hash}},
		Shapes:   []Shape{{Name: "live", VCPUs: int(vcpuCount(liveGrant.CPUMillis)), MemoryBytes: liveGrant.MemoryBytes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.templates.stop(); revokeAll(host) })
	deadline := time.Now().Add(5 * time.Minute)
	for {
		report, err := host.Ready(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Templates) == 1 && report.Templates[0].Ready {
			return host
		}
		if time.Now().After(deadline) {
			t.Fatalf("template not ready: %+v", report.Templates)
		}
		time.Sleep(time.Second)
	}
}

// liveOutput types command into a fresh shell and returns what it printed.
func liveOutput(t *testing.T, env execenv.Env, fence execenv.ProjectionFence, command string) string {
	t.Helper()
	sh := execenvtest.StartShell(t, env, fence, "sh")
	if err := sh.Type(command + "; echo end\"\"-of-output"); err != nil {
		t.Fatal(err)
	}
	sh.Expect("end-of-output")
	return sh.Seen()
}

// Two grants restored from one template are each their own: their random
// generators, machine ids and workspaces differ, and each has its epoch.
func TestLiveTemplateGrantsAreIndependent(t *testing.T) {
	host := liveShapedHost(t, 2)
	probe := "cat /proc/sys/kernel/random/uuid; cat /etc/machine-id; echo $RANDOM; ls /workspace"
	var seen []string
	for _, id := range []execenv.ID{"tpl-a", "tpl-b"} {
		started := time.Now()
		env, err := host.Ensure(t.Context(), execenv.Spec{ID: id, Image: "default"})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s started in %v", id, time.Since(started))
		fence := runningFence(t, env)
		if _, err := env.WriteFile(t.Context(), fence, string(id)+".txt", strings.NewReader("mine"), execenv.WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, liveOutput(t, env, fence, probe))
	}
	if seen[0] == seen[1] {
		t.Fatal("two grants from one template are the same machine")
	}
	if strings.Contains(seen[0], "tpl-b.txt") || strings.Contains(seen[1], "tpl-a.txt") {
		t.Fatal("grants from one template share a workspace")
	}
}

// A suspended grant releases its memory and resumes with its shell's state.
func TestLiveSuspendResumes(t *testing.T) {
	host := liveHost(t, 1, "")
	t.Cleanup(func() { revokeAll(host) })
	env, err := host.Ensure(t.Context(), execenv.Spec{ID: "sleeper", Image: "default", IdleTimeout: 2 * time.Second, IdleAction: execenv.IdleSuspend})
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "sh")
	if err := sh.Type("kept=asleep; echo set\"\"-done"); err != nil {
		t.Fatal(err)
	}
	sh.Expect("set-done")
	_ = sh.Attachment().Close()
	deadline := time.Now().Add(time.Minute)
	for {
		report, err := host.Ready(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if report.MemoryBytes.Reserved == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not suspended: %+v", report.MemoryBytes)
		}
		time.Sleep(200 * time.Millisecond)
	}
	thawed := fence
	thawed.FenceRevision++
	started := time.Now()
	if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: thawed, State: execenv.ControlRunning}); err != nil {
		t.Fatal(err)
	}
	t.Logf("resumed in %v", time.Since(started))
	info, err := env.Process(t.Context(), "sh")
	if err != nil || !info.Running {
		t.Fatalf("Process() after resume = %+v, %v", info, err)
	}
	typeAndExpect(t, env, thawed, "sh", info, "echo $kept-y", "asleep-y")
}

// A full-screen program's screen is read back as it shows it: on the
// alternate screen, with its text where it drew it.
func TestLiveScreenOfAFullScreenProgram(t *testing.T) {
	host := liveHost(t, 1, "")
	t.Cleanup(func() { revokeAll(host) })
	env, err := host.Ensure(t.Context(), execenv.Spec{ID: "screen", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "sh")
	if err := sh.Type(`printf '\033[?1049h\033[2J\033[HFULL\033[3;3Hmid'; sleep 30`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := env.Screen(t.Context(), "sh")
		if err != nil {
			t.Fatal(err)
		}
		if s.AltScreen && s.Text[0] == "FULL" && s.Text[2] == "  mid" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("screen = alt %v %q", s.AltScreen, s.Text[:3])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLiveTemplateGrantCompletesTwoSuspendCycles(t *testing.T) {
	host := liveShapedHost(t, 2)
	template := host.templates.list()[0]
	state := filepath.Join(template.dir, jailState)
	memory := filepath.Join(template.dir, jailMemory)
	before, err := Digest(state, memory)
	if err != nil {
		t.Fatal(err)
	}
	ownership := func() [2]syscall.Stat_t {
		t.Helper()
		var result [2]syscall.Stat_t
		for i, path := range []string{state, memory} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			result[i] = *info.Sys().(*syscall.Stat_t)
		}
		return result
	}
	owners := ownership()
	env, err := host.Ensure(t.Context(), execenv.Spec{ID: "tpl-suspend", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	e := env.(*environment)
	templateState, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	loadState, err := os.Stat(filepath.Join(e.inst.Machine().Jail, "root", jailState))
	if err != nil || !os.SameFile(templateState, loadState) {
		t.Fatalf("grant did not load from the prepared template: %v", err)
	}
	fence := runningFence(t, env)
	sh := execenvtest.StartShell(t, env, fence, "held")
	if err := sh.Type("retained=survived; echo set\"\"-done"); err != nil {
		t.Fatal(err)
	}
	sh.Expect("set-done")
	_ = sh.Attachment().Close()
	initial, err := env.Process(t.Context(), "held")
	if err != nil {
		t.Fatal(err)
	}
	for cycle := range 2 {
		fence.FenceRevision++
		if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlFrozen}); err != nil {
			t.Fatal(err)
		}
		ran, err := e.control.SuspendWhen(t.Context(), nil, func(receipt execenv.ControlReceipt) error {
			return e.suspend(t.Context(), receipt)
		})
		if err != nil || !ran {
			t.Fatalf("cycle %d suspend: %v", cycle+1, err)
		}
		if report, err := host.Ready(t.Context()); err != nil || report.CPUMillis.Reserved != 0 ||
			report.MemoryBytes.Reserved != 0 || report.DiskBytes.Reserved != liveGrant.DiskBytes {
			t.Fatalf("cycle %d reservations: %+v, %v", cycle+1, report, err)
		}
		fence.FenceRevision++
		if _, err := env.Control(t.Context(), execenv.ControlRequest{Fence: fence, State: execenv.ControlRunning}); err != nil {
			t.Fatal(err)
		}
		current, err := env.Process(t.Context(), "held")
		if err != nil || !current.Running || current.PID != initial.PID || !current.Started.Equal(initial.Started) {
			t.Fatalf("cycle %d process: %+v, %v", cycle+1, current, err)
		}
		typeAndExpect(t, env, fence, "held", current, "echo $retained-cycle", "survived-cycle")
		t.Logf("completed suspend/resume cycle %d", cycle+1)
	}
	sibling, err := host.Ensure(t.Context(), execenv.Spec{ID: "tpl-sibling", Image: "default"})
	if err != nil {
		t.Fatal(err)
	}
	sib := sibling.(*environment)
	loadState, err = os.Stat(filepath.Join(sib.inst.Machine().Jail, "root", jailState))
	if err != nil || !os.SameFile(templateState, loadState) {
		t.Fatalf("sibling did not load the same unchanged template: %v", err)
	}
	sf := runningFence(t, sibling)
	execenvtest.StartShell(t, sibling, sf, "sibling-process")
	sf.FenceRevision++
	if _, err := sibling.Control(t.Context(), execenv.ControlRequest{Fence: sf, State: execenv.ControlFrozen}); err != nil {
		t.Fatal(err)
	}
	if err := sibling.Revoke(t.Context()); err != nil {
		t.Fatalf("revoke of a frozen live process: %v", err)
	}
	if after, err := Digest(state, memory); err != nil || after != before {
		t.Fatalf("template contents changed across suspend cycles: %v", err)
	}
	for i, after := range ownership() {
		if after.Uid != owners[i].Uid || after.Gid != owners[i].Gid || after.Mode != owners[i].Mode {
			t.Fatal("snapshot template ownership or permissions changed")
		}
	}
}
