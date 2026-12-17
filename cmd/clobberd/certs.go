// The cell CA generator (W6-A5, docs/MILESTONES.md "M5.2"): -gen-cell-ca writes everything a
// single cell needs to serve its mTLS router listener, and everything one router needs to dial
// it. It is a one-shot operator command, not something clobberd does at boot: run it once per
// cell (or once per fleet, sharing a CA across cells a router talks to), ship the three files it
// names into place, then start clobberd with -router-listen and clobber-router with
// -client-cert/-client-key/-ca pointing at them.
//
// -gen-cell-leaf is the second half, and it exists because the first one is deliberately one
// shot (CLO-67, 2026-09-01). A cell on a second box needs a server leaf valid for the address
// the router dials it at, and the CA refuses to reissue, correctly: reissuing invalidates every
// leaf already signed. So there had to be a way to add a leaf rather than to start over. It
// reads ca.crt and ca.key from -certs-dir, writes cell.crt and cell.key for the SANs in
// -cert-hosts into -leaf-out, and touches nothing else. The router needs no restart and no new
// file: it already trusts the CA, so it already trusts the leaf.
//
// This is what makes an ephemeral cell possible without sharing a private key between boxes, and
// it is the same call a production launch template makes at boot, for its own address, with the
// CA key reachable for the length of the call and no longer.
//
// ECDSA P-256 throughout: small keys and certs, fast handshakes, and the curve every current TLS
// stack supports without opt-in. The CA lives ten years because rotating it means reissuing every
// leaf that trusts it; the two leaves live one year, the ordinary operational lifetime, and get
// reissued from the same CA without disturbing it.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// caValidity and leafValidity are the two lifetimes -gen-cell-ca writes. Kept as named constants
// because TestGenCellCA checks the certs it wrote fall inside them.
const (
	caValidity   = 10 * 365 * 24 * time.Hour
	leafValidity = 365 * 24 * time.Hour
)

// certKeyPerm is the file mode every private key -gen-cell-ca writes gets: owner read-write only,
// nothing for group or other. A key readable by anything else on the box is not a secret.
const certKeyPerm = 0o600

// genCellCA writes ca.crt, ca.key, cell.crt, cell.key, router.crt and router.key into dir: a CA,
// a server leaf for the cell's -router-listen (SANs localhost, 127.0.0.1, plus extraHosts), and a
// client leaf for the router's -client-cert/-client-key. All ECDSA P-256. It refuses to overwrite
// an existing ca.crt: regenerating the CA out from under leaves it already signed silently breaks
// every cert issued against the old one, and that is a decision an operator makes on purpose, not
// a flag's default behaviour.
func genCellCA(dir string, extraHosts []string, stdout io.Writer) error {
	if dir == "" {
		return fmt.Errorf("-certs-dir is required with -gen-cell-ca")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("certs: creating %s: %w", dir, err)
	}
	caCrtPath := filepath.Join(dir, "ca.crt")
	if _, err := os.Stat(caCrtPath); err == nil {
		return fmt.Errorf("certs: %s already exists; -gen-cell-ca refuses to overwrite an existing CA "+
			"(reissuing it silently invalidates every leaf already signed by it)", caCrtPath)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("certs: checking %s: %w", caCrtPath, err)
	}

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("certs: generating the CA key: %w", err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          mustSerial(),
		Subject:               pkix.Name{CommonName: "Clobber cell CA"},
		NotBefore:             now.Add(-5 * time.Minute), // clock skew margin
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return fmt.Errorf("certs: signing the CA cert: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return fmt.Errorf("certs: parsing the freshly signed CA cert: %w", err)
	}

	dnsNames, ips := splitHosts(append([]string{"localhost", "127.0.0.1"}, extraHosts...))
	cellTemplate := &x509.Certificate{
		SerialNumber: mustSerial(),
		Subject:      pkix.Name{CommonName: "clobber cell"},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(leafValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	routerTemplate := &x509.Certificate{
		SerialNumber: mustSerial(),
		Subject:      pkix.Name{CommonName: "clobber router"},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(leafValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	if err := writeKeyPair(dir, "ca", caDER, caKey); err != nil {
		return err
	}
	if err := writeSignedLeaf(dir, "cell", cellTemplate, caCert, caKey); err != nil {
		return err
	}
	if err := writeSignedLeaf(dir, "router", routerTemplate, caCert, caKey); err != nil {
		return err
	}

	fmt.Fprintf(stdout, "wrote %s (CA), %s/%s (cell server leaf), %s/%s (router client leaf)\n",
		dir, dir, "cell.crt", dir, "router.crt")
	return nil
}

// genCellLeaf issues one more cell server leaf from an existing CA, into a directory of its own.
//
// Two refusals, both deliberate. It will not write where there is already a cell.crt, because
// the one file this must never clobber is the leaf a running cell is serving. And it will not
// write into the CA's own directory even when that directory has no leaf yet, because the CA key
// and a leaf meant for another box have no business travelling together: what ships to that box
// is the output directory, and the CA key staying behind is the whole point.
func genCellLeaf(caDir, outDir string, extraHosts []string, stdout io.Writer) error {
	if caDir == "" {
		return fmt.Errorf("-certs-dir is required with -gen-cell-leaf, and is where ca.crt and ca.key are read from")
	}
	if outDir == "" {
		return fmt.Errorf("-leaf-out is required with -gen-cell-leaf, and must not be -certs-dir")
	}
	absCA, err := filepath.Abs(caDir)
	if err != nil {
		return fmt.Errorf("certs: resolving %s: %w", caDir, err)
	}
	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("certs: resolving %s: %w", outDir, err)
	}
	if absCA == absOut {
		return fmt.Errorf("certs: -leaf-out must not be -certs-dir: a leaf for another box and the CA key do not travel together")
	}

	caCert, caKey, err := loadCA(caDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fmt.Errorf("certs: creating %s: %w", outDir, err)
	}
	cellCrtPath := filepath.Join(outDir, "cell.crt")
	if _, err := os.Stat(cellCrtPath); err == nil {
		return fmt.Errorf("certs: %s already exists; -gen-cell-leaf refuses to overwrite a leaf "+
			"(a running cell may be serving it)", cellCrtPath)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("certs: checking %s: %w", cellCrtPath, err)
	}

	dnsNames, ips := splitHosts(append([]string{"localhost", "127.0.0.1"}, extraHosts...))
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: mustSerial(),
		Subject:      pkix.Name{CommonName: "clobber cell"},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     now.Add(leafValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	if err := writeSignedLeaf(outDir, "cell", template, caCert, caKey); err != nil {
		return err
	}
	// The CA the leaf chains to goes with it: the box that serves this leaf is also a box that
	// has to verify the router's client certificate, and that is the same CA.
	caPEM, err := os.ReadFile(filepath.Join(caDir, "ca.crt"))
	if err != nil {
		return fmt.Errorf("certs: reading the CA to copy it: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "ca.crt"), caPEM, 0o644); err != nil {
		return fmt.Errorf("certs: writing %s: %w", filepath.Join(outDir, "ca.crt"), err)
	}

	names := make([]string, 0, len(dnsNames)+len(ips))
	names = append(names, dnsNames...)
	for _, ip := range ips {
		names = append(names, ip.String())
	}
	fmt.Fprintf(stdout, "wrote %s/cell.crt and %s/cell.key for %s, signed by %s/ca.crt (copied alongside)\n",
		outDir, outDir, strings.Join(names, ", "), caDir)
	return nil
}

// loadCA reads ca.crt and ca.key out of dir. The error names the file, because the usual reason
// this fails is running it somewhere the CA does not live.
func loadCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	crtPath := filepath.Join(dir, "ca.crt")
	keyPath := filepath.Join(dir, "ca.key")
	crtPEM, err := os.ReadFile(crtPath)
	if err != nil {
		return nil, nil, fmt.Errorf("certs: reading %s: %w", crtPath, err)
	}
	block, _ := pem.Decode(crtPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("certs: %s is not a PEM certificate", crtPath)
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("certs: parsing %s: %w", crtPath, err)
	}
	if !caCert.IsCA {
		return nil, nil, fmt.Errorf("certs: %s is not a CA certificate", crtPath)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("certs: reading %s: %w", keyPath, err)
	}
	kblock, _ := pem.Decode(keyPEM)
	if kblock == nil {
		return nil, nil, fmt.Errorf("certs: %s is not PEM", keyPath)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(kblock.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("certs: parsing %s: %w", keyPath, err)
	}
	caKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("certs: %s is not an ECDSA key", keyPath)
	}
	return caCert, caKey, nil
}

// splitHosts sorts SAN strings into the two fields x509 keeps them in, dropping blanks.
func splitHosts(hosts []string) ([]string, []net.IP) {
	var dnsNames []string
	var ips []net.IP
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			ips = append(ips, ip)
		} else {
			dnsNames = append(dnsNames, h)
		}
	}
	return dnsNames, ips
}

// writeSignedLeaf signs template with the CA (issuer, signer) and writes <name>.crt / <name>.key.
func writeSignedLeaf(dir, name string, template, issuer *x509.Certificate, signer *ecdsa.PrivateKey) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fmt.Errorf("certs: generating the %s key: %w", name, err)
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
	if err != nil {
		return fmt.Errorf("certs: signing the %s cert: %w", name, err)
	}
	return writeKeyPair(dir, name, der, key)
}

// writeKeyPair writes <name>.crt (PEM certificate) and <name>.key (PEM PKCS8 private key, mode
// 0600) into dir.
func writeKeyPair(dir, name string, certDER []byte, key *ecdsa.PrivateKey) error {
	crtPath := filepath.Join(dir, name+".crt")
	keyPath := filepath.Join(dir, name+".key")

	crtPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	if err := os.WriteFile(crtPath, crtPEM, 0o644); err != nil {
		return fmt.Errorf("certs: writing %s: %w", crtPath, err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("certs: marshalling the %s key: %w", name, err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyPath, keyPEM, certKeyPerm); err != nil {
		return fmt.Errorf("certs: writing %s: %w", keyPath, err)
	}
	// WriteFile applies the mode only on create; an existing file (there should not be one, but
	// belt and braces since this is a secret) keeps whatever it had.
	if err := os.Chmod(keyPath, certKeyPerm); err != nil {
		return fmt.Errorf("certs: chmod %s: %w", keyPath, err)
	}
	return nil
}

// routerListenerTLS builds the server-side tls.Config for -router-listen: the cell's own server
// certificate (cell.crt/cell.key from -gen-cell-ca) and the CA (ca.crt) as the pool a client
// certificate must chain to. RequireAndVerifyClientCert means a TLS handshake without a client
// certificate the CA signed never completes; there is no request-level auth fallback, the
// handshake itself is the gate.
func routerListenerTLS(certsDir string) (*tls.Config, error) {
	if certsDir == "" {
		return nil, fmt.Errorf("-certs-dir is required with -router-listen")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(certsDir, "cell.crt"), filepath.Join(certsDir, "cell.key"))
	if err != nil {
		return nil, fmt.Errorf("loading the cell server cert/key: %w", err)
	}
	caPEM, err := os.ReadFile(filepath.Join(certsDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("reading the cell CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%s contains no usable certificates", filepath.Join(certsDir, "ca.crt"))
	}
	return &tls.Config{
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		Certificates: []tls.Certificate{cert},
	}, nil
}

// mustSerial draws a random 128-bit serial. x509.CreateCertificate requires a positive one; the
// only failure mode is entropy exhaustion, which every other key generation call here would also
// hit, so this panics rather than threading one more error return through every caller.
func mustSerial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		panic("certs: entropy unavailable: " + err.Error())
	}
	return n
}
