package pki

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestGenerateCAAndIssueLeaf(t *testing.T) {
	caCertPEM, caKeyPEM, err := GenerateCA("test-ca", 365)
	if err != nil {
		t.Fatalf("GenerateCA: %v", err)
	}

	leafCertPEM, _, err := IssueLeaf(caCertPEM, caKeyPEM, LeafSpec{
		CommonName:  "server.global.nomad",
		DNSNames:    []string{"server.global.nomad", "localhost"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("100.64.0.10")},
	})
	if err != nil {
		t.Fatalf("IssueLeaf: %v", err)
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caCertPEM) {
		t.Fatal("failed adding CA cert to pool")
	}

	block, _ := pem.Decode(leafCertPEM)
	if block == nil {
		t.Fatal("expected PEM block for leaf cert")
	}
	leafCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}

	if _, err := leafCert.Verify(x509.VerifyOptions{
		DNSName: "100.64.0.10",
		Roots:   roots,
	}); err != nil {
		t.Fatalf("Verify leaf IP SAN failed: %v", err)
	}

	if _, err := leafCert.Verify(x509.VerifyOptions{
		DNSName:   "server.global.nomad",
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Fatalf("Verify leaf ClientAuth EKU failed: %v", err)
	}
}

func TestIssueLeafWithRSACA(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Minute)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "rsa-existing-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	caCertPEM := encodeCertPEM(caDER)
	caKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})

	leafPEM, _, err := IssueLeaf(caCertPEM, caKeyPEM, LeafSpec{
		CommonName:  "client.global.nomad",
		DNSNames:    []string{"client.global.nomad"},
		IPAddresses: []net.IP{net.ParseIP("100.81.175.107")},
	})
	if err != nil {
		t.Fatalf("IssueLeaf with RSA CA failed: %v", err)
	}

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caCertPEM)
	blk, _ := pem.Decode(leafPEM)
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "100.81.175.107", Roots: roots}); err != nil {
		t.Fatalf("RSA-CA signed leaf verify failed: %v", err)
	}
}
