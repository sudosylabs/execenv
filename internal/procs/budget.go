package procs

import "github.com/sudosylabs/execenv"

// Budget accounts for retained capacity including completed commands. The
// guest and the host charge the same amounts to make restart predictable.
type Budget struct {
	entries   int
	history   int64
	cells     int
	specBytes int
}

func Reservation(spec execenv.ProcessSpec) Budget {
	u := Budget{entries: 1, history: max(spec.HistoryBytes, execenv.RecoveryHistoryBytes), specBytes: execenv.ProcessSpecBytes(spec)}
	if spec.PTY != nil {
		u.cells = execenv.MaxWindowCells
	} else {
		u.history *= 2
	}
	return u
}

func (u *Budget) Add(b Budget) {
	u.entries += b.entries
	u.history += b.history
	u.cells += b.cells
	u.specBytes += b.specBytes
}

func (u Budget) Fits() bool {
	return u.entries <= execenv.MaxRetainedProcesses && u.history <= execenv.MaxRetainedHistoryBytes && u.cells <= execenv.MaxRetainedScreenCells && u.specBytes <= execenv.MaxRetainedSpecBytes
}

// reserveLocked includes in-progress starts. During a replacement keep room
// to restore the previous incarnation if starting its replacement fails.
func (m *Manager) reserveLocked(spec execenv.ProcessSpec, old *proc, live bool) (Budget, error) {
	charge := Reservation(spec)
	var total Budget
	running := 0
	for _, p := range m.procs {
		if p == old {
			if p.attached != 0 || p.streaming != 0 || !p.streamDone {
				charge.Add(p.charge)
			} else {
				charge.history = max(charge.history, p.charge.history)
				charge.cells = max(charge.cells, p.charge.cells)
				charge.specBytes = max(charge.specBytes, p.charge.specBytes)
			}
			continue
		}
		if !p.exited {
			running++
		}
		total.Add(p.charge)
	}
	for p := range m.retired {
		total.Add(p.charge)
	}
	total.Add(charge)
	if !total.Fits() || live && running >= execenv.MaxProcesses {
		return Budget{}, execenv.ErrBusy
	}
	return charge, nil
}

// retireLocked keeps an old incarnation charged until its last reader
// detaches and the output has drained.
func (p *proc) retireLocked() {
	if p.attached == 0 && p.streaming == 0 && p.streamDone {
		delete(p.m.retired, p)
	}
}
