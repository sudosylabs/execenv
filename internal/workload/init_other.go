//go:build !linux

package workload

import (
	"time"

	"github.com/sudosylabs/execenv"
)

func RunInit([]string) error { return execenv.ErrUnavailable }

func SetGuestTime(time.Time) error { return execenv.ErrUnavailable }
