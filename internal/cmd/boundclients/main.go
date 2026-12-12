// Command boundclients runs after protoc-gen-connect-go. Connect supports
// conditional options on handlers only. Route each generated client
// constructor through the same procedure table at generation time.
package main

import (
	"fmt"
	"go/format"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if err := filepath.WalkDir("internal/gen", bound); err != nil {
		log.Fatal(err)
	}
}

func bound(path string, entry fs.DirEntry, err error) error {
	if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".connect.go") {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	source := string(raw)
	const ctor = "connect.NewClient["
	if !strings.Contains(source, ctor) || strings.Count(source, ctor) != strings.Count(source, "connect.WithClientOptions(opts...)") {
		return fmt.Errorf("unrecognized Connect client constructors in %s", path)
	}
	source = strings.ReplaceAll(source, ctor, "rpclimits.NewClient[")
	source = strings.Replace(source, "import (", "import (\n\trpclimits \"github.com/sudosylabs/execenv/internal/rpclimits\"", 1)
	formatted, err := format.Source([]byte(source))
	if err != nil {
		return err
	}
	return os.WriteFile(path, formatted, 0644)
}
