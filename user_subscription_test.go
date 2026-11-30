package main

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func managedSubscriptionFixture() (*State, ManagedUser) {
	return &State{
			IP4: "192.0.2.10", Token: "legacy-subscription",
			CFIP:    CFIPOpt{NoWetest: true, NoDomains: true},
			TLS:     &TLSHost{Host: "tls.example.org"},
			Reality: &Reality{PubPort: 8443, UUID: "legacy-reality", PublicKey: "reality-public", ShortID: "01234567"},
			WS:      &WS{Host: "ws.example.org", PubPort: 9443, Path: "/ws-test", UUID: "legacy-ws"},
			AnyTLS:  &AnyTLS{PubPort: 7443, Password: "legacy-anytls"},
			Hy2:     &Hy2{PubPort: 7350, Password: "legacy-hy2", Obfs: "shared-gecko", HopStart: 7350, HopEnd: 7399, HopSec: 30},
		}, ManagedUser{
			ID: "user-1", Name: "alice", Enabled: true,
			Protocols: []string{"reality", "ws", "anytls", "hy2"}, SubscriptionToken: strings.Repeat("a", 64),
			RealityUUID: "alice-reality", WSUUID: "alice-ws", AnyTLSPassword: "alice-anytls", Hy2Password: "alice-hy2",
		}
}

func TestManagedUserLinksRetainTopologyAndIsolateCredentials(t *testing.T) {
	st, user := managedSubscriptionFixture()
	now := time.Now()
	legacyV2Ray, legacyClash := subV2ray(st), subClash(st)
	links, err := managedUserLinks(st, &user, now)
	if err != nil {
		t.Fatal(err)
	}
	direct := strings.Join(links.Links, "\n")
	for _, want := range []string{
		"alice-reality@192.0.2.10:8443", "pbk=reality-public", "sid=01234567", "alice-ws@ws.example.org:443", "path=%2Fws-test",
		"alice-anytls@tls.example.org:7443", "alice-hy2@tls.example.org:7350", "obfs-password=shared-gecko", "mport=7350-7399",
	} {
		if !strings.Contains(direct, want) {
			t.Errorf("expected links to contain %q", want)
		}
	}
	if strings.Contains(direct, "legacy-") || legacyV2Ray != subV2ray(st) || legacyClash != subClash(st) {
		t.Fatal("creating one user's links must not expose or change the existing default user's subscription")
	}
	base := "https://ws.example.org/subscriptions/" + user.SubscriptionToken
	if links.V2Ray != base+"/sub" || links.Clash != base+"/clash" {
		t.Fatal("new subscription URL must use the configured WS host and a user-specific token")
	}
	defaults := defaultManagedUserLinks(st)
	if defaults.V2Ray != "https://ws.example.org/legacy-subscription/sub" || defaults.Clash != "https://ws.example.org/legacy-subscription/clash" || strings.Contains(strings.Join(defaults.Links, "\n"), "alice-") {
		t.Fatal("explicit default-user links did not preserve legacy links/subscriptions")
	}

	user.Protocols = []string{"anytls"}
	links, err = managedUserLinks(st, &user, now)
	if err != nil || len(links.Links) != 1 || !strings.HasPrefix(links.Links[0], "anytls://alice-anytls@") || links.V2Ray != base+"/sub" {
		t.Fatal("allowed protocols must filter links independently of the subscription's transport host")
	}
	st.WS = nil
	links, err = managedUserLinks(st, &user, now)
	if err != nil || !strings.HasPrefix(links.V2Ray, "https://tls.example.org:8443/subscriptions/") {
		t.Fatal("Reality TLS fallback must preserve the configured external port")
	}
	st.Reality = nil
	links, err = managedUserLinks(st, &user, now)
	if err != nil || len(links.Links) != 1 || links.V2Ray != "" || links.Clash != "" {
		t.Fatal("AnyTLS without WS or Reality must only expose direct links")
	}
}

func TestManagedUserSubscriptionReadOnlyAndIsolated(t *testing.T) {
	st, alice := managedSubscriptionFixture()
	alice.Protocols = []string{"reality", "ws"}
	bob := alice
	bob.Name, bob.SubscriptionToken, bob.RealityUUID, bob.WSUUID = "bob", strings.Repeat("b", 64), "bob-reality", "bob-ws"
	blocked := bob
	blocked.SubscriptionToken, blocked.Enabled = strings.Repeat("c", 64), false
	expired := bob
	end := time.Now().Add(-time.Minute)
	expired.SubscriptionToken, expired.ExpiresAt = strings.Repeat("d", 64), &end

	for _, tc := range []struct {
		name, method, path string
		status             int
		lookup             bool
	}{
		{"alice v2ray", "GET", "/subscriptions/" + alice.SubscriptionToken + "/sub", http.StatusOK, true},
		{"bob clash", "GET", "/subscriptions/" + bob.SubscriptionToken + "/clash", http.StatusOK, true},
		{"head", "HEAD", "/subscriptions/" + alice.SubscriptionToken + "/sub", http.StatusOK, true},
		{"disabled", "GET", "/subscriptions/" + blocked.SubscriptionToken + "/sub", http.StatusNotFound, true},
		{"expired", "GET", "/subscriptions/" + expired.SubscriptionToken + "/sub", http.StatusNotFound, true},
		{"missing", "GET", "/subscriptions/" + strings.Repeat("e", 64) + "/sub", http.StatusNotFound, true},
		{"unparsed token", "GET", "/subscriptions/bad/sub", http.StatusNotFound, false},
		{"alias", "GET", "/./subscriptions/" + alice.SubscriptionToken + "/sub", http.StatusNotFound, false},
		{"case alias", "GET", "/SUBSCRIPTIONS/" + alice.SubscriptionToken + "/sub", http.StatusNotFound, false},
		{"backslash alias", "GET", "/prefix/..%5csubscriptions%5c" + alice.SubscriptionToken + "/sub", http.StatusNotFound, false},
		{"escaped token", "GET", "/subscriptions/%61" + alice.SubscriptionToken[1:] + "/sub", http.StatusNotFound, false},
		{"method", "POST", "/subscriptions/" + alice.SubscriptionToken + "/sub", http.StatusMethodNotAllowed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !isUserSubscriptionPath(httptest.NewRequest(tc.method, tc.path, nil).URL.Path) {
				t.Fatal("private subscriptions route could be sent to the disguise backend")
			}
			recorder := httptest.NewRecorder()
			called := false
			userSubscriptionHandler(recorder, httptest.NewRequest(tc.method, tc.path, nil), func(token string) (*State, *ManagedUser, error) {
				called = true
				for _, user := range []*ManagedUser{&alice, &bob, &blocked, &expired} {
					if token == user.SubscriptionToken {
						return st, user, nil
					}
				}
				return nil, nil, errors.New("test token is missing")
			})
			if recorder.Code != tc.status || tc.lookup != called || !strings.Contains(recorder.Header().Get("Cache-Control"), "no-store") {
				t.Fatalf("status=%d lookup=%t cache=%q", recorder.Code, called, recorder.Header().Get("Cache-Control"))
			}
			body := recorder.Body.String()
			if tc.name == "alice v2ray" {
				decoded, err := base64.StdEncoding.DecodeString(body)
				if err != nil || !strings.Contains(string(decoded), "alice-ws") || !strings.Contains(string(decoded), "alice-reality") || strings.Contains(string(decoded), "alice-anytls") || strings.Contains(string(decoded), "bob-") || strings.Contains(string(decoded), "legacy-") {
					t.Fatal("v2ray feed included another user's credential or omitted allowed protocols")
				}
			}
			if tc.name == "bob clash" && (!strings.Contains(body, "bob-ws") || !strings.Contains(body, "bob-reality") || !strings.Contains(body, "proxy-groups:") || strings.Contains(body, "alice-") || strings.Contains(body, "legacy-")) {
				t.Fatal("Clash feed included another user's credential or omitted relevant structures")
			}
			if tc.name == "head" && body != "" || tc.status != http.StatusOK && (strings.Contains(body, "alice-") || strings.Contains(body, "bob-") || strings.Contains(body, "legacy-")) {
				t.Fatal("HEAD or a failed authorization disclosed subscription content")
			}
		})
	}
}
