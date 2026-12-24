// Package pki generates mTLS Certificate Authorities and leaf certificates for
// Nomad servers and workers using Go's standard crypto/x509 library.
package pki

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

const (
	defaultCADays   = 3650 // 10 years
	defaultLeafDays = 1825 // 5 years
)

// LeafSpec describes the identity and Subject Alternative Names for a Nomad
// server or client leaf certificate.
type LeafSpec struct {
	CommonName  string
	DNSNames    []string
	IPAddresses []net.IP
	ValidDays   int
}

// GenerateCA creates a self-signed ECDSA P-256 Certificate Authority bundle.
func GenerateCA(commonName string, validDays int) (certPEM, keyPEM []byte, err error) {
	if commonName == "" {
		commonName = "upnomad-ca"
	}
	if validDays <= 0 {
		validDays = defaultCADays
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate CA key: %w", err)
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}

	now := time.Now().UTC().Add(-5 * time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"upnomad"},
		},
		NotBefore:             now,
		NotAfter:              now.Add(time.Duration(validDays) * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, fmt.Errorf("create CA certificate: %w", err)
	}

	caKeyPEM, err := encodeKeyPEM(priv)
	if err != nil {
		return nil, nil, err
	}
	return encodeCertPEM(der), caKeyPEM, nil
}

// IssueLeaf signs a leaf certificate (suitable for Nomad mTLS server or client)
// using the supplied CA certificate and private key PEM bytes.
func IssueLeaf(caCertPEM, caKeyPEM []byte, spec LeafSpec) (certPEM, keyPEM []byte, err error) {
	caCert, caKey, err := parseCA(caCertPEM, caKeyPEM)
	if err != nil {
		return nil, nil, err
	}
	if spec.CommonName == "" {
		return nil, nil, fmt.Errorf("leaf CommonName must not be empty")
	}
	validDays := spec.ValidDays
	if validDays <= 0 {
		validDays = defaultLeafDays
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate leaf key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}

	now := time.Now().UTC().Add(-5 * time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   spec.CommonName,
			Organization: []string{"upnomad"},
		},
		NotBefore:             now,
		NotAfter:              now.Add(time.Duration(validDays) * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		DNSNames:              dedupeStrings(spec.DNSNames),
		IPAddresses:           dedupeIPs(spec.IPAddresses),
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &priv.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("sign leaf certificate: %w", err)
	}

	leafCertPEM := encodeCertPEM(der)
	leafKeyPEM, err := encodeKeyPEM(priv)
	if err != nil {
		return nil, nil, err
	}
	return leafCertPEM, leafKeyPEM, nil
}

// SavePair writes certificate (0644) and private key (0600) files into dir.
func SavePair(dir, baseName string, certPEM, keyPEM []byte) (string, string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("create pki dir: %w", err)
	}
	certPath := filepath.Join(dir, baseName+".pem")
	keyPath := filepath.Join(dir, baseName+"-key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return "", "", err
	}
	return certPath, keyPath, nil
}

func parseCA(certPEM, keyPEM []byte) (*x509.Certificate, crypto.Signer, error) {
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, nil, fmt.Errorf("invalid CA certificate PEM")
	}
	caCert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse CA cert: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, fmt.Errorf("invalid CA private key PEM")
	}
	if keyAny, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
		switch k := keyAny.(type) {
		case *ecdsa.PrivateKey:
			return caCert, k, nil
		case *rsa.PrivateKey:
			return caCert, k, nil
		default:
			return nil, nil, fmt.Errorf("unsupported CA private key algorithm %T", keyAny)
		}
	}
	if ecKey, err := x509.ParseECPrivateKey(keyBlock.Bytes); err == nil {
		return caCert, ecKey, nil
	}
	if rsaKey, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes); err == nil {
		return caCert, rsaKey, nil
	}
	return nil, nil, fmt.Errorf("parse CA private key: unsupported PEM key format")
}

func encodeCertPEM(der []byte) []byte {
	var buf bytes.Buffer
	_ = pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	return buf.Bytes()
}

func encodeKeyPEM(priv *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal ECDSA key: %w", err)
	}
	var buf bytes.Buffer
	if err := pem.Encode(&buf, &pem.Block{Type: "PRIVATE KEY", Bytes: der}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate serial: %w", err)
	}
	return n, nil
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func dedupeIPs(in []net.IP) []net.IP {
	seen := make(map[string]struct{}, len(in))
	out := make([]net.IP, 0, len(in))
	for _, ip := range in {
		if ip == nil {
			continue
		}
		k := ip.String()
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, ip)
		}
	}
	return out
}
