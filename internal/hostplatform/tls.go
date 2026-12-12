package hostplatform

import (
	"crypto/tls"
	"crypto/x509"
	"os"

	"github.com/sudosylabs/execenv"
)

// ServerTLS loads the host's configured credentials. A client certificate
// is mandatory when it is the sole authentication method.
func ServerTLS(certPath, keyPath, clientCA string, hasToken bool) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, execenv.Error("tls", execenv.ErrInvalid)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	if clientCA != "" {
		raw, err := os.ReadFile(clientCA)
		pool := x509.NewCertPool()
		if err != nil || !pool.AppendCertsFromPEM(raw) {
			return nil, execenv.Error("tls", execenv.ErrInvalid)
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		if hasToken {
			cfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}
	return cfg, nil
}
