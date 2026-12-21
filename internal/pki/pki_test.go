package pki

import (
	"crypto/x509"
	"encoding/pem"
	"net"
	"testing"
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
