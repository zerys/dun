package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestSingBoxManagedUserAuthentication(t *testing.T) {
	binary := userTestSingBox(t)
	const proof = "authenticated-proxy-test"
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, proof)
	}))
	defer destination.Close()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st := &State{WS: &WS{Inner: userTestPort(t), UUID: newUUID(), Path: "/managed-user-test"}}
	reg := &UserRegistry{}
	u, err := mutateUsers(reg, st, UserRequest{Action: "add", Name: "check-account", Expires: "1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	startServer := func(users *UserRegistry, at time.Time) func() {
		t.Helper()
		cfg, _ := sbConfigWithUsers(st, users, at)
		// Keep the generated WS inbound. Allow the local HTTP destination in this isolated test.
		cfg["route"] = map[string]any{"final": "direct"}
		return startUserTestSingBox(t, binary, cfg, st.WS.Inner)
	}
	stopServer := startServer(nil, now)
	startClient := func(uuid string) *http.Client {
		t.Helper()
		port := userTestPort(t)
		cfg := map[string]any{
			"log": map[string]any{"level": "error"},
			"inbounds": []any{map[string]any{
				"type": "mixed", "tag": "local", "listen": "127.0.0.1", "listen_port": port,
			}},
			"outbounds": []any{map[string]any{
				"type": "vless", "tag": "ws", "server": "127.0.0.1", "server_port": st.WS.Inner,
				"uuid": uuid, "transport": map[string]any{"type": "ws", "path": st.WS.Path},
			}},
			"route": map[string]any{"final": "ws"},
		}
		startUserTestSingBox(t, binary, cfg, port)
		return &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true, Proxy: http.ProxyURL(&url.URL{
				Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
			})},
		}
	}
	legacy, extra := startClient(st.WS.UUID), startClient(u.WSUUID)
	assert := func(label string, client *http.Client, want bool) {
		t.Helper()
		ok := false
		if resp, err := client.Get(destination.URL); err == nil {
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			ok = err == nil && resp.StatusCode == http.StatusOK && string(body) == proof
		}
		if ok != want {
			t.Fatalf("%s: authenticated HTTP traffic = %t, want %t", label, ok, want)
		}
	}
	assert("legacy credential before first managed user", legacy, true)
	assert("unregistered credential", extra, false)
	stopServer()
	stopServer = startServer(reg, now)
	assert("legacy credential after first managed user", legacy, true)
	assert("registered credential", extra, true)
	if _, err := mutateUsers(reg, st, UserRequest{Action: "disable", User: u.ID}, now); err != nil {
		t.Fatal(err)
	}
	stopServer()
	stopServer = startServer(reg, now)
	assert("disabled credential after restart", extra, false)
	assert("legacy credential after disabling another user", legacy, true)
	if _, err := mutateUsers(reg, st, UserRequest{Action: "enable", User: u.ID}, now); err != nil {
		t.Fatal(err)
	}
	stopServer()
	stopServer = startServer(reg, now)
	assert("re-enabled credential", extra, true)
	stopServer()
	startServer(reg, now.AddDate(0, 0, 1))
	assert("expired credential after restart", extra, false)
	assert("legacy credential after expiry of another user", legacy, true)
}

func TestSingBoxManagedUsersAllProtocolConfig(t *testing.T) {
	binary := userTestSingBox(t)
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	pair := server.TLS.Certificates[0]
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		t.Fatal(err)
	}
	privateKey, publicKey := realityKeys()
	st := &State{
		TLS: &TLSHost{Host: "node.example.org"},
		Reality: &Reality{Port: userTestPort(t), Fallback: userTestPort(t), UUID: newUUID(),
			PrivateKey: privateKey, PublicKey: publicKey, ShortID: randHex(8)},
		WS:     &WS{Host: "ws.example.org", Inner: userTestPort(t), UUID: newUUID(), Path: "/ws"},
		AnyTLS: &AnyTLS{Port: userTestPort(t), Password: newUUID()},
		Hy2:    newHy2(userTestPort(t), 443),
	}
	now, users := time.Now(), &UserRegistry{}
	if _, err := mutateUsers(users, st, UserRequest{Action: "add", Name: "all-protocols"}, now); err != nil {
		t.Fatal(err)
	}
	config, _ := sbConfigWithUsers(st, users, now)
	for _, raw := range config["inbounds"].([]any) {
		inbound := raw.(map[string]any)
		if tls, ok := inbound["tls"].(map[string]any); ok && tls["certificate_path"] != nil {
			tls["certificate_path"], tls["key_path"] = certPath, keyPath
		}
	}
	path := userTestConfig(t, config)
	if out, err := exec.Command(binary, "check", "-c", path).CombinedOutput(); err != nil {
		t.Fatalf("sing-box rejected the generated four-protocol config: %v\n%s", err, out)
	}
}

func userTestSingBox(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("DUN_TEST_SING_BOX")
	if binary == "" {
		t.Skip("set DUN_TEST_SING_BOX to run isolated tests against a sing-box binary")
	}
	return binary
}

func userTestPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	return port
}

func userTestConfig(t *testing.T, config map[string]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startUserTestSingBox(t *testing.T, binary string, config map[string]any, port int) func() {
	t.Helper()
	cmd := exec.Command(binary, "run", "-c", userTestConfig(t, config))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	var once sync.Once
	stop := func() {
		once.Do(func() { _ = cmd.Process.Kill(); <-done })
	}
	t.Cleanup(stop)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatalf("sing-box exited before readiness: %s", output.String())
		default:
		}
		if connection, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
			connection.Close()
			return stop
		}
		time.Sleep(25 * time.Millisecond)
	}
	stop()
	t.Fatalf("sing-box did not listen on its local test port: %s", output.String())
	return stop
}
