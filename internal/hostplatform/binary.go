package hostplatform

import (
	"cmp"
	"os/exec"
	"path/filepath"
)

// LookBinary honors an explicitly configured executable. An unavailable
// explicit path must never silently select another program on PATH.
func LookBinary(configured, fallback string) (string, error) {
	found, err := exec.LookPath(cmp.Or(configured, fallback))
	if err != nil {
		return "", err
	}
	return filepath.Abs(found)
}
