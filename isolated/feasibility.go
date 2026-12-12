package isolated

import (
	"github.com/sudosylabs/execenv"
	"github.com/sudosylabs/execenv/internal/capacity"
)

// Keep machine constraints out of the generic resource contract. Host
// totals can span many machines' worth of virtual CPUs and fractional MiB.
func machinePool(cfg *Config) (*capacity.Pool, error) {
	p, err := capacity.New(cfg.Capacity, cfg.Defaults, cfg.GrantMax)
	if err != nil {
		return nil, err
	}
	if p.Defaults().MemoryBytes%(1<<20) != 0 {
		return nil, execenv.ErrInvalid
	}
	cfg.GrantMax = p.Max()
	cfg.GrantMax.CPUMillis = min(32000, cfg.GrantMax.CPUMillis)
	cfg.GrantMax.MemoryBytes -= cfg.GrantMax.MemoryBytes % (1 << 20)
	return capacity.New(cfg.Capacity, cfg.Defaults, cfg.GrantMax)
}
