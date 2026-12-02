package isolated

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/unixsock"
)

func TestMachineIsSizedAndLimitedFromTheGrant(t *testing.T) {
	t.Parallel()
	grant := filepath.Join(t.TempDir(), "grant")
	req := startRequest{
		ID:        "grant-1",
		Kernel:    "/k",
		Rootfs:    "/r",
		TreeDir:   filepath.Join(grant, workspaceName),
		Disk:      filepath.Join(grant, diskName),
		Resources: execenv.Resources{CPUMillis: 1500, MemoryBytes: 768 << 20, DiskBytes: 4 << 30},
		Limits:    execenv.Limits{DiskBytes: execenv.TokenBucket{Rate: 8 << 20, Burst: 64 << 20}, DiskOps: execenv.TokenBucket{Rate: 500}},
	}
	jail := newJailLayout(filepath.Join(grant, "jails"), "/opt/bin/firecracker", req.ID, os.Getuid(), os.Getgid())
	if err := os.MkdirAll(jail.root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := writeMachineConfig(req, jail); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(jail.host(jailConfig))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Machine struct {
			VCPUs  int64 `json:"vcpu_count"`
			Memory int64 `json:"mem_size_mib"`
		} `json:"machine-config"`
		Drives []struct {
			ID      string `json:"drive_id"`
			Limiter struct {
				Bandwidth *struct {
					Size   int64 `json:"size"`
					Burst  int64 `json:"one_time_burst"`
					Refill int64 `json:"refill_time"`
				} `json:"bandwidth"`
				Ops *struct {
					Size int64 `json:"size"`
				} `json:"ops"`
			} `json:"rate_limiter"`
		} `json:"drives"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Machine.VCPUs != 2 || doc.Machine.Memory != 768 {
		t.Fatalf("machine = %+v, want 2 vCPUs for 1500 millis and 768 MiB", doc.Machine)
	}
	disk := doc.Drives[1]
	if disk.ID != "workspace" || disk.Limiter.Bandwidth == nil || disk.Limiter.Bandwidth.Size != 8<<20 || disk.Limiter.Bandwidth.Burst != 64<<20 || disk.Limiter.Bandwidth.Refill != 1000 {
		t.Fatalf("workspace limiter = %+v", disk.Limiter)
	}
	if disk.Limiter.Ops == nil || disk.Limiter.Ops.Size != 500 {
		t.Fatalf("workspace ops limiter = %+v", disk.Limiter.Ops)
	}
}

func TestCgroupThrottlesToTheReservedCPU(t *testing.T) {
	t.Parallel()
	args := cgroupLimits(execenv.Resources{CPUMillis: 1500, MemoryBytes: 1 << 30})
	for _, want := range []string{"cpu.max=150000 100000", "memory.high=1140850688", "memory.max=1409286144", "memory.swap.max=0"} {
		if !slices.Contains(args, want) {
			t.Errorf("cgroup args %v lack %q", args, want)
		}
	}
	if vcpuCount(100) != 1 || vcpuCount(1000) != 1 || vcpuCount(1001) != 2 {
		t.Fatal("vcpuCount rounds wrong")
	}
	if len(rateLimiter(execenv.TokenBucket{}, execenv.TokenBucket{})) != 0 {
		t.Fatal("a zero bucket must mean no limit")
	}
}

func TestPartialLimitsUpdateRestoresPreviousLimits(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	h.cfg.Allow = []string{"192.0.2.1"}
	spec := execenv.Spec{ID: "limits", Image: "default", Network: execenv.NetworkAllowlist}
	env, err := h.Ensure(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	inst := launch.instance(spec.ID)
	inst.mu.Lock()
	inst.limitErrors = []error{execenv.ErrUnavailable}
	inst.mu.Unlock()
	limits := execenv.Limits{DiskBytes: execenv.TokenBucket{Rate: 4096}, NetworkBytes: execenv.TokenBucket{Rate: 8192}}
	if err := env.UpdateLimits(t.Context(), fence, limits); !errors.Is(err, execenv.ErrUnavailable) {
		t.Fatalf("partially applied limits: %v", err)
	}
	inst.mu.Lock()
	current := inst.limits
	inst.mu.Unlock()
	if current != spec.Limits {
		t.Fatalf("limits after failure = %+v, want %+v", current, spec.Limits)
	}
	if err := env.UpdateLimits(t.Context(), fence, limits); err != nil {
		t.Fatal(err)
	}
	inst.mu.Lock()
	current = inst.limits
	inst.mu.Unlock()
	if current != limits {
		t.Fatalf("limits after retry = %+v, want %+v", current, limits)
	}
}

func TestLiveLimitPatchClearsBucketsAndRestoresDeviceState(t *testing.T) {
	launch := &recordingLauncher{}
	h := testHost(t, func() error { return nil }, launch)
	h.cfg.Allow = []string{"192.0.2.1"}
	env, err := h.Ensure(t.Context(), execenv.Spec{ID: "device-patch", Image: "default", Network: execenv.NetworkAllowlist})
	if err != nil {
		t.Fatal(err)
	}
	fence := runningFence(t, env)
	var mu sync.Mutex
	type buckets map[string]struct {
		Size int64 `json:"size"`
	}
	actual := map[string]int64{}
	rejectNetwork := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/network-interfaces/") && rejectNetwork {
			rejectNetwork = false
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var payload struct {
			Disk buckets `json:"rate_limiter"`
			RX   buckets `json:"rx_rate_limiter"`
			TX   buckets `json:"tx_rate_limiter"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for device, replacements := range map[string]buckets{"disk": payload.Disk, "rx": payload.RX, "tx": payload.TX} {
			for bucket, replacement := range replacements {
				actual[device+"."+bucket] = replacement.Size
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	sock := monitorSocket(t, handler)
	inst := launch.instance(env.ID())
	inst.patchLimits = (&processInstance{api: sock}).UpdateLimits
	set := func(limits execenv.Limits) {
		t.Helper()
		if err := env.UpdateLimits(t.Context(), fence, limits); err != nil {
			t.Fatal(err)
		}
	}
	assert := func(disk, ops, net int64) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if actual["disk.bandwidth"] != disk || actual["disk.ops"] != ops ||
			actual["rx.bandwidth"] != net || actual["tx.bandwidth"] != net {
			t.Fatalf("device buckets = %+v, want %d/%d/%d", actual, disk, ops, net)
		}
	}
	all := execenv.Limits{DiskBytes: execenv.TokenBucket{Rate: 4096}, DiskOps: execenv.TokenBucket{Rate: 10}, NetworkBytes: execenv.TokenBucket{Rate: 8192}}
	set(all)
	assert(4096, 10, 8192)
	part := all
	part.DiskOps = execenv.TokenBucket{}
	set(part)
	assert(4096, 0, 8192)
	set(execenv.Limits{})
	assert(0, 0, 0)
	mu.Lock()
	rejectNetwork = true
	mu.Unlock()
	if err := env.UpdateLimits(t.Context(), fence, all); !errors.Is(err, execenv.ErrUnavailable) {
		t.Fatalf("interrupted network patch: %v", err)
	}
	assert(0, 0, 0)
	states, _, err := loadStates(h.cfg.WorkDir)
	if err != nil || states[env.ID()].Spec.Limits != (execenv.Limits{}) || states[env.ID()].LimitsDirty {
		t.Fatalf("rolled-back state was not durable: %v", err)
	}
	set(all)
	assert(4096, 10, 8192)
}

func monitorSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "em-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "sock")
	ln, err := unixsock.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return sock
}
