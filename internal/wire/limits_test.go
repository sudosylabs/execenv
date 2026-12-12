package wire

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/sudosylabs/execenv"
	guestv1 "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1"
	"github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1/guestv1connect"
	execenvv1 "github.com/sudosylabs/execenv/internal/gen/execenv/v1"
	"github.com/sudosylabs/execenv/internal/gen/execenv/v1/execenvv1connect"
	"github.com/sudosylabs/execenv/internal/rpclimits"
)

func TestReceiveErrorsPreserveCauseWithoutPrivateText(t *testing.T) {
	private := errors.New("private text")
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		combined := errors.Join(private, cause)
		for _, err := range []error{Error(combined), HeaderError(combined), HostError("read", combined)} {
			if strings.Contains(err.Error(), private.Error()) || !errors.Is(err, cause) {
				t.Fatalf("unexpected error %v", err)
			}
		}
	}
	for _, test := range []struct{ transport, want error }{
		{nil, execenv.ErrInvalid},
		{connect.NewError(connect.CodeResourceExhausted, private), execenv.ErrTooLarge},
		{connect.NewError(connect.CodeCanceled, private), context.Canceled},
		{connect.NewError(connect.CodeDeadlineExceeded, private), context.DeadlineExceeded},
	} {
		err := HeaderError(test.transport)
		if strings.Contains(err.Error(), private.Error()) || !errors.Is(HostError("receive", err), test.want) {
			t.Fatalf("unexpected header error %v", err)
		}
	}
}

func TestCompressedAndPlainEnvelopes(t *testing.T) {
	for _, path := range []string{execenvv1connect.HostServiceHelloProcedure, guestv1connect.AgentServiceHelloProcedure, guestv1connect.AgentServiceWriteFileProcedure, execenvv1connect.FileServiceWriteFileProcedure} {
		t.Run(path, func(t *testing.T) {
			// Exercise framing independently of application validation with a
			// protobuf whose encoded size can be varied one byte at a time.
			h := connect.NewUnaryHandler(path, func(ctx context.Context, r *connect.Request[execenvv1.HelloResponse]) (*connect.Response[execenvv1.HelloResponse], error) {
				return connect.NewResponse(&execenvv1.HelloResponse{}), nil
			}, Limits())
			srv := httptest.NewServer(h)
			defer srv.Close()
			limit, _ := rpclimits.Envelope(path)
			for _, gzip := range []bool{false, true} {
				var opts []connect.ClientOption
				if gzip {
					opts = append(opts, connect.WithSendGzip())
				}
				c := connect.NewClient[execenvv1.HelloResponse, execenvv1.HelloResponse](srv.Client(), srv.URL+path, opts...)
				for _, n := range []int{limit - 1, limit, limit + 1} {
					msg := &execenvv1.HelloResponse{Release: strings.Repeat("x", n-4)}
					if proto.Size(msg) != n {
						t.Fatal("incorrect envelope fixture")
					}
					_, err := c.CallUnary(t.Context(), connect.NewRequest(msg))
					if n <= limit && err != nil || n > limit && !errors.Is(HostError("test", err), execenv.ErrTooLarge) {
						t.Errorf("size %d gzip=%v: %v", n, gzip, err)
					}
				}
			}
		})
	}
}
func TestDecodedChunkLimits(t *testing.T) {
	for _, n := range []int{0, ChunkSize - 1, ChunkSize, ChunkSize + 1} {
		r := ChunkReader{Next: func() ([]byte, bool, error) { return make([]byte, n), true, nil }}
		_, err := r.Read(make([]byte, 1))
		if n == 0 && !errors.Is(err, execenv.ErrInvalid) || n > ChunkSize && !errors.Is(err, execenv.ErrTooLarge) || n > 0 && n <= ChunkSize && err != nil {
			t.Errorf("%d: %v", n, err)
		}
	}
}

// Use handlers without size limits so only the client bounds each reply.
func TestClientScreenReplyBoundary(t *testing.T) {
	for _, procedure := range []string{guestv1connect.AgentServiceProcessScreenProcedure, execenvv1connect.ProcessServiceGetScreenProcedure} {
		t.Run(procedure, func(t *testing.T) {
			_, limit := rpclimits.Envelope(procedure)
			for _, n := range []int{limit, limit + 1} {
				msg := &execenvv1.Screen{Data: make([]byte, n-5)}
				if proto.Size(msg) != n {
					t.Fatal("incorrect envelope fixture")
				}
				var got *connect.Response[execenvv1.Screen]
				var err error
				if procedure == guestv1connect.AgentServiceProcessScreenProcedure {
					srv := httptest.NewServer(connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[guestv1.ProcessScreenRequest]) (*connect.Response[execenvv1.Screen], error) {
						return connect.NewResponse(msg), nil
					}))
					c := guestv1connect.NewAgentServiceClient(srv.Client(), srv.URL)
					got, err = c.ProcessScreen(t.Context(), connect.NewRequest(&guestv1.ProcessScreenRequest{}))
					srv.Close()
				} else {
					srv := httptest.NewServer(connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[execenvv1.GetScreenRequest]) (*connect.Response[execenvv1.Screen], error) {
						return connect.NewResponse(msg), nil
					}))
					c := execenvv1connect.NewProcessServiceClient(srv.Client(), srv.URL)
					got, err = c.GetScreen(t.Context(), connect.NewRequest(&execenvv1.GetScreenRequest{}))
					srv.Close()
				}
				if n == limit && (err != nil || proto.Size(got.Msg) != n) || n > limit && !errors.Is(HostError("screen", err), execenv.ErrTooLarge) {
					t.Errorf("reply size %d: %v", n, err)
				}
			}
		})
	}
}
