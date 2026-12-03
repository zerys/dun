package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNATOriginCSRAndToken(t *testing.T) {
	const host = "ws.example.org"
	csrPEM, keyPEM, err := newNATOriginCSR(host)
	if err != nil {
		t.Fatal(err)
	}
	csrBlock, _ := pem.Decode(csrPEM)
	csr, err := x509.ParseCertificateRequest(csrBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := csr.CheckSignature(); err != nil || !slices.Equal(csr.DNSNames, []string{host}) {
		t.Fatalf("unexpected CSR subject or signature: %v", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if key, ok := key.(*ecdsa.PrivateKey); !ok || key.Curve != elliptic.P256() || !key.PublicKey.Equal(csr.PublicKey) {
		t.Fatal("expected the CSR to use the locally generated P-256 private key")
	}
	for _, invalid := range []string{"", "localhost", "192.0.2.1", "*.example.org", "-invalid.example.org", "ws.example.org\n"} {
		if _, _, err := newNATOriginCSR(invalid); err == nil {
			t.Errorf("accepted invalid hostname %q", invalid)
		}
	}
	a, err := newNATOriginToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newNATOriginToken()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(a)
	if err != nil || len(raw) != 32 || !validNATOriginToken(a) || !validNATOriginToken(b) || a == b {
		t.Fatal("expected independent 32-byte lowercase-hex credentials")
	}
}

func TestNATOriginCertificateVerification(t *testing.T) {
	const host = "ws.example.org"
	when := time.Now()
	valid := when.Add(time.Hour)
	validPEM, keyPEM, roots := natOriginLocalTestCertificate(t, host, valid)
	expiredPEM, expiredKey, expiredRoots := natOriginLocalTestCertificate(t, host, when.Add(-time.Minute))
	if _, err := natOriginRoots(); err != nil {
		t.Fatal(err)
	}
	cfg, err := verifyNATOriginCertificate(host, validPEM, keyPEM, roots, false)
	if err != nil || cfg.ServerName != host || cfg.RootCAs != roots || cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected a verified TLS configuration: %v", err)
	}
	for _, tc := range []struct {
		name, host string
		cert, key  []byte
		roots      *x509.CertPool
	}{
		{"wrong hostname", "wrong.example.org", validPEM, keyPEM, roots},
		{"untrusted CA", host, validPEM, keyPEM, x509.NewCertPool()},
		{"expired", host, expiredPEM, expiredKey, expiredRoots},
		{"mismatched key", host, validPEM, expiredKey, roots},
		{"bad certificate PEM", host, nil, keyPEM, roots},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := verifyNATOriginCertificate(tc.host, tc.cert, tc.key, tc.roots, false); err == nil {
				t.Fatal("accepted invalid certificate")
			}
		})
	}
}

func TestNATOriginLocalSetupRestoresEmptyExistingConfiguration(t *testing.T) {
	paths := natOriginTestPaths(t)
	if err := os.MkdirAll(filepath.Dir(paths.DropIn), 0755); err != nil {
		t.Fatal(err)
	}
	originalDropIn := append([]byte("# Original deployment\n"), natOriginDropIn(paths)...)
	if err := os.WriteFile(paths.Environment, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.DropIn, originalDropIn, 0644); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	if existing, err := inspectNATOriginLocal(paths, snapshot, "ws.example.org"); err != nil || existing != nil {
		t.Fatalf("existing empty deployment must remain eligible for setup: %v", err)
	}
	journal, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var saved natOriginLocalSnapshot
	if err := json.Unmarshal(journal, &saved); err != nil {
		t.Fatal(err)
	}
	cert, key, _ := natOriginLocalTestCertificate(t, "ws.example.org", time.Now().Add(time.Hour))
	for range 2 {
		if err := installNATOriginLocal(paths, "::ffff:192.0.2.1", natTestToken, cert, key); err != nil {
			t.Fatal(err)
		}
		set, err := captureNATOriginLocal(paths)
		if err != nil {
			t.Fatal(err)
		}
		env, err := parseNATOriginEnvironment(set.Environment.Data)
		if err != nil || env["DUN_NAT_GATEWAY"] != "192.0.2.1" || env["DUN_ORIGIN_TOKEN"] != natTestToken || env["DUN_ORIGIN_TLS_CERT"] != paths.Cert || env["DUN_ORIGIN_TLS_KEY"] != paths.Key {
			t.Fatal("unexpected generated environment")
		}
		if set.Environment.Mode != 0600 || set.Key.Mode != 0600 || !bytes.Equal(set.DropIn.Data, originalDropIn) {
			t.Fatal("private file permissions or drop-in changed")
		}
	}
	if err := restoreNATOriginLocal(paths, &saved); err != nil {
		t.Fatal(err)
	}
	current, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Environment.Present || len(current.Environment.Data) != 0 || current.Environment.Mode != 0600 || current.DropIn.Mode != 0644 || !bytes.Equal(current.DropIn.Data, originalDropIn) || current.Cert.Present || current.Key.Present {
		t.Fatal("rollback did not restore exact original files")
	}
}

func TestNATOriginLocalRejectsUnsafeFile(t *testing.T) {
	paths := natOriginTestPaths(t)
	if err := os.WriteFile(paths.Environment, []byte(natTestToken), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := captureNATOriginLocal(paths); err == nil || strings.Contains(err.Error(), natTestToken) {
		t.Fatal("expected a permission error without the secret")
	}
	if err := os.Chmod(paths.Environment, 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspectNATOriginLocal(paths, snapshot, "ws.example.org"); err == nil || strings.Contains(err.Error(), natTestToken) {
		t.Fatal("expected a parse error without the secret")
	}
	if err := os.Remove(paths.Environment); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing-target", paths.Environment); err != nil {
		t.Fatal(err)
	}
	if _, err := captureNATOriginLocal(paths); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatal("expected symbolic link to be refused")
	}
}

func TestNATOriginLocalRollbackRemovesNewFiles(t *testing.T) {
	paths := natOriginTestPaths(t)
	before, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	cert, key, _ := natOriginLocalTestCertificate(t, "ws.example.org", time.Now().Add(time.Hour))
	if err := installNATOriginLocal(paths, "192.0.2.1", natTestToken, cert, key); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.Cert, paths.Key, paths.Environment, paths.DropIn} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := restoreNATOriginLocal(paths, before); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.Cert, paths.Key, paths.Environment, paths.DropIn} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("new file %s still present after rollback: %v", path, err)
		}
	}
}

func TestNATOriginOpenRCConfigurationAndRollback(t *testing.T) {
	paths := natOriginTestPaths(t)
	paths.Manager = "openrc"
	paths.DropIn = filepath.Join(filepath.Dir(paths.Environment), "conf.d", "dun")
	paths.Environment = filepath.Join(filepath.Dir(paths.Environment), "nat-origin's.env")
	if err := os.Mkdir(filepath.Dir(paths.DropIn), 0755); err != nil {
		t.Fatal(err)
	}
	priorConf := []byte("# Previous OpenRC comment without a newline")
	if err := os.WriteFile(paths.DropIn, priorConf, 0640); err != nil {
		t.Fatal(err)
	}
	before, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	cert, key, _ := natOriginLocalTestCertificate(t, "ws.example.org", time.Now().Add(time.Hour))
	for range 2 {
		if err := installNATOriginLocal(paths, "::ffff:192.0.2.1", natTestToken, cert, key); err != nil {
			t.Fatal(err)
		}
	}
	installed, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !natOriginServiceConfigured(paths, installed.DropIn) || !bytes.HasPrefix(installed.DropIn.Data, priorConf) ||
		bytes.Count(installed.DropIn.Data, []byte(natOriginOpenRCMarkerLine)) != 1 ||
		bytes.Contains(installed.DropIn.Data, []byte(natTestToken)) || installed.DropIn.Mode != 0640 || installed.Environment.Mode != 0600 || installed.Key.Mode != 0600 {
		t.Fatal("OpenRC setup did not preserve the file or protect the credentials")
	}

	// OpenRC sources the fragment in a shell. Check the inherited assignments
	// and that the secret is not printed when shell debugging is enabled.
	command := exec.Command("/bin/sh", "-xc", `. "$1"
set +x
exec /bin/sh -c 'printf "%s\n" "$DUN_NAT_GATEWAY" "$DUN_ORIGIN_TOKEN" "$DUN_ORIGIN_TLS_CERT" "$DUN_ORIGIN_TLS_KEY"'`, "test-openrc", paths.DropIn)
	var trace bytes.Buffer
	command.Stderr = &trace
	got, err := command.Output()
	if err != nil || string(got) != strings.Join([]string{"192.0.2.1", natTestToken, paths.Cert, paths.Key, ""}, "\n") {
		t.Fatal("OpenRC startup did not export the expected parameters")
	}
	if bytes.Contains(trace.Bytes(), []byte(natTestToken)) {
		t.Fatal("OpenRC startup tracing exposed the credential")
	}
	marker := filepath.Join(paths.Dir, "shell-command-executed")
	if err := os.WriteFile(paths.Environment, []byte("DUN_ORIGIN_TOKEN=$(touch \""+marker+"\")\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("/bin/sh", "-c", `. "$1"`, "test-openrc", paths.DropIn).Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("OpenRC evaluated environment file data as shell commands")
	}

	if err := restoreNATOriginLocal(paths, before); err != nil {
		t.Fatal(err)
	}
	current, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(current.DropIn.Data, priorConf) || current.DropIn.Mode != 0640 || current.Cert.Present || current.Key.Present || current.Environment.Present {
		t.Fatal("OpenRC rollback did not restore the original state")
	}
}

func TestNATOriginOpenRCPreservesCustomServiceConfiguration(t *testing.T) {
	paths := natOriginTestPaths(t)
	paths.Manager = "openrc"
	if err := os.MkdirAll(filepath.Dir(paths.DropIn), 0755); err != nil {
		t.Fatal(err)
	}
	before, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	custom := []byte("rc_ulimit='-n 1024'\n")
	if err := os.WriteFile(paths.DropIn, custom, 0644); err != nil {
		t.Fatal(err)
	}
	snapshot, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	if existing, err := inspectNATOriginLocal(paths, snapshot, "ws.example.org"); err != nil || existing != nil || natOriginOpenRCMarker(snapshot.DropIn) {
		t.Fatal("unrelated OpenRC configuration was mistaken for a NAT setup")
	}
	if err := installNATOriginLocal(paths, "192.0.2.1", natTestToken, []byte("cert"), []byte("key")); err == nil {
		t.Fatal("setup accepted unrelated OpenRC configuration")
	}
	if err := restoreNATOriginLocal(paths, before); err == nil {
		t.Fatal("rollback accepted replacing unrelated OpenRC configuration")
	}
	if data, err := os.ReadFile(paths.DropIn); err != nil || !bytes.Equal(data, custom) {
		t.Fatal("unrelated OpenRC configuration was modified")
	}
}

func natOriginTestPaths(t *testing.T) natOriginLocalPaths {
	t.Helper()
	base := t.TempDir()
	dir := filepath.Join(base, "nat-origin")
	return natOriginLocalPaths{
		Dir: dir, Cert: filepath.Join(dir, "cert.pem"), Key: filepath.Join(dir, "key.pem"),
		Environment: filepath.Join(base, "nat-origin.env"), DropIn: filepath.Join(base, "systemd", "90-nat-origin.conf"),
	}
}

func natOriginLocalTestCertificate(t *testing.T, host string, expiry time.Time) ([]byte, []byte, *x509.CertPool) {
	t.Helper()
	when := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: when.Add(-2 * time.Hour), NotAfter: when.Add(2 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	csrPEM, keyPEM, err := newNATOriginCSR(host)
	if err != nil {
		t.Fatal(err)
	}
	csrBlock, _ := pem.Decode(csrPEM)
	csr, err := x509.ParseCertificateRequest(csrBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: csr.DNSNames, NotBefore: when.Add(-time.Hour), NotAfter: expiry,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, leaf, issuer, csr.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(issuer)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), keyPEM, roots
}
