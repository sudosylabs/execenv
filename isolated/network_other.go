//go:build !linux

package isolated

import "github.com/sudosylabs/execenv"

func setupAllowlist(netAttach, []string) (*netAttach, error) {
	return nil, execenv.ErrUnavailable
}

func cleanStaleLinks([]*netAttach) error { return nil }

func releaseAttach(*netAttach) error { return nil }
