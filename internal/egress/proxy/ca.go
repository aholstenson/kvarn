package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"sync"
	"time"

	"crypto/tls"
	"fmt"
)

// CA is a self-signed certificate authority used to sign on-the-fly leaf
// certificates for hosts the proxy intercepts. The CA's private key never
// leaves the orchestrator process; only the public certificate (PEM bytes)
// is published to the VM.
type CA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	pemCert []byte

	mu    sync.Mutex
	cache map[string]*tls.Certificate
	// now is the clock leaf certificates are issued and checked against.
	now func() time.Time
}

// leafLifetime is how long a leaf certificate is valid, and leafRenewBefore
// how long before its end the cache stops handing it out. A VM can live for
// days when its session is suspended and resumed, and a cached leaf would
// otherwise be served after it expired. The margin also covers a guest clock
// that runs a little ahead of the host's.
const (
	leafLifetime    = 24 * time.Hour
	leafRenewBefore = 4 * time.Hour
)

// GenerateCA creates a fresh ephemeral CA. The returned PEM bytes are safe
// to write into the cloud-init seed; the private key stays on the CA.
func GenerateCA() (*CA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate CA key: %w", err)
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate CA serial: %w", err)
	}

	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "kvarn ephemeral CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("self-sign CA cert: %w", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse CA cert: %w", err)
	}

	pemCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	return &CA{
		cert:    cert,
		key:     key,
		pemCert: pemCert,
		cache:   make(map[string]*tls.Certificate),
		now:     time.Now,
	}, nil
}

// CertPEM returns the CA certificate in PEM form.
func (c *CA) CertPEM() []byte { return c.pemCert }

// LeafCert returns a TLS certificate valid for the given host, generating
// (and caching) one if necessary. The certificate is signed by this CA. A
// cached certificate is replaced well before it expires, and no certificate is
// valid past the CA's own end, because the guest rejects it from then on.
func (c *CA) LeafCert(host string) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.clock()
	if cert, ok := c.cache[host]; ok {
		if cert.Leaf != nil && now.Add(leafRenewBefore).Before(cert.Leaf.NotAfter) {
			return cert, nil
		}
		delete(c.cache, host)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key: %w", err)
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("generate leaf serial: %w", err)
	}

	notAfter := now.Add(leafLifetime)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{host},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, c.cert, &leafKey.PublicKey, c.key)
	if err != nil {
		return nil, fmt.Errorf("sign leaf cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse leaf cert: %w", err)
	}

	cert := &tls.Certificate{
		Certificate: [][]byte{der, c.cert.Raw},
		PrivateKey:  leafKey,
		Leaf:        leaf,
	}
	c.cache[host] = cert
	return cert, nil
}

func (c *CA) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now()
}
