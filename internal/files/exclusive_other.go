//go:build unix && !linux && !darwin

package files

import "errors"

func renameExclusiveAt(int, string, int, string) error {
	return errors.ErrUnsupported
}
