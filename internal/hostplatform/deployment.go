package hostplatform

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Maintenance is the manager's durable intent. Holding admission precedes
// selection. A confirmed release can finish reopening admission on replay
// without publishing again or disturbing newly acquired grants.
type Maintenance struct {
	Root       string
	Owner      string
	Generation string
	Previous   string
	Phase      string
	Restart    bool
	Enable     bool
	Reopen     bool
}

const (
	Holding    = "holding"
	Publishing = "publishing"
	Confirmed  = "confirmed"
)

func (m Maintenance) Acknowledgement() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(m.Owner)))[:32]
}

func marker(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), ".execenv-maintenance")
}

func ReadMaintenance(configPath string) (Maintenance, error) {
	raw, err := os.ReadFile(marker(configPath))
	if errors.Is(err, os.ErrNotExist) {
		return Maintenance{}, nil
	}
	if err != nil {
		return Maintenance{}, err
	}
	var m Maintenance
	if json.Unmarshal(raw, &m) != nil || m.Owner == "" || (m.Phase != Holding && m.Phase != Publishing && m.Phase != Confirmed) {
		return Maintenance{}, errors.New("invalid host maintenance record")
	}
	return m, nil
}

func (m Maintenance) Save(configPath string) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(configPath), ".maintenance-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), marker(configPath)); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(configPath))
}

func (m Maintenance) Clear(configPath string) error {
	current, err := ReadMaintenance(configPath)
	if err != nil {
		return err
	}
	if current.Owner != m.Owner {
		return errors.New("maintenance ownership changed")
	}
	if err := os.Remove(marker(configPath)); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(configPath))
}

// SyncDir makes a same-directory rename durable on the deployment host.
func SyncDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Release names are single, manager-generated path components.
func ReleaseName(name string) bool {
	if !strings.HasPrefix(name, "release-") || len(name) <= len("release-") {
		return false
	}
	for _, r := range strings.TrimPrefix(name, "release-") {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
