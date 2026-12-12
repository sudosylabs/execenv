//go:build isolation && linux

package isolated

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sudosylabs/execenv"
)

type liveUsage struct {
	Monitors, Builders                         int
	RSSBytes, CgroupBytes, WorkspaceBytes      int64
	AvailableBytes, CacheBytes, PressureMicros int64
}

func procKB(data []byte, key string) (int64, error) {
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, key+":"); ok {
			var kb int64
			if _, err := fmt.Sscanf(value, "%d kB", &kb); err != nil {
				return 0, err
			}
			return kb * 1024, nil
		}
	}
	return 0, fmt.Errorf("missing %s", key)
}

func systemUsage() (liveUsage, error) {
	var u liveUsage
	info, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return u, err
	}
	if u.AvailableBytes, err = procKB(info, "MemAvailable"); err != nil {
		return u, err
	}
	if u.CacheBytes, err = procKB(info, "Cached"); err != nil {
		return u, err
	}
	psi, err := os.ReadFile("/proc/pressure/memory")
	if err != nil {
		return u, err
	}
	first, _, _ := strings.Cut(string(psi), "\n")
	_, total, ok := strings.Cut(first, "total=")
	if !ok || !strings.HasPrefix(first, "some ") {
		return u, errors.New("memory pressure counter unavailable")
	}
	u.PressureMicros, err = strconv.ParseInt(total, 10, 64)
	return u, err
}

// Resolve only jails belonging to this fixture. A cold boot and the
// template builder own machines before appearing in the grant table.
func monitorUsage(proc, root string) (rss, memory, blocks int64, err error) {
	status, err := os.ReadFile(filepath.Join(proc, "status"))
	if err != nil {
		return 0, 0, 0, err
	}
	rss, err = procKB(status, "VmRSS")
	if err != nil {
		return 0, 0, 0, err
	}
	disk, err := os.Stat(filepath.Join(root, jailDisk))
	if err != nil {
		return 0, 0, 0, err
	}
	blocks = disk.Sys().(*syscall.Stat_t).Blocks * 512
	groups, err := os.ReadFile(filepath.Join(proc, "cgroup"))
	if err != nil {
		return 0, 0, 0, err
	}
	for line := range strings.Lines(string(groups)) {
		path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::/")
		if !ok || !filepath.IsLocal(path) || filepath.Base(path) != filepath.Base(filepath.Dir(root)) {
			continue
		}
		value, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", path, "memory.current"))
		if err != nil {
			return 0, 0, 0, err
		}
		memory, err = strconv.ParseInt(strings.TrimSpace(string(value)), 10, 64)
		return rss, memory, blocks, err
	}
	return 0, 0, 0, errors.New("missing dedicated cgroup v2 memory accounting")
}

func sampleUsage(h *Host) (liveUsage, error) {
	usage, err := systemUsage()
	if err != nil {
		return usage, err
	}
	base, err := filepath.EvalSymlinks(h.cfg.WorkDir)
	if err != nil {
		return usage, err
	}
	builders := make(map[string]bool)
	for _, template := range h.templates.list() {
		builders[jailID(template.key().identity())] = true
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return usage, err
	}
	for _, entry := range procs {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		proc := filepath.Join("/proc", entry.Name())
		root, err := os.Readlink(filepath.Join(proc, "root"))
		if err != nil || !strings.HasPrefix(root, filepath.Join(base, jailsDir)+"/") {
			continue
		}
		rss, memory, blocks, err := monitorUsage(proc, root)
		// During a sample the template builder can finish and disappear.
		if err != nil {
			if _, stale := os.Stat(filepath.Join(proc, "root")); errors.Is(stale, os.ErrNotExist) {
				continue
			}
			return usage, err
		}
		usage.Monitors++
		if builders[filepath.Base(filepath.Dir(root))] {
			usage.Builders++
		} else {
			usage.WorkspaceBytes += blocks
		}
		usage.RSSBytes += rss
		usage.CgroupBytes += memory
	}
	return usage, nil
}

func TestLiveJournalRetentionCycles(t *testing.T) {
	cycles := retentionCycles(t)
	h := liveHost(t, 1, "")
	t.Cleanup(func() { revokeAll(h) })
	runJournalCycles(t, h, cycles, func(i int) {
		u, err := sampleUsage(h)
		if err != nil || u.Monitors != 1 {
			t.Fatalf("journal measurement: %+v, %v", u, err)
		}
		t.Logf("cycles=%d %+v", i, u)
	})
}

func TestLiveDensityDuringTemplateBuild(t *testing.T) {
	requireLive(t)
	raw := os.Getenv("EXECENV_LOAD_GRANTS")
	if raw == "" {
		t.Skip("set EXECENV_LOAD_GRANTS to measure concurrent occupancy")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n >= jailUIDCount {
		t.Fatal("choose a positive grant count leaving room for the template builder")
	}
	kernel, rootfs := os.Getenv("EXECENV_FIXTURE_KERNEL"), os.Getenv("EXECENV_FIXTURE_ROOTFS")
	hash, err := Digest(kernel, rootfs)
	if err != nil {
		t.Fatal(err)
	}
	before, err := systemUsage()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before %+v", before)
	started := time.Now()
	h, err := New(Config{
		WorkDir: t.TempDir(), Capacity: liveGrant.Times(int64(n + 1)), Defaults: liveGrant,
		Images: []Image{{ID: "default", Kernel: kernel, Rootfs: rootfs, Hash: hash}},
		Shapes: []Shape{{Name: "dense", VCPUs: 1, MemoryBytes: liveGrant.MemoryBytes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.templates.stop(); revokeAll(h) })
	ctx, cancel := context.WithTimeout(t.Context(), templateBuildTimeout)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	results := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			_, err := h.Ensure(ctx, execenv.Spec{ID: execenv.ID("dense-" + strconv.Itoa(i)), Image: "default"})
			results <- err
		})
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	overlap := false
	active := 0
	var settled time.Time
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("occupancy timed out: %d active", active)
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
			active++
		case <-ticker.C:
			u, err := sampleUsage(h)
			if err != nil {
				t.Fatal(err)
			}
			templates := h.templates.list()
			ready := len(templates) == 1 && templates[0].ready
			overlap = overlap || u.Builders > 0 && u.Monitors > u.Builders
			t.Logf("elapsed=%v active=%d template_ready=%t pressure_delta_us=%d %+v", time.Since(started), active, ready, u.PressureMicros-before.PressureMicros, u)
			if ready && active == n && u.Builders == 0 {
				if settled.IsZero() {
					settled = time.Now()
				}
				if time.Since(settled) < 3*time.Second {
					continue
				}
				if !overlap || u.Monitors != n || u.CgroupBytes == 0 || u.RSSBytes == 0 || u.WorkspaceBytes == 0 {
					t.Fatalf("incomplete occupancy measurement, template overlap=%t", overlap)
				}
				return
			}
		}
	}
}
