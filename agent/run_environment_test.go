package agent

import (
	"slices"
	"testing"

	"github.com/sudosylabs/execenv"
)

func TestDirectCommandEnvironment(t *testing.T) {
	t.Setenv("JAVA_HOME", "/opt/java/openjdk")
	t.Setenv("PATH", "/usr/local/go/bin:/opt/java/openjdk/bin:/usr/bin")
	env := environment("/scratch", "/workspace", execenv.ProcessSpec{})
	for _, entry := range []string{"HOME=/scratch", "TMPDIR=/scratch", "JAVA_HOME=/opt/java/openjdk", "PATH=/usr/local/go/bin:/opt/java/openjdk/bin:/usr/bin"} {
		if !slices.Contains(env, entry) {
			t.Fatal("missing toolchain or writable scratch variable")
		}
	}
}
