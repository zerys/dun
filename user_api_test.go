package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const testUserAPIHost = "ws.example.org"

func TestUserAPITokenDigestStorage(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "enabled.sha256")
	digest, enabled, err := readUserAPIDigest(filename)
	if enabled || err != nil || digest != ([32]byte{}) {
		t.Fatalf("API defaults must be disabled: %v, %v", enabled, err)
	}
	token, err := generateUserAPIToken(filename)
	if err != nil || !validNATOriginToken(token) {
		t.Fatalf("generateUserAPIToken failed: %v", err)
	}
	got, enabled, err := readUserAPIDigest(filename)
	want := sha256.Sum256([]byte(token))
	if err != nil || !enabled || got != want {
		t.Fatalf("stored digest was not verifiable: %v, %v", enabled, err)
	}
	onDisk, err := os.ReadFile(filename)
	if err != nil || strings.TrimSpace(string(onDisk)) != hex.EncodeToString(want[:]) || strings.Contains(string(onDisk), token) {
		t.Fatalf("token file must only contain its digest: %v", err)
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("token digest file permissions are not private: %v", err)
	}
	rotated, err := generateUserAPIToken(filename)
	if err != nil || rotated == token {
		t.Fatalf("rotation did not replace token: %v", err)
	}
	got, enabled, err = readUserAPIDigest(filename)
	if err != nil || !enabled || got == want || got != sha256.Sum256([]byte(rotated)) {
		t.Fatalf("rotation did not replace digest: %v, %v", enabled, err)
	}
	if err := os.Chmod(filename, 0644); err != nil {
		t.Fatal(err)
	}
	if _, enabled, err := readUserAPIDigest(filename); enabled || err == nil {
		t.Fatal("digest with insufficient protection was accepted")
	}
	if err := removeNATOriginFile(filename); err != nil {
		t.Fatal(err)
	}
	if _, enabled, err := readUserAPIDigest(filename); enabled || err != nil {
		t.Fatalf("disable should leave no active digest: %v, %v", enabled, err)
	}
}

func TestUserAPIRoutesRequireExistingOriginAndTLS(t *testing.T) {
	var forwarded atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer backend.Close()
	st := &State{WS: &WS{Host: testUserAPIHost, Path: "/original-ws-route", Inner: 1}, Disguise: Disguise{Mode: "proxy", URL: backend.URL}}
	nat := &natOrigin{gateway: netip.MustParseAddr("192.0.2.1"), token: natTestToken}
	apiToken := strings.Repeat("a", 64)
	api := newUserAPIHandler(func(digest [32]byte) bool { return digest == sha256.Sum256([]byte(apiToken)) }, nil)
	for _, tc := range []struct {
		name, target, remote, host, sni, originHeader string
		ws, tls                                       bool
		want                                          int
	}{
		{"Reality cannot expose API", userAPIPath, "127.0.0.1:39000", testUserAPIHost, testUserAPIHost, "", false, true, 404},
		{"CF plaintext remains hidden", userAPIPath, "173.245.48.1:39000", testUserAPIHost, "", "", true, false, 404},
		{"Non-CF auth independent of API", userAPIPath, "192.0.2.2:39000", testUserAPIHost, testUserAPIHost, natTestToken, true, true, 404},
		{"NAT secret required", userAPIPath, "192.0.2.1:39000", testUserAPIHost, testUserAPIHost, "", true, true, 404},
		{"API bearer independently required", userAPIPath, "192.0.2.1:39000", testUserAPIHost, testUserAPIHost, natTestToken, true, true, 401},
		{"CF API still needs bearer", userAPIPath, "173.245.48.1:39000", testUserAPIHost, testUserAPIHost, "", true, true, 401},
		{"CF Host scope", userAPIPath, "173.245.48.1:39000", "other.example.org", testUserAPIHost, "", true, true, 404},
		{"CF SNI scope", userAPIPath, "173.245.48.1:39000", testUserAPIHost, "other.example.org", "", true, true, 404},
		{"encoded alias is not proxied", "/api%2fv1/users", "173.245.48.1:39000", testUserAPIHost, testUserAPIHost, "", true, true, 404},
		{"normalized alias is not proxied", "/page/../api//v1/users", "173.245.48.1:39000", testUserAPIHost, testUserAPIHost, "", true, true, 404},
		{"upper case alias is not proxied", "/API/V1/Users", "173.245.48.1:39000", testUserAPIHost, testUserAPIHost, "", true, true, 404},
		{"other management path not proxied", "/api/v1/users/unrecognized", "173.245.48.1:39000", testUserAPIHost, testUserAPIHost, "", true, true, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(`{"action":"status"}`))
			r.RemoteAddr, r.Host = tc.remote, tc.host
			if tc.tls {
				r.TLS = &tls.ConnectionState{ServerName: tc.sni}
			}
			r.Header.Set(originAuthHeader, tc.originHeader)
			r.Header.Set("X-Forwarded-Proto", "https")
			w := httptest.NewRecorder()
			siteHandlerWithUserAPI(st, tc.ws, nat, api).ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Errorf("status = %d, want %d", w.Code, tc.want)
			}
			if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
				t.Error("management request outside the authorized path could be cached")
			}
		})
	}
	if n := forwarded.Load(); n != 0 {
		t.Fatalf("management routes reached disguise backend %d times", n)
	}
	wrongPath := httptest.NewRequest(http.MethodPost, "/ordinary-disguise-path", strings.NewReader(`{"action":"status"}`))
	wrongPath.RemoteAddr, wrongPath.Host = "173.245.48.1:39000", testUserAPIHost
	wrongPath.Header.Set("Authorization", "Bearer "+apiToken)
	refused := httptest.NewRecorder()
	siteHandlerWithUserAPI(st, true, nat, api).ServeHTTP(refused, wrongPath)
	if refused.Code != 404 || forwarded.Load() != 0 {
		t.Fatal("active management bearer forwarded outside the API route")
	}
	for _, target := range []string{"/ordinary-disguise-path", "/api/v1/session"} {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RemoteAddr, r.Host = "173.245.48.1:39000", testUserAPIHost
		w := httptest.NewRecorder()
		siteHandler(st, true, nil).ServeHTTP(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("disguise route %s no longer forwards to its backend", target)
		}
	}
	if forwarded.Load() != 2 {
		t.Fatal("expected both requests to reach the disguise backend")
	}
}

func TestUserAPIDisabledRouteIsHidden(t *testing.T) {
	for _, configErr := range []error{nil, errors.New("malformed protected setting")} {
		h := newUserAPIHandler(func([32]byte) bool { t.Fatal("auth attempted while disabled"); return false }, nil)
		h.configured = func() (bool, error) { return false, configErr }
		r := httptest.NewRequest(http.MethodPost, userAPIPath, strings.NewReader(`{"action":"help"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 64))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 404 || strings.Contains(w.Body.String(), "malformed protected setting") || w.Header().Get("WWW-Authenticate") != "" {
			t.Fatal("disabled or invalid API configuration was exposed")
		}
	}
}

func TestUserAPIRequestValidation(t *testing.T) {
	testToken := strings.Repeat("a", 64)
	saved := sha256.Sum256([]byte(testToken))
	for _, tc := range []struct {
		name, method, query, content, body, wantAction, wantID string
		bearers, ids                                           []string
		wantCode                                               int
		unknownSize, wantHelp                                  bool
	}{
		{name: "missing authorization", body: `{"action":"status"}`, bearers: []string{}, wantCode: 401},
		{name: "bad authorization", body: `{"action":"status"}`, bearers: []string{"wrong"}, wantCode: 401},
		{name: "duplicate bearer", body: `{"action":"status"}`, bearers: []string{testToken, testToken}, wantCode: 401},
		{name: "wrong method", method: "GET", body: `{"action":"status"}`, wantCode: 405},
		{name: "query parameter rejected", query: "?token=must-not-echo", body: `{"action":"status"}`, wantCode: 400},
		{name: "wrong content-type", content: "text/plain", body: `{"action":"status"}`, wantCode: 415},
		{name: "request too large", body: strings.Repeat("x", 8193), wantCode: 413},
		{name: "chunked request too large", body: `{"action":"status"}` + strings.Repeat(" ", 8193), unknownSize: true, wantCode: 413},
		{name: "trailing object rejected", body: `{"action":"status"}{}`, wantCode: 400},
		{name: "unknown fields rejected", body: `{"action":"status","sensitive":"must-not-echo"}`, wantCode: 400},
		{name: "null rejected", body: `null`, wantCode: 400},
		{name: "missing action shows help", body: `{}`, wantCode: 400, wantHelp: true},
		{name: "empty request shows help", body: "", wantCode: 400, wantHelp: true},
		{name: "bad action shows help", body: `{"action":"must-not-echo"}`, wantCode: 400, wantHelp: true},
		{name: "requested help", body: `{"action":"help"}`, wantCode: 200, wantHelp: true},
		{name: "status has no request ID", body: `{"action":"status"}`, wantCode: 200, wantAction: "status"},
		{name: "links needs no request ID", body: `{"action":"links","user":"sample"}`, wantCode: 200, wantAction: "links"},
		{name: "mutation needs request ID", body: `{"action":"add","name":"sample"}`, wantCode: 400},
		{name: "body request ID accepted", body: `{"action":"add","name":"sample","request_id":"op-1"}`, wantAction: "add", wantID: "op-1", wantCode: 201},
		{name: "header request ID accepted", body: `{"action":"set_expire","user":"sample","days":5}`, ids: []string{"op-1"}, wantAction: "set_expire", wantID: "op-1", wantCode: 200},
		{name: "matching request IDs accepted", body: `{"action":"disable","user":"sample","request_id":"op-1"}`, ids: []string{"op-1"}, wantAction: "disable", wantID: "op-1", wantCode: 200},
		{name: "mismatched request IDs rejected", body: `{"action":"disable","user":"sample","request_id":"op-2"}`, ids: []string{"op-1"}, wantCode: 400},
		{name: "duplicate identifier headers rejected", body: `{"action":"delete","user":"sample","request_id":"op-1"}`, ids: []string{"op-1", "op-1"}, wantCode: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method, content, bearers := tc.method, tc.content, tc.bearers
			if method == "" {
				method = http.MethodPost
			}
			if content == "" {
				content = "application/json"
			}
			if bearers == nil {
				bearers = []string{testToken}
			}
			r := httptest.NewRequest(method, userAPIPath+tc.query, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", content)
			for _, bearer := range bearers {
				r.Header.Add("Authorization", "Bearer "+bearer)
			}
			for _, id := range tc.ids {
				r.Header.Add("Idempotency-Key", id)
			}
			if tc.unknownSize {
				r.ContentLength = -1
			}
			var called bool
			h := newUserAPIHandler(func(got [32]byte) bool { return got == saved }, func(req UserRequest, digest [32]byte) (UserResponse, error) {
				called = true
				if req.Action != tc.wantAction || req.RequestID != tc.wantID || digest != saved {
					t.Errorf("unexpected dispatch %s or incorrect request ID / authentication", req.Action)
				}
				return UserResponse{User: &UserInfo{Name: "sample"}}, nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.wantCode || called != (tc.wantAction != "") {
				t.Errorf("status %d and called %v, want %d and %v", w.Code, called, tc.wantCode, tc.wantAction != "")
			}
			var response userAPIResponse
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatalf("response was not JSON: %v", err)
			}
			if (len(response.ValidActions) == 9 && len(response.Actions) == 9) != tc.wantHelp || response.OK != (w.Code < 300) {
				t.Error("response help or success flag differs from intended status")
			}
			if strings.Contains(w.Body.String(), "must-not-echo") || strings.Contains(w.Body.String(), testToken) || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
				t.Error("response was cacheable or exposed a sensitive value")
			}
		})
	}
}

func TestUserAPIBoundsAndSanitizesErrors(t *testing.T) {
	r := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, userAPIPath, strings.NewReader(`{"action":"status"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 64))
		return r
	}
	var called int
	h := newUserAPIHandler(func([32]byte) bool { return true }, func(UserRequest, [32]byte) (UserResponse, error) {
		called++
		return UserResponse{}, errors.New("service failed with sensitive value")
	})
	for i := 0; i < userAPIMaxInFlight; i++ {
		h.inFlight <- struct{}{}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r())
	if w.Code != 429 || called != 0 {
		t.Fatal("concurrent management requests were not bounded")
	}
	for i := 0; i < userAPIMaxInFlight; i++ {
		<-h.inFlight
	}
	for i := 0; i < userAPIBurst; i++ {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r())
		if w.Code != 503 || strings.Contains(w.Body.String(), "sensitive value") {
			t.Fatal("internal error details were exposed to client")
		}
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r())
	if w.Code != 429 || called != userAPIBurst || w.Header().Get("Retry-After") == "" {
		t.Fatal("management request rate was not bounded")
	}
}
