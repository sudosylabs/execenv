//go:build !linux

package isolated

import "os"

func lockMachine(string) (*os.File, error) { return nil, nil }
