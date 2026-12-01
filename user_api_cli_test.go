package main

import (
	"errors"
	"strings"
	"testing"
)

func TestUserAPIEndpointDirectDoesNotDependOnNAT(t *testing.T) {
	cfg := &userAPIHTTPSConfig{Listen: "127.0.0.1:9443", Host: "admin.example.org"}
	for _, tc := range []struct {
		name string
		st   *State
	}{
		{"KVM Reality only", &State{Reality: &Reality{}}},
		{"LXC AnyTLS only", &State{AnyTLS: &AnyTLS{}}},
		{"public Hysteria2 only", &State{Hy2: &Hy2{}}},
		{"CF WS without NAT", &State{WS: &WS{Host: "ws.example.org"}}},
		{"Podman WS with direct HTTPS also configured", &State{Zone: &Zone{ID: "test-zone"}, WS: &WS{Host: "ws.example.org", Port: 8443, PubPort: 8443}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directChecks := 0
			url, mode, err := checkUserAPIEndpoint(tc.st, cfg, func(received *userAPIHTTPSConfig) error {
				if received != cfg {
					t.Fatal("direct check received a different config")
				}
				directChecks++
				return nil
			}, func(*State) error {
				t.Fatal("standalone HTTPS unexpectedly tried to verify Cloudflare NAT")
				return nil
			})
			if err != nil || mode != "独立 HTTPS 监听已核验" || url != "https://admin.example.org:9443"+userAPIPath || directChecks != 1 {
				t.Fatalf("standalone endpoint: mode=%q endpoint=%q, %d checks, error=%v", mode, url, directChecks, err)
			}
		})
	}
}

func TestUserAPIEndpointLegacyAndDirectFailure(t *testing.T) {
	state := &State{WS: &WS{Host: "ws.example.org"}}
	natChecks := 0
	legacy := func(st *State) error {
		if st != state {
			t.Fatal("legacy check received a different state")
		}
		natChecks++
		return nil
	}
	got, mode, err := checkUserAPIEndpoint(state, nil, nil, legacy)
	if err != nil || got != "https://ws.example.org"+userAPIPath || !strings.Contains(mode, "Cloudflare Full (strict)") || natChecks != 1 {
		t.Fatalf("legacy endpoint: %q, %q, checks=%d, error=%v", got, mode, natChecks, err)
	}

	cfg := &userAPIHTTPSConfig{Listen: "127.0.0.1:9443", Host: "admin.example.org"}
	trustedTLSFailure := errors.New("TLS unavailable")
	got, mode, err = checkUserAPIEndpoint(state, cfg, func(*userAPIHTTPSConfig) error { return trustedTLSFailure }, legacy)
	if !errors.Is(err, trustedTLSFailure) || got != "" || mode != "" || natChecks != 1 {
		t.Fatalf("failed direct check should be reported without legacy fallback: %q, %q, checks=%d, error=%v", got, mode, natChecks, err)
	}
	if _, _, err := checkUserAPIEndpoint(&State{}, cfg, nil, nil); err == nil {
		t.Fatal("a deployment without any inbound unexpectedly passed direct API enablement")
	}
}
