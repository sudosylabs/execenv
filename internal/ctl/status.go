package ctl

import (
	"errors"
	"fmt"
	"io"

	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/hostplatform"
)

// Status reports isolation device usability, unit state, the daemon's drain
// state and live grant count, and installed ids.
// It never prints the token or full hashes.
func Status(opts Options, stdout io.Writer) error {
	opts = opts.resolved()
	devicePath := opts.Device
	doc, err := loadHost(opts.configPath())
	if err == nil && doc.Device != "" {
		devicePath = doc.Device
	}
	device := "missing"
	if opts.checkDevice(devicePath) == nil {
		device = "ok"
	}
	unit := unitState(opts)
	if stdout != nil {
		fmt.Fprintf(stdout, "device=%s\n", device)
		cgroups := "missing"
		if opts.checkCgroups() == nil {
			cgroups = "ok"
		}
		fmt.Fprintf(stdout, "cgroup_v2=%s\n", cgroups)
		mkfs := "missing"
		opts.Mkfs = doc.Mkfs
		if _, err := findMkfs(opts); err == nil {
			mkfs = "ok"
		}
		fmt.Fprintf(stdout, "mkfs=%s\n", mkfs)
		for _, check := range []struct{ label, path, fallback string }{
			{"runtime", doc.Runtime, runtimeName}, {"supervisor", doc.Supervisor, supervisorName},
		} {
			state := "missing"
			if _, err := hostplatform.LookBinary(check.path, check.fallback); err == nil {
				state = "executable"
			}
			fmt.Fprintf(stdout, "%s=%s\n", check.label, state)
		}
		fmt.Fprintf(stdout, "unit=%s\n", unit)
		fmt.Fprintln(stdout, daemonSummary(opts))
		selected, err := opts.installedRelease()
		if errors.Is(err, errNoInstallation) {
			selected = "none"
		} else if err != nil {
			selected = "invalid"
		}
		fmt.Fprintf(stdout, "generation=%s\n", selected)
		pending, err := hostplatform.ReadMaintenance(opts.configPath())
		phase := pending.Phase
		if err != nil {
			phase = "invalid"
		} else if phase == "" {
			phase = "none"
		}
		fmt.Fprintf(stdout, "maintenance=%s\n", phase)
		fmt.Fprintf(stdout, "installed=%s\n", joinIDs(installedIDs(opts)))
		fmt.Fprintf(stdout, "release=%s\n", stampRelease())
	}
	return nil
}

func stampRelease() string {
	if execenv.Tag != "" {
		return execenv.Tag
	}
	return execenv.Release
}

func unitState(opts Options) string {
	if opts.unitActive() {
		return "active"
	}
	if fileExists(opts.unitPath()) {
		return "inactive"
	}
	return "unknown"
}
