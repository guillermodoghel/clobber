package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGenCellCA checks the three key pairs -gen-cell-ca writes: files present, private keys
// 0600, the leaf certs verify against the CA it wrote, and the cell leaf's SANs cover localhost,
// 127.0.0.1 and whatever -cert-hosts named.
func TestGenCellCA(t *testing.T) {
	dir := t.TempDir()
	if err := genCellCA(dir, []string{"cell.internal.example"}, io.Discard); err != nil {
		t.Fatalf("genCellCA: %v", err)
	}

	for _, name := range []string{"ca.crt", "ca.key", "cell.crt", "cell.key", "router.crt", "router.key"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if strings.HasSuffix(name, ".key") {
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s: mode %o, want 0600", name, perm)
			}
		}
	}

	caCert := loadCert(t, filepath.Join(dir, "ca.crt"))
	if !caCert.IsCA {
		t.Fatal("ca.crt is not a CA certificate")
	}
	if age := time.Until(caCert.NotAfter); age < 9*365*24*time.Hour {
		t.Fatalf("ca.crt NotAfter too soon for a ten year CA: %s", caCert.NotAfter)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	cellCert := loadCert(t, filepath.Join(dir, "cell.crt"))
	if _, err := cellCert.Verify(x509.VerifyOptions{
		Roots:     pool,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("cell.crt does not verify against ca.crt: %v", err)
	}
	if age := time.Until(cellCert.NotAfter); age < 300*24*time.Hour || age > 366*24*time.Hour {
		t.Fatalf("cell.crt NotAfter not about one year out: %s", cellCert.NotAfter)
	}
	wantDNS := map[string]bool{"localhost": true, "cell.internal.example": true}
	for name := range wantDNS {
		found := false
		for _, dns := range cellCert.DNSNames {
			if dns == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("cell.crt DNSNames %v missing %q", cellCert.DNSNames, name)
		}
	}
	foundLoopback := false
	for _, ip := range cellCert.IPAddresses {
		if ip.String() == "127.0.0.1" {
			foundLoopback = true
		}
	}
	if !foundLoopback {
		t.Fatalf("cell.crt IPAddresses %v missing 127.0.0.1", cellCert.IPAddresses)
	}

	routerCert := loadCert(t, filepath.Join(dir, "router.crt"))
	if _, err := routerCert.Verify(x509.VerifyOptions{
		Roots:     pool,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		t.Fatalf("router.crt does not verify against ca.crt: %v", err)
	}

	// Regenerating over an existing CA is refused: reissuing it would silently invalidate every
	// leaf already signed against it.
	if err := genCellCA(dir, nil, io.Discard); err == nil {
		t.Fatal("genCellCA over an existing ca.crt should refuse, got nil error")
	}
}

func loadCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("%s: no PEM block", path)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("%s: parsing certificate: %v", path, err)
	}
	return cert
}

// startRouterListenerRun boots a cell with -router-listen serving off a CA it generates in a
// fresh temp dir, and returns the router listener's address plus the CA pool a test client needs
// to trust it.
func startRouterListenerRun(t *testing.T) (addr net.Addr, caPool *x509.CertPool, certsDir string, done chan error) {
	t.Helper()
	certsDir = t.TempDir()
	if err := genCellCA(certsDir, nil, io.Discard); err != nil {
		t.Fatalf("genCellCA: %v", err)
	}
	caPool = x509.NewCertPool()
	caPEM, err := os.ReadFile(filepath.Join(certsDir, "ca.crt"))
	if err != nil {
		t.Fatalf("reading ca.crt: %v", err)
	}
	if !caPool.AppendCertsFromPEM(caPEM) {
		t.Fatal("ca.crt has no usable certificates")
	}

	routerReady := make(chan net.Addr, 1)
	cfg := config{
		listen:       "127.0.0.1:0",
		routerListen: "127.0.0.1:0",
		journalDir:   t.TempDir(),
		bootstrap:    "ten_routerlisten",
		certsDir:     certsDir,
		stdout:       new(syncBuffer),
		stderr:       new(syncBuffer),
		onRouterReady: func(a net.Addr) {
			routerReady <- a
		},
	}
	done = make(chan error, 1)
	ready := make(chan struct{}, 1)
	cfg.onReady = func(net.Addr, net.Addr) { ready <- struct{}{} }
	go func() { done <- run(cfg) }()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run exited before serving: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("run never became ready")
	}
	select {
	case addr = <-routerReady:
	case err := <-done:
		t.Fatalf("run exited before the router listener was ready: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the router listener never became ready")
	}
	return addr, caPool, certsDir, done
}

// A plain TLS client that trusts the cell CA but presents no client certificate never gets a
// usable connection: RequireAndVerifyClientCert means the certificate is the gate. TLS 1.3's
// client can report its own half of the handshake as done before the server's rejection alert
// arrives, so this drives an actual request (as TestRouterListenerServesWithClientCert does) and
// asserts on that, rather than trusting Handshake()'s return value alone.
func TestRouterListenerRefusesWithoutClientCert(t *testing.T) {
	addr, caPool, _, done := startRouterListenerRun(t)
	defer func() {
		syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		<-done
	}()

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool, ServerName: "localhost"},
		},
		Timeout: 5 * time.Second,
	}
	resp, err := client.Get("https://" + addr.String() + "/healthz")
	if err == nil {
		resp.Body.Close()
		t.Fatal("GET /healthz with no client certificate succeeded, want a refusal")
	}
}

// The router's own certificate reaches the listener, and the response carries the request id the
// client sent: the router-fed listener trusts Clobber-Request-Id instead of minting its own.
func TestRouterListenerServesWithClientCert(t *testing.T) {
	addr, caPool, certsDir, done := startRouterListenerRun(t)
	defer func() {
		syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
		<-done
	}()

	cert, err := tls.LoadX509KeyPair(filepath.Join(certsDir, "router.crt"), filepath.Join(certsDir, "router.key"))
	if err != nil {
		t.Fatalf("loading the router client cert: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      caPool,
				Certificates: []tls.Certificate{cert},
				ServerName:   "localhost",
			},
		},
		Timeout: 5 * time.Second,
	}

	req, err := http.NewRequest(http.MethodGet, "https://"+addr.String()+"/healthz", nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	req.Header.Set("Clobber-Request-Id", "req_fromrouter123")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /healthz over the router listener: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: status %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Clobber-Request-Id"); got != "req_fromrouter123" {
		t.Fatalf("Clobber-Request-Id: %q, want the id the client sent (req_fromrouter123)", got)
	}
}

// TestGenCellLeaf is the property the ephemeral deploy rests on (CLO-67): a second cell, on a
// second box, can be given a server certificate for its own address without touching the CA and
// without copying the first cell's private key, and the router's existing client leaf still
// completes the handshake against it. The last assertion is the one that matters, so it is a real
// mTLS handshake over a real listener rather than a chain check.
func TestGenCellLeaf(t *testing.T) {
	caDir := t.TempDir()
	if err := genCellCA(caDir, nil, io.Discard); err != nil {
		t.Fatalf("genCellCA: %v", err)
	}
	cellKeyBefore, err := os.ReadFile(filepath.Join(caDir, "cell.key"))
	if err != nil {
		t.Fatalf("reading the original cell key: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "slot")
	if err := genCellLeaf(caDir, outDir, []string{"172.31.28.68"}, io.Discard); err != nil {
		t.Fatalf("genCellLeaf: %v", err)
	}

	// The CA is untouched, and so is the leaf the running cell is serving.
	if after, err := os.ReadFile(filepath.Join(caDir, "cell.key")); err != nil || string(after) != string(cellKeyBefore) {
		t.Fatal("genCellLeaf changed the CA directory's own cell key")
	}
	if _, err := os.Stat(filepath.Join(outDir, "ca.key")); !os.IsNotExist(err) {
		t.Fatal("the CA private key must not be copied to the leaf output directory")
	}
	for _, name := range []string{"cell.crt", "cell.key", "ca.crt"} {
		info, err := os.Stat(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		if strings.HasSuffix(name, ".key") && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: mode %o, want 0600", name, info.Mode().Perm())
		}
	}

	leaf := loadCert(t, filepath.Join(outDir, "cell.crt"))
	foundSlot := false
	for _, ip := range leaf.IPAddresses {
		if ip.String() == "172.31.28.68" {
			foundSlot = true
		}
	}
	if !foundSlot {
		t.Fatalf("the issued leaf's IPAddresses %v do not cover the slot address", leaf.IPAddresses)
	}

	// The handshake: a listener presenting the new leaf, dialled by the router's ORIGINAL client
	// certificate, verified under the name the router would dial. If this passes, a cell on
	// another box needs nothing from the router but the address.
	serverTLS, err := routerListenerTLS(outDir)
	if err != nil {
		t.Fatalf("routerListenerTLS on the issued leaf: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		io.Copy(io.Discard, conn)
		conn.Close()
	}()

	clientCert, err := tls.LoadX509KeyPair(filepath.Join(caDir, "router.crt"), filepath.Join(caDir, "router.key"))
	if err != nil {
		t.Fatalf("loading the router client leaf: %v", err)
	}
	caPEM, err := os.ReadFile(filepath.Join(caDir, "ca.crt"))
	if err != nil {
		t.Fatalf("reading the CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("the CA PEM holds no usable certificate")
	}
	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      pool,
		ServerName:   "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("the router's existing client leaf could not complete a handshake against the issued cell leaf: %v", err)
	}
	conn.Close()

	// Three refusals, each protecting something that cannot be undone.
	if err := genCellLeaf(caDir, outDir, nil, io.Discard); err == nil {
		t.Fatal("issuing over an existing cell.crt should refuse")
	}
	if err := genCellLeaf(caDir, caDir, nil, io.Discard); err == nil {
		t.Fatal("issuing into the CA's own directory should refuse")
	}
	if err := genCellLeaf(caDir, "", nil, io.Discard); err == nil {
		t.Fatal("issuing with no -leaf-out should refuse")
	}
	if err := genCellLeaf(t.TempDir(), filepath.Join(t.TempDir(), "x"), nil, io.Discard); err == nil {
		t.Fatal("issuing from a directory with no CA should refuse")
	}
}
