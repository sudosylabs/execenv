package remote

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRemoteCredentialTransportDoesNotFollowRedirects(t *testing.T) {
	var secondCalls atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		secondCalls.Add(1)
	}))
	t.Cleanup(second.Close)
	protos := &http.Protocols{}
	protos.SetUnencryptedHTTP2(true)
	endpoint := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("configured endpoint did not receive authentication")
		}
		http.Redirect(w, r, second.URL, http.StatusTemporaryRedirect)
	}
	for name, window := range map[string]int{"interactive": 64 << 10, "bulk": 1 << 20} {
		t.Run(name, func(t *testing.T) {
			local := httptest.NewUnstartedServer(http.HandlerFunc(endpoint))
			local.Config.Protocols = protos
			local.Start()
			defer local.Close()
			client, transport := httpClient(Config{Token: []byte("fixture"), Security: SecurityInsecureLocal}, window)
			defer transport.CloseIdleConnections()
			resp, err := client.Get(local.URL)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusTemporaryRedirect {
				t.Fatalf("redirect status = %d", resp.StatusCode)
			}
		})
	}

	t.Run("hello", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(endpoint), Protocols: protos}
		defer srv.Close()
		go func() { _ = srv.Serve(ln) }()
		client, err := New(Config{Address: ln.Addr().String(), Token: []byte("fixture"), Security: SecurityInsecureLocal})
		if err == nil {
			client.Close()
			t.Fatal("Hello accepted a redirect")
		}
	})
	if n := secondCalls.Load(); n != 0 {
		t.Fatalf("redirected RPC reached the second origin %d times", n)
	}
}
