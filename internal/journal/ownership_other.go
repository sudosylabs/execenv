//go:build !unix

package journal

import "os"

// The production handoff is Unix-only. Never assert a successful rollback
// of an unknown ownership callback on another platform.
func restoreOwnership(string, os.FileInfo) error { return os.ErrInvalid }
