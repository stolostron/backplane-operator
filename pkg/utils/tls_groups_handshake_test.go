// Copyright Contributors to the Open Cluster Management project

package utils

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
)

func TestWebhookTLSConfigOptionHandshake(t *testing.T) {
	t.Run("configured supported group completes a handshake", func(t *testing.T) {
		profile := &configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS13,
			Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP384r1},
		}
		option, _, _, _, err := WebhookTLSConfigOption(profile, false)
		if err != nil {
			t.Fatalf("WebhookTLSConfigOption() error = %v", err)
		}

		serverConfig := &tls.Config{Certificates: []tls.Certificate{handshakeTestCertificate(t)}}
		option(serverConfig)
		clientErr, serverErr := runTLSGroupHandshake(t, serverConfig, []tls.CurveID{tls.CurveP384})
		if clientErr != nil || serverErr != nil {
			t.Fatalf("TLS handshake failed: client error = %v, server error = %v", clientErr, serverErr)
		}
	})

	t.Run("disjoint supported groups are rejected", func(t *testing.T) {
		profile := &configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS13,
			Groups:        []configv1.TLSGroup{configv1.TLSGroupSecP384r1},
		}
		option, _, _, _, err := WebhookTLSConfigOption(profile, false)
		if err != nil {
			t.Fatalf("WebhookTLSConfigOption() error = %v", err)
		}

		serverConfig := &tls.Config{Certificates: []tls.Certificate{handshakeTestCertificate(t)}}
		option(serverConfig)
		clientErr, serverErr := runTLSGroupHandshake(t, serverConfig, []tls.CurveID{tls.CurveP256})
		if clientErr == nil || serverErr == nil {
			t.Fatalf("handshake with disjoint groups unexpectedly succeeded: client error = %v, server error = %v", clientErr, serverErr)
		}
	})

	t.Run("omitted groups leave Go defaults unset", func(t *testing.T) {
		option, _, _, _, err := WebhookTLSConfigOption(&configv1.TLSProfileSpec{
			MinTLSVersion: configv1.VersionTLS13,
		}, false)
		if err != nil {
			t.Fatalf("WebhookTLSConfigOption() error = %v", err)
		}
		config := &tls.Config{}
		option(config)
		if config.CurvePreferences != nil {
			t.Errorf("CurvePreferences = %v, want nil for Go defaults", config.CurvePreferences)
		}
	})
}

func runTLSGroupHandshake(
	t *testing.T,
	serverConfig *tls.Config,
	clientGroups []tls.CurveID,
) (error, error) {
	t.Helper()

	serverConn, clientConn := net.Pipe()
	server := tls.Server(serverConn, serverConfig)
	client := tls.Client(clientConn, &tls.Config{
		MinVersion:         tls.VersionTLS13,
		CurvePreferences:   clientGroups,
		InsecureSkipVerify: true, // Test certificate is deliberately self-signed.
	})
	serverHandshake := make(chan error, 1)
	go func() {
		serverHandshake <- server.Handshake()
	}()

	clientErr := client.Handshake()
	if clientErr != nil {
		_ = clientConn.Close()
		_ = serverConn.Close()
	}
	serverErr := <-serverHandshake
	_ = clientConn.Close()
	_ = serverConn.Close()

	return clientErr, serverErr
}

func handshakeTestCertificate(t *testing.T) tls.Certificate {
	t.Helper()

	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate test key: %v", err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "tls-group-test"},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatalf("failed to create test certificate: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{certificateDER},
		PrivateKey:  privateKey,
	}
}
