package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerationRejectsUnlistedProcedure(t *testing.T) {
	const procedure = "/execenv.v1.NewService/Hello"
	const client = `package sample
import (
    connect "connectrpc.com/connect"
)
const NewServiceHelloProcedure = "` + procedure + `"
func newClient(opts ...connect.ClientOption) {
    _=connect.NewClient[string,string](nil,NewServiceHelloProcedure,connect.WithClientOptions(opts...))
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.connect.go")
	if err := os.WriteFile(path, []byte(client), 0600); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(dir, bound)
	if err == nil || !strings.Contains(err.Error(), procedure) {
		t.Fatalf("generation accepted an unlisted procedure or failed to identify it: %v", err)
	}
}
