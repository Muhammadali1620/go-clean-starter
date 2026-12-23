// Package redistls_test checks REDIS_TLS with real TLS handshakes against a miniredis that serves a test
// certificate. The test process trusts its own authority through SSL_CERT_FILE, the variable Go's crypto/x509
// reads for the system roots, so the production code runs unchanged and has no setting for it.
package redistls_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"new_project/internal/core/config"
	"new_project/tests/internal/testutil"
)

// certHost is the only name in the servers' certificates.
const certHost = "localhost"

// authority signs the test servers' certificates.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// trusted is the authority this process trusts (TestMain).
var trusted *authority

func TestMain(m *testing.M) {
	var err error
	if trusted, err = newAuthority(); err != nil {
		log.Fatalf("test authority: %v", err)
	}
	f, err := os.CreateTemp("", "redistls-ca-*.pem")
	if err != nil {
		log.Fatalf("test authority: %v", err)
	}
	if err := pem.Encode(f, &pem.Block{Type: "CERTIFICATE", Bytes: trusted.cert.Raw}); err != nil {
		log.Fatalf("test authority: %v", err)
	}
	if err := f.Close(); err != nil {
		log.Fatalf("test authority: %v", err)
	}
	// Before the first handshake: Go loads the system roots once per process.
	if err := os.Setenv("SSL_CERT_FILE", f.Name()); err != nil {
		log.Fatalf("test authority: %v", err)
	}
	testutil.Main(m, testutil.AtExit(func() { _ = os.Remove(f.Name()) }))
}

func newAuthority() (*authority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "redistls test authority " + rand.Text()},
		NotBefore: time.Now().UTC().Add(-time.Hour), NotAfter: time.Now().UTC().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return &authority{cert: cert, key: key}, err
}

// startRedis serves a miniredis over TLS with a certificate for certHost signed by ca.
func startRedis(t *testing.T, ca *authority) *miniredis.Miniredis {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: certHost}, DNSNames: []string{certHost},
		NotBefore: time.Now().UTC().Add(-time.Hour), NotAfter: time.Now().UTC().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	mr, err := miniredis.RunTLS(&tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	require.NoError(t, err)
	t.Cleanup(mr.Close)
	return mr
}

// tlsCase is one server and one way to reach it.
type tlsCase struct {
	name  string
	redis config.RedisConfig
	check func(t *testing.T, err error)
}

// tlsCases are the handshakes every client must accept or refuse.
func tlsCases(t *testing.T) []tlsCase {
	t.Helper()
	other, err := newAuthority()
	require.NoError(t, err)
	good, untrusted := startRedis(t, trusted), startRedis(t, other)
	return []tlsCase{
		{"trusted", config.RedisConfig{Host: certHost, Port: good.Port(), TLS: true},
			func(t *testing.T, err error) { require.NoError(t, err) }},
		{"untrusted certificate", config.RedisConfig{Host: certHost, Port: untrusted.Port(), TLS: true},
			func(t *testing.T, err error) {
				var want x509.UnknownAuthorityError
				require.ErrorAs(t, err, &want)
			}},
		{"wrong host name", config.RedisConfig{Host: "127.0.0.1", Port: good.Port(), TLS: true},
			func(t *testing.T, err error) {
				var want x509.HostnameError
				require.ErrorAs(t, err, &want)
			}},
		{"TLS off against a TLS server", config.RedisConfig{Host: certHost, Port: good.Port()},
			func(t *testing.T, err error) { require.Error(t, err) }},
	}
}
