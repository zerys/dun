package main

import (
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestVerifyNATOriginTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(endpoint.Port())
	if err != nil {
		t.Fatal(err)
	}
	config := &tls.Config{RootCAs: x509.NewCertPool()}
	config.RootCAs.AddCert(server.Certificate())
	st := &State{WS: &WS{Host: "example.com", Port: port}}
	if err := verifyNATOriginTLS(st, config); err != nil {
		t.Fatal(err)
	}
	st.WS.Host = "example.invalid"
	if err := verifyNATOriginTLS(st, config); err == nil || !strings.Contains(err.Error(), "不覆盖") {
		t.Fatalf("mismatched hostname: %v", err)
	}
	st.WS.Host = "example.com"
	if err := verifyNATOriginTLS(st, &tls.Config{RootCAs: x509.NewCertPool()}); err == nil || !strings.Contains(err.Error(), "信任链") {
		t.Fatalf("untrusted issuer: %v", err)
	}
}

func TestProbeNATOriginPublic(t *testing.T) {
	const wsPath = "/test-private-node-path"
	for _, tc := range []struct {
		name        string
		pageStatus  int
		wsStatus    int
		badAccept   bool
		missingRay  bool
		expectError string
	}{
		{name: "success", pageStatus: 200, wsStatus: 101},
		{name: "allow disguise redirect without following it", pageStatus: 302, wsStatus: 101},
		{name: "origin failure", pageStatus: 520, wsStatus: 101, expectError: "520"},
		{name: "websocket failure", pageStatus: 200, wsStatus: 403, expectError: "403"},
		{name: "invalid accept", pageStatus: 200, wsStatus: 101, badAccept: true, expectError: "校验值"},
		{name: "not a Cloudflare response", pageStatus: 200, wsStatus: 101, missingRay: true, expectError: "CF-Ray"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tc.missingRay {
					w.Header().Set("CF-Ray", "test-cf-ray")
				}
				switch r.URL.Path {
				case "/":
					if len(r.URL.Query().Get("dun-origin-check")) != 16 || r.Header.Get("Cache-Control") == "" || r.Header.Get(originAuthHeader) != "" {
						t.Error("ordinary page probe should bypass cache and omit the authentication header")
					}
					if tc.pageStatus == http.StatusFound {
						w.Header().Set("Location", "/no-follow")
					}
					w.WriteHeader(tc.pageStatus)
				case wsPath:
					key := r.Header.Get("Sec-WebSocket-Key")
					decoded, err := base64.StdEncoding.DecodeString(key)
					if err != nil || len(decoded) != 16 || r.Header.Get("Sec-WebSocket-Version") != "13" || r.Header.Get("Connection") != "Upgrade" || r.Header.Get("Upgrade") != "websocket" || r.Header.Get(originAuthHeader) != "dun-invalid-probe" {
						t.Error("invalid WebSocket probe request")
					}
					if tc.wsStatus != http.StatusSwitchingProtocols {
						w.WriteHeader(tc.wsStatus)
						return
					}
					conn, buffered, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					accept := "wrong-value"
					if !tc.badAccept {
						response := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
						accept = base64.StdEncoding.EncodeToString(response[:])
					}
					fmt.Fprintf(buffered, "HTTP/1.1 101 Switching Protocols\r\nCF-Ray: test-cf-ray\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
					buffered.Flush()
				default:
					t.Error("probe followed an unexpected path")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			target, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			err = probeNATOriginPublic(server.Client().Transport, *target, wsPath)
			if tc.expectError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.expectError) || strings.Contains(err.Error(), wsPath) {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
		})
	}
}
