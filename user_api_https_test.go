package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestUserAPIHTTPSConfig(t *testing.T, host string) *userAPIHTTPSConfig {
	t.Helper()
	makeKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	caKey, serverKey := makeKey(), makeKey()
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "API HTTPS test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		leaf.IPAddresses = []net.IP{ip}
	} else {
		leaf.DNSNames = []string{host}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writePEM := func(name, kind string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	return &userAPIHTTPSConfig{
		Listen: "127.0.0.1:9443", Host: host,
		CertFile: writePEM("leaf.pem", "CERTIFICATE", leafDER),
		KeyFile:  writePEM("key.pem", "PRIVATE KEY", keyDER),
		CAFile:   writePEM("ca.pem", "CERTIFICATE", caDER),
	}
}

func startTestUserAPIHTTPS(t *testing.T, cfg *userAPIHTTPSConfig, api *userAPIHandler, network, addr string) (*http.Client, *http.Server) {
	t.Helper()
	listener, err := net.Listen(network, addr)
	if err != nil {
		if network == "tcp6" {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	cfg.Listen = listener.Addr().String()
	server, err := cfg.server(api)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- server.ServeTLS(limitUserAPIHTTPSListener(listener, userAPIHTTPSConnectionLimit), "", "")
	}()
	t.Cleanup(func() {
		server.Close()
		select {
		case <-served:
		case <-time.After(2 * time.Second):
			t.Error("HTTPS server did not stop")
		}
	})
	_, roots, err := cfg.certificate()
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, cfg.Listen)
		},
		TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 3 * time.Second}, server
}

func TestStandaloneUserAPIHTTPS(t *testing.T) {
	const host = "api.example.test"
	token := strings.Repeat("a", 64)
	digest := sha256.Sum256([]byte(token))
	var calls atomic.Int32
	var enabled atomic.Bool
	api := newUserAPIHandler(func(candidate [32]byte) bool { return candidate == digest }, func(req UserRequest, got [32]byte) (UserResponse, error) {
		if req.Action != "status" || got != digest {
			t.Error("unexpected user API request")
		}
		calls.Add(1)
		return UserResponse{}, nil
	})
	api.configured = func() (bool, error) { return enabled.Load(), nil }
	cfg := newTestUserAPIHTTPSConfig(t, host)
	client, _ := startTestUserAPIHTTPS(t, cfg, api, "tcp4", "127.0.0.1:0")
	if err := cfg.verify(); err == nil {
		t.Fatal("an inactive API route passed the enabled health probe")
	}
	enabled.Store(true)
	if err := cfg.verify(); err != nil {
		t.Fatalf("enabled API health: %v", err)
	}
	for i := 0; i < cap(api.inFlight); i++ {
		api.inFlight <- struct{}{}
	}
	busyErr := cfg.verify()
	for len(api.inFlight) != 0 {
		<-api.inFlight
	}
	if busyErr != nil {
		t.Fatalf("busy API did not pass the standalone TLS health probe: %v", busyErr)
	}
	for _, tc := range []struct {
		label, requestURL, authority, bearer string
		status                               int
		dedicated                            bool
	}{
		{"valid", cfg.url() + userAPIPath, "", token, http.StatusOK, true},
		{"missing token", cfg.url() + userAPIPath, "", "", http.StatusUnauthorized, true},
		{"wrong host", cfg.url() + userAPIPath, "other.example.test", token, http.StatusNotFound, false},
		{"wrong path", cfg.url() + "/api/v1/users/more", "", token, http.StatusNotFound, false},
		{"encoded path", cfg.url() + "/%61pi/v1/users", "", token, http.StatusNotFound, false},
		{"plaintext", "http://" + cfg.Listen + userAPIPath, host, token, http.StatusBadRequest, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, tc.requestURL, strings.NewReader(`{"action":"status"}`))
			if err != nil {
				t.Fatal(err)
			}
			if tc.authority != "" {
				req.Host = tc.authority
			}
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				if tc.label == "plaintext" {
					return // A connection close also rejects plaintext.
				}
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status || (resp.Header.Get(userAPIHTTPSMarker) != "") != tc.dedicated {
				t.Errorf("unexpected status/transport: %d / %q", resp.StatusCode, resp.Header.Get(userAPIHTTPSMarker))
			}
			if tc.dedicated && !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
				t.Error("management response is cacheable")
			}
		})
	}
	if calls.Load() != 1 {
		t.Fatalf("invalid interface paths invoked management dispatch (%d calls)", calls.Load())
	}
	_, roots, err := cfg.certificate()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"other.example.test", "127.0.0.1"} {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", cfg.Listen, &tls.Config{RootCAs: roots, ServerName: name})
		if err == nil {
			conn.Close()
			t.Errorf("accepted incorrect or omitted DNS SNI %q", name)
		}
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", cfg.Listen,
		&tls.Config{RootCAs: roots, ServerName: cfg.Host, MinVersion: tls.VersionTLS11, MaxVersion: tls.VersionTLS11})
	if err == nil {
		conn.Close()
		t.Error("accepted TLS 1.1")
	}
}

func TestStandaloneUserAPIHTTPSListenerFollowsEnablement(t *testing.T) {
	cfg := newTestUserAPIHTTPSConfig(t, "127.0.0.1")
	port, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = port.Addr().String()
	_ = port.Close()
	api := newUserAPIHandler(func([32]byte) bool { return false }, nil)
	service := &userAPIHTTPSService{config: cfg, api: api}
	t.Cleanup(func() { _ = service.setEnabled(false) })
	checkDisabled := func() {
		t.Helper()
		if service.done != nil || service.server != nil {
			t.Fatal("standalone HTTPS still has a serving goroutine")
		}
		port, err := net.Listen("tcp4", cfg.Listen)
		if err != nil {
			t.Fatalf("standalone HTTPS did not release its port: %v", err)
		}
		_ = port.Close()
	}
	if err := service.setEnabled(false); err != nil {
		t.Fatal(err)
	}
	checkDisabled()
	for i := 0; i < 2; i++ {
		if err := service.setEnabled(true); err != nil {
			t.Fatal(err)
		}
		if err := cfg.verify(); err != nil {
			t.Fatal(err)
		}
		original := service.server
		if err := service.setEnabled(true); err != nil || original != service.server {
			t.Fatalf("unchanged API state rebound the port: %v", err)
		}
		_, roots, err := cfg.certificate()
		if err != nil {
			t.Fatal(err)
		}
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", cfg.Listen,
			&tls.Config{RootCAs: roots, ServerName: cfg.Host, MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		if err := service.setEnabled(false); err != nil {
			conn.Close()
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, readErr := conn.Read(make([]byte, 1))
		conn.Close()
		if readErr == nil || os.IsTimeout(readErr) {
			t.Fatalf("disabled API left an accepted TLS connection open: %v", readErr)
		}
		checkDisabled()
	}
}

func TestStandaloneUserAPIHTTPSLegacyUpgradeWindow(t *testing.T) {
	const release = "1.1.6-helper.4-rc.1"
	updater := dunUpdater{backups: upgradeBackupStore{Dir: t.TempDir()}}
	if err := os.Chmod(updater.backups.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := updater.pendingPath()
	for _, tc := range []struct {
		name, target string
		mode         os.FileMode
		age          time.Duration
		want         bool
	}{
		{name: "no pending transaction"},
		{name: "matching transition", target: release, mode: 0600, want: true},
		{name: "different target", target: "1.1.6-helper.3", mode: 0600},
		{name: "unsafe mode", target: release, mode: 0644},
		{name: "stale transition", target: release, mode: 0600, age: 2 * userAPIHTTPSUpgradeGrace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.target != "" {
				data, err := json.Marshal(upgradePending{BackupID: "backup-123-456", Target: "v" + tc.target})
				if err != nil {
					t.Fatal(err)
				}
				if err := writeNATOriginFile(path, data, tc.mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(path) })
				if tc.age != 0 {
					old := time.Now().Add(-tc.age)
					if err := os.Chtimes(path, old, old); err != nil {
						t.Fatal(err)
					}
				}
			}
			got := userAPIHTTPSUpgradeDeadline(updater, release)
			if tc.want == got.IsZero() || !got.IsZero() && time.Until(got) > userAPIHTTPSUpgradeGrace {
				t.Fatalf("unexpected legacy probe deadline: %v", got)
			}
		})
	}
}

func TestStandaloneUserAPIIPCertificates(t *testing.T) {
	for _, tc := range []struct{ ip, network, bind string }{{"127.0.0.1", "tcp4", "127.0.0.1:0"}, {"::1", "tcp6", "[::1]:0"}} {
		t.Run(tc.ip, func(t *testing.T) {
			cfg := newTestUserAPIHTTPSConfig(t, tc.ip)
			api := newUserAPIHandler(func([32]byte) bool { return false }, nil)
			_, _ = startTestUserAPIHTTPS(t, cfg, api, tc.network, tc.bind)
			if err := cfg.verify(); err != nil {
				t.Fatal(err)
			}
			addr := netip.MustParseAddrPort(cfg.Listen)
			wildcard := netip.IPv4Unspecified()
			if addr.Addr().Is6() {
				wildcard = netip.IPv6Unspecified()
			}
			probeConfig := *cfg
			probeConfig.Listen = netip.AddrPortFrom(wildcard, addr.Port()).String()
			if err := probeConfig.verify(); err != nil {
				t.Fatalf("health probe did not resolve a wildcard bind in the correct address family: %v", err)
			}
		})
	}
}

func TestStandaloneUserAPIHTTPSConfigAndCertFailures(t *testing.T) {
	cfg := newTestUserAPIHTTPSConfig(t, "api.example.test")
	dir := t.TempDir()
	path := filepath.Join(dir, "standalone.json")
	if got, err := readUserAPIHTTPSConfig(path); got != nil || err != nil {
		t.Fatalf("missing optional config: %v, %v", got, err)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readUserAPIHTTPSConfig(path); err != nil || got == nil || *got != *cfg {
		t.Fatalf("failed to load valid HTTPS config: %v", err)
	}
	link := filepath.Join(dir, "symlink.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readUserAPIHTTPSConfig(link); err == nil {
		t.Error("accepted a symlinked config")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readUserAPIHTTPSConfig(path); err == nil {
		t.Error("accepted a broadly readable config")
	}
	for _, modify := range []func(*userAPIHTTPSConfig){
		func(c *userAPIHTTPSConfig) { c.Listen = ":9443" },
		func(c *userAPIHTTPSConfig) { c.Host = "not-a-host" },
		func(c *userAPIHTTPSConfig) { c.Host = "0.0.0.0" },
		func(c *userAPIHTTPSConfig) { c.Host = "trusted.example.test/elsewhere" },
		func(c *userAPIHTTPSConfig) { c.Host = "incorrect.example.test" },
		func(c *userAPIHTTPSConfig) { c.KeyFile = "relative.pem" },
		func(c *userAPIHTTPSConfig) { c.CAFile = "" },
	} {
		modified := *cfg
		modify(&modified)
		if _, _, err := modified.certificate(); err == nil {
			t.Errorf("accepted invalid listen, hostname, key or trust configuration: %s, %s", modified.Listen, modified.Host)
		}
	}
	// An existing TLS service may rotate a relative symlink and use a
	// restricted, root-managed group for the private key.
	keyLink := filepath.Join(dir, "key-link.pem")
	if err := os.Symlink(cfg.KeyFile, keyLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.KeyFile, 0640); err != nil {
		t.Fatal(err)
	}
	keyFile := cfg.KeyFile
	cfg.KeyFile = keyLink
	if _, _, err := cfg.certificate(); err != nil {
		t.Fatalf("trusted group-readable PEM symlink: %v", err)
	}
	if err := os.Chmod(keyFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cfg.certificate(); err == nil {
		t.Error("accepted a world-readable private key")
	}
}

func TestUserAPIHTTPSConnectionLimit(t *testing.T) {
	raw, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := limitUserAPIHTTPSListener(raw, 1)
	defer listener.Close()
	dial := func() net.Conn {
		conn, err := net.DialTimeout("tcp4", raw.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	dial()
	first, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	dial()
	accepted := make(chan net.Conn, 1)
	go func() { second, _ := listener.Accept(); accepted <- second }()
	select {
	case second := <-accepted:
		if second != nil {
			second.Close()
		}
		t.Fatal("accepted more connections than the TLS limit")
	case <-time.After(30 * time.Millisecond):
	}
	first.Close()
	select {
	case second := <-accepted:
		if second == nil {
			t.Fatal("second connection failed after releasing capacity")
		}
		second.Close()
	case <-time.After(time.Second):
		t.Fatal("failed to reuse connection slot")
	}
}

func TestUserAPIHTTPSLocalHealthRejectsWrongService(t *testing.T) {
	cfg := newTestUserAPIHTTPSConfig(t, "api.example.test")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg.Listen = listener.Addr().String()
	srv, err := cfg.server(newUserAPIHandler(func([32]byte) bool { return false }, nil))
	if err != nil {
		t.Fatal(err)
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "unrelated HTTPS site")
	})
	go srv.ServeTLS(listener, "", "")
	defer srv.Close()
	if err := cfg.verify(); err == nil {
		t.Error("unrelated TLS service with the same certificate passed API health")
	}
}
