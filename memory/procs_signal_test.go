package memory

import (
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestSignalAndProcessLogAgree(t *testing.T) {
	for signal, number := range signals {
		t.Run(string(signal), func(t *testing.T) {
			e := &environment{processes: newProcessLog()}
			p, err := e.startProcess(t.Context(), execenv.ProcessSpec{Tag: "job", PTY: &execenv.Window{}})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Signal(signal); err != nil {
				t.Fatal(err)
			}
			status, _, err := p.Wait()
			if err != nil || status.Signal != number {
				t.Fatalf("status: %+v, %v", status, err)
			}
			page, err := e.processes.log.Page(0, 10)
			if err != nil || len(page.Events) != 2 || page.Events[1].PID != p.PID() || page.Events[1].Signal != status.Signal {
				t.Fatalf("signal %v events: %+v, %v", signal, page, err)
			}
		})
	}
}
