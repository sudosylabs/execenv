package isolated

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sudosylabs/execenv"
)

// stateName is a grant's state file in its grant directory. It is what a
// restarted host needs to adopt the grant: who it is, where its control
// stands, and how to find its machine.
const stateName = "state.json"
const incompleteName = ".creating"

// grantState is written whole, atomically, each time it changes.
type grantState struct {
	Spec    execenv.Spec           `json:"spec"`
	Epoch   string                 `json:"epoch"`
	Receipt execenv.ControlReceipt `json:"receipt"`
	Started time.Time              `json:"started"`
	// BootImage retains the exact artifacts a running or saved machine
	// started with, even if the catalog ID later points at another release.
	BootImage Image `json:"boot_image,omitzero"`
	// LimitsDirty says a device update may have partially applied. The
	// recorded Spec still holds the last confirmed limits.
	LimitsDirty bool `json:"limits_dirty,omitempty"`
	// Paused says the machine is stopped under a confirmed freeze.
	SnapshotReady bool    `json:"snapshot_ready,omitempty"`
	Paused        bool    `json:"paused,omitempty"`
	Machine       machine `json:"machine"`
	// Lost marks a grant whose machine ended without a revoke; it stays
	// lost across restarts until the caller revokes it.
	Lost bool `json:"lost,omitempty"`
	// Subnet retains the guest address across suspension and restarts.
	Subnet uint8 `json:"subnet,omitempty"`
	// Suspended says the grant's machine is saved in its grant directory
	// and not running.
	Suspended bool `json:"suspended,omitempty"`
	// Restoring is durable before execution can advance the saved disk.
	Restoring bool `json:"restoring,omitempty"`
}

// machine finds a grant's machine again. PID and Start name the monitor
// process for good; the rest is what releasing it needs.
type machine struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
	UID   int    `json:"uid"`
	// Jail is the jail directory; Exec names the cgroups the supervisor
	// made.
	Jail string `json:"jail"`
	Exec string `json:"exec"`
	Sock string `json:"sock"`
	API  string `json:"api"`
	// Net is the grant's link, when it has one.
	Net *netRecord `json:"net,omitempty"`
}

type netRecord struct {
	Dev     string   `json:"dev"`
	MAC     string   `json:"mac"`
	GuestIP string   `json:"guest_ip"`
	HostIP  string   `json:"host_ip"`
	Prefix  int      `json:"prefix"`
	Allow   []string `json:"allow"`
}

func netRecordOf(att *netAttach) *netRecord {
	if att == nil {
		return nil
	}
	rec := &netRecord{Dev: att.Dev, MAC: att.MAC, GuestIP: att.GuestIP, HostIP: att.HostIP, Prefix: att.Prefix}
	for _, n := range att.Allow {
		rec.Allow = append(rec.Allow, n.String())
	}
	return rec
}

func (r *netRecord) attach() (*netAttach, error) {
	if r == nil {
		return nil, nil
	}
	allow, err := parseAllow(r.Allow)
	if err != nil {
		return nil, err
	}
	att := &netAttach{Dev: r.Dev, MAC: r.MAC, GuestIP: r.GuestIP, HostIP: r.HostIP, Prefix: r.Prefix, Allow: allow}
	att.cleanup = func() error { return releaseAttach(att) }
	return att, nil
}

func statePath(workDir string, id execenv.ID) string {
	return filepath.Join(workDir, "grants", string(id), stateName)
}

// createGrantDir publishes a marked directory before any machine can start.
// A crash before publication leaves only an empty staging directory.
func createGrantDir(dir string, id execenv.ID) error {
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("grant directory %q already exists or could not be checked", id)
	}
	stage, err := os.MkdirTemp(filepath.Dir(filepath.Dir(dir)), ".grant-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.WriteFile(filepath.Join(stage, incompleteName), []byte(id), 0o600); err != nil {
		return err
	}
	return os.Rename(stage, dir)
}

// saveState replaces the grant's state file: a temporary file, synced,
// renamed over the old one, then the directory synced.
func saveState(workDir string, s grantState) error {
	path := statePath(workDir, s.Spec.ID)
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return syncPath(filepath.Dir(path))
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// clearLostGrant removes grant data while keeping the durable loss receipt.
func clearLostGrant(workDir string, id execenv.ID) error {
	dir := filepath.Dir(statePath(workDir, id))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != stateName {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// loadStates inventories everything before the caller can clean up machines.
// Only a creation marker together with an absent state proves an unfinished grant.
func loadStates(workDir string) (map[execenv.ID]grantState, []string, error) {
	return readStates(workDir, os.ReadFile)
}

func readStates(workDir string, read func(string) ([]byte, error)) (map[execenv.ID]grantState, []string, error) {
	dir := filepath.Join(workDir, "grants")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	states := map[execenv.ID]grantState{}
	var orphans []string
	for _, entry := range entries {
		if !entry.IsDir() {
			return nil, nil, fmt.Errorf("unexpected entry in grant state inventory %q", entry.Name())
		}
		path := filepath.Join(dir, entry.Name())
		body, err := read(filepath.Join(path, stateName))
		if errors.Is(err, os.ErrNotExist) {
			if marker, markerErr := os.ReadFile(filepath.Join(path, incompleteName)); markerErr == nil && string(marker) == entry.Name() {
				orphans = append(orphans, path)
				continue
			}
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read grant state %q: %w", entry.Name(), err)
		}
		var s grantState
		if err := json.Unmarshal(body, &s); err != nil {
			return nil, nil, fmt.Errorf("decode grant state %q: %w", entry.Name(), err)
		}
		badIdentity := s.Epoch == "" || s.Receipt.Fence.EnvironmentEpoch != s.Epoch ||
			s.Receipt.Fence.ExecutionGrantID != s.Spec.ID || string(s.Spec.ID) != entry.Name()
		switch s.Receipt.State {
		case execenv.ControlRunning, execenv.ControlFrozen, execenv.ControlRevoked:
		default:
			return nil, nil, fmt.Errorf("invalid grant control state %q", entry.Name())
		}
		if badIdentity || execenv.ValidateSpec(s.Spec) != nil {
			return nil, nil, fmt.Errorf("invalid grant state %q", entry.Name())
		}
		states[s.Spec.ID] = s
	}
	return states, orphans, nil
}
