package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestUserAPIThroughExistingTrustedHTTPS(t *testing.T) {
	store, st, _ := testUserStore(t)
	st.WS = nil
	st.TLS = &TLSHost{Host: "node.example.com"}
	st.AnyTLS = &AnyTLS{Port: 7443, Password: "test-only-password"}
	token := strings.Repeat("d", 64)
	api := newUserAPIHandler(func(d [32]byte) bool { return d == sha256.Sum256([]byte(token)) }, func(req UserRequest, _ [32]byte) (UserResponse, error) {
		return store.request(req, time.Now().UTC())
	})
	config := userAPIHTTPSConfig{Host: "example.com"}
	upstream := httptest.NewTLSServer(config.handler(api))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.TLSClientConfig.ServerName = config.Host
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(upstreamURL)
			req.Out.Host = config.Host
		},
	}
	frontend := httptest.NewTLSServer(proxy)
	defer frontend.Close()
	query := func(client *http.Client, url string, bearer bool) *http.Response {
		t.Helper()
		r, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"action":"status"}`))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		if bearer {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	unauth := query(frontend.Client(), frontend.URL+userAPIPath, false)
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("existing HTTPS service bypassed management auth: %d", unauth.StatusCode)
	}
	resp := query(frontend.Client(), frontend.URL+userAPIPath, true)
	defer resp.Body.Close()
	var result userAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != http.StatusOK || !result.OK || len(result.Users) != 1 {
		t.Fatalf("independent API did not reach user management without CF or WS: %d (%v)", resp.StatusCode, err)
	}
	if p := result.Users[0].Protocols; len(p) != 1 || p[0] != "anytls" || !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatal("existing HTTPS path changed response or default user configuration")
	}
}

func TestUserAPITransportSharesAuthenticationAndLimiter(t *testing.T) {
	st := &State{WS: &WS{Host: "example.com"}}
	nat := &natOrigin{gateway: netip.MustParseAddr("192.0.2.1"), token: natTestToken}
	shared := newUserAPIHandler(func([32]byte) bool { return true }, nil)
	shared.available = 1
	config := userAPIHTTPSConfig{Host: "example.com"}
	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, userAPIPath, strings.NewReader(`{"action":"help"}`))
		r.Host = "example.com"
		r.TLS = &tls.ConnectionState{ServerName: "example.com"}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("c", 64))
		return r
	}
	direct := httptest.NewRecorder()
	config.handler(shared).ServeHTTP(direct, request())
	if direct.Code != http.StatusOK {
		t.Fatalf("dedicated API rejected authenticated request: %d", direct.Code)
	}
	r := request()
	r.RemoteAddr = "192.0.2.1:41707"
	r.Header.Set(originAuthHeader, natTestToken)
	viaNAT := httptest.NewRecorder()
	siteHandlerWithUserAPI(st, true, nat, shared).ServeHTTP(viaNAT, r)
	if viaNAT.Code != http.StatusTooManyRequests {
		t.Fatalf("duplicated limiter budget with two HTTPS transports: %d", viaNAT.Code)
	}
}
