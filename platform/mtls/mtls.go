// Package mtls builds the TLS configurations of a mutually authenticated link (ADR 0083): the server requires a client
// certificate from its CA with one expected name, and the client trusts only that CA. TLS 1.3 only; there is no
// plaintext fallback.
package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"slices"
)

// ServerConfig serves certFile and keyFile and accepts only a client whose certificate chains to clientCAFile and
// names clientName as a DNS SAN.
func ServerConfig(certFile, keyFile, clientCAFile, clientName string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("mtls: server certificate: %w", err)
	}
	pool, err := loadPool(clientCAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		// Runs after the chain is verified, so the leaf is from clientCAFile's CA.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !slices.Contains(cs.PeerCertificates[0].DNSNames, clientName) {
				return fmt.Errorf("mtls: client certificate does not name %s", clientName)
			}
			return nil
		},
	}, nil
}

// ClientConfig presents certFile and keyFile and trusts only rootCAFile. The server name to verify is the dialled
// host, which gRPC fills in from the target.
func ClientConfig(certFile, keyFile, rootCAFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("mtls: client certificate: %w", err)
	}
	pool, err := loadPool(rootCAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, RootCAs: pool}, nil
}

func loadPool(file string) (*x509.CertPool, error) {
	data, err := os.ReadFile(file) //nolint:gosec // a path from the service's own configuration
	if err != nil {
		return nil, fmt.Errorf("mtls: CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, errors.New("mtls: CA file holds no PEM certificate")
	}
	return pool, nil
}
