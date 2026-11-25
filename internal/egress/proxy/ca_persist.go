package proxy

import (
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"
)

// KeyPEM returns the CA private key in PEM form. A suspended VM keeps the CA
// its guest trusts, so the key must be written to disk next to the snapshot
// and loaded again with LoadCA on resume. The caller must keep the bytes
// private (mode 0600): whoever holds them can sign certificates the guest
// accepts for any host.
func (c *CA) KeyPEM() ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(c.key)
	if err != nil {
		return nil, fmt.Errorf("marshal CA key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// NotAfter returns the time when the CA certificate expires. After this time
// the guest rejects every certificate the CA signs.
func (c *CA) NotAfter() time.Time { return c.cert.NotAfter }

// LoadCA rebuilds a CA from the PEM forms that CertPEM and KeyPEM return. It
// makes sure that the key belongs to the certificate, because a mismatched
// pair signs leaf certificates that no guest accepts.
func LoadCA(certPEM, keyPEM []byte) (*CA, error) {
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return nil, errors.New("CA certificate is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate: %w", err)
	}
	if !cert.IsCA {
		return nil, errors.New("certificate is not a CA")
	}

	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil || keyBlock.Type != "EC PRIVATE KEY" {
		return nil, errors.New("CA key is not a PEM EC private key")
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA key: %w", err)
	}

	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("CA key does not match the CA certificate")
	}

	return &CA{
		cert:    cert,
		key:     key,
		pemCert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}),
		cache:   make(map[string]*tls.Certificate),
	}, nil
}
