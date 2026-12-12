package rpclimits_test

import (
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"testing"

	_ "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
	_ "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/rpclimits"
)

func TestEveryGeneratedProcedureHasLimits(t *testing.T) {
	for _, pkg := range []protoreflect.FullName{"execenv.v1", "execenv.guest.v1"} {
		count := 0
		protoregistry.GlobalFiles.RangeFilesByPackage(pkg, func(file protoreflect.FileDescriptor) bool {
			services := file.Services()
			for i := range services.Len() {
				svc := services.Get(i)
				for j := range svc.Methods().Len() {
					procedure := "/" + string(svc.FullName()) + "/" + string(svc.Methods().Get(j).Name())
					in, out := rpclimits.Envelope(procedure)
					if in <= 0 || out <= 0 {
						t.Errorf("%s: unbounded envelope", procedure)
					}
					count++
				}
			}
			return true
		})
		if count == 0 {
			t.Fatalf("no generated procedures in %s", pkg)
		}
	}
}

func TestUnknownProcedureIsAProgrammingError(t *testing.T) {
	for _, path := range []string{"/execenv.v1.HostService/NewMethod", "/execenv.v1.NewService/Hello"} {
		t.Run(path, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("unlisted procedure received limits")
				}
			}()
			rpclimits.Envelope(path)
		})
	}
}
