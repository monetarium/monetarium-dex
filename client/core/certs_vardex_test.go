package core

import (
	"crypto/x509"
	"encoding/pem"
	"testing"

	"decred.org/dcrdex/dex"
)

func TestVARDEXTestnetCert(t *testing.T) {
	const host = "vardex.testnet.monetarium.online"
	certB, err := parseCert(host+":7232", nil, dex.Testnet)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(certB)
	if block == nil {
		t.Fatal("no PEM block in the CertStore entry")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.VerifyHostname(host); err != nil {
		t.Fatal(err)
	}
}
