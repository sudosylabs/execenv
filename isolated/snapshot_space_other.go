//go:build !linux && !darwin

package isolated

import (
	"os"

	"github.com/sudosylabs/execenv"
)

func snapshotAvailable(string) (int64, error)         { return 0, execenv.ErrUnavailable }
func fileIdentity(os.FileInfo) (snapshotFileID, bool) { return snapshotFileID{}, false }
