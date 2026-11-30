package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestManagedUsersPopulateOnlyTheirInbounds(t *testing.T) {
	st := &State{
		IP4: "192.0.2.5", TLS: &TLSHost{Host: "node.example.org"}, Token: "default-sub-placeholder",
		Reality:   &Reality{Port: 8443, Fallback: 8080, UUID: "default-reality-placeholder"},
		WS:        &WS{Host: "ws.example.org", Port: 2096, Inner: 2080, UUID: "default-ws-placeholder", Path: "/ws"},
		AnyTLS:    &AnyTLS{Port: 4443, Password: "default-anytls-placeholder"},
		Hy2:       &Hy2{Port: 3128, Password: "default-hy2-placeholder"},
		Outbounds: []*Outbound{{Name: "example", Config: map[string]any{"type": "direct"}}},
		TestPort:  1080, TestPass: "outbound-test-placeholder",
	}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	reg := &UserRegistry{}
	add := func(name string, protocols []string, expire string) {
		t.Helper()
		if _, err := mutateUsers(reg, st, UserRequest{Action: "add", Name: name, Protocols: protocols, Expires: expire}, now); err != nil {
			t.Fatal(err)
		}
	}
	add("all", nil, "")
	add("partial", []string{"ws", "hy2"}, "")
	add("expired", nil, now.Format(time.RFC3339))
	add("disabled", nil, "")
	if _, err := mutateUsers(reg, st, UserRequest{Action: "disable", User: "disabled"}, now); err != nil {
		t.Fatal(err)
	}
	if err := reg.validate(); err != nil {
		t.Fatal(err)
	}
	legacy, _ := sbConfig(st)
	empty, _ := sbConfigWithUsers(st, &UserRegistry{}, now)
	if !reflect.DeepEqual(legacy, empty) {
		t.Fatal("empty registry changed the legacy configuration")
	}
	config, count := sbConfigWithUsers(st, reg, now)
	if count != 4 {
		t.Fatalf("unexpected installed inbound count: %d", count)
	}
	inbounds := func(config map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, raw := range config["inbounds"].([]any) {
			in := raw.(map[string]any)
			out[in["tag"].(string)] = in
		}
		return out
	}
	byTag, legacyByTag := inbounds(config), inbounds(legacy)
	if !reflect.DeepEqual(byTag[testTag], legacyByTag[testTag]) || !reflect.DeepEqual(config["route"], legacy["route"]) {
		t.Fatal("managed users changed outbound test credentials or routing")
	}
	all, partial := reg.Users[0], reg.Users[1]
	for _, spec := range []struct{ tag, field, primary, secondary string }{
		{"reality", "uuid", all.RealityUUID, ""}, {"ws", "uuid", all.WSUUID, partial.WSUUID},
		{"anytls", "password", all.AnyTLSPassword, ""}, {"hy2", "password", all.Hy2Password, partial.Hy2Password},
	} {
		in := byTag[spec.tag]
		users := in["users"].([]any)
		if !reflect.DeepEqual(users[0], legacyByTag[spec.tag]["users"].([]any)[0]) {
			t.Errorf("default %s credentials were changed", spec.tag)
		}
		if len(users) < 2 || users[1].(map[string]any)[spec.field] != spec.primary || users[1].(map[string]any)["name"] != "all" {
			t.Fatalf("wrong additional user on %s", spec.tag)
		}
		if spec.tag == "reality" && users[1].(map[string]any)["flow"] != "xtls-rprx-vision" {
			t.Error("Reality did not preserve the required flow")
		}
		if (spec.secondary == "" && len(users) != 2) || (spec.secondary != "" && (len(users) != 3 || users[2].(map[string]any)[spec.field] != spec.secondary)) {
			t.Errorf("protocol authorization or account expiry failed for %s", spec.tag)
		}
	}
	if configBytes, _ := json.Marshal(config); strings.Contains(string(configBytes), all.SubscriptionToken) || strings.Contains(string(configBytes), st.Token) {
		t.Error("subscription credentials appeared in generated runtime config")
	}
	infoBytes, err := json.Marshal(reg.userList(st, now))
	if err != nil {
		t.Fatal(err)
	}
	for _, credential := range []string{all.RealityUUID, all.WSUUID, all.AnyTLSPassword, all.Hy2Password, all.SubscriptionToken, st.Token} {
		if strings.Contains(string(infoBytes), credential) {
			t.Error("public user metadata leaked credentials")
		}
	}
}

func TestManagedUserExpiryLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st, reg := &State{WS: &WS{}}, &UserRegistry{}
	u, err := mutateUsers(reg, st, UserRequest{Action: "add", User: "Example", Expires: "30"}, now)
	if err != nil {
		t.Fatal(err)
	}
	update := func(action, expiry string, at time.Time) {
		t.Helper()
		if _, err := mutateUsers(reg, st, UserRequest{Action: action, User: "example", Expires: expiry}, at); err != nil {
			t.Fatal(err)
		}
	}
	if !u.ExpiresAt.Equal(now.AddDate(0, 0, 30)) || !u.active(now) || u.active(*u.ExpiresAt) {
		t.Fatal("expiry should include the start and exclude the configured deadline")
	}
	update("set_expire", "+10", now)
	if !u.ExpiresAt.Equal(now.AddDate(0, 0, 40)) {
		t.Fatal("extension of an active account should preserve remaining validity")
	}
	update("set_expire", "-15", now)
	if !u.ExpiresAt.Equal(now.AddDate(0, 0, 25)) {
		t.Fatal("deduction should use the recorded expiration as its base")
	}
	dayAfterExpiry := u.ExpiresAt.AddDate(0, 0, 1)
	if got := managedUserInfo(u, dayAfterExpiry); got.Status != "expired" || !got.Enabled {
		t.Fatal("natural expiration must differ from administrator disable")
	}
	update("set_expire", "+30", dayAfterExpiry)
	if !u.ExpiresAt.Equal(dayAfterExpiry.AddDate(0, 0, 30)) || !u.active(dayAfterExpiry) {
		t.Fatal("renewing an expired enabled account should start from now")
	}
	update("disable", "", dayAfterExpiry)
	update("set_expire", "2090-12-30T00:00:00+08:00", dayAfterExpiry)
	if u.active(dayAfterExpiry) || u.ExpiresAt.Location() != time.UTC || u.ExpiresAt.Hour() != 16 || u.ExpiresAt.Day() != 29 {
		t.Fatal("renewal should normalize UTC and preserve administrative disable")
	}
	update("enable", "", dayAfterExpiry)
	update("set_expire", "permanent", dayAfterExpiry)
	if u.ExpiresAt != nil || !u.active(dayAfterExpiry) {
		t.Fatal("enabled account should be reusable and support permanent validity")
	}
	if _, err := mutateUsers(reg, st, UserRequest{Action: "set_expire", User: u.ID, Expires: "-10"}, now); !errors.Is(err, errUserInvalid) {
		t.Fatal("deducting from permanent validity should require specifying a deadline first")
	}
}

func TestManagedUserPermissionsAndProtectedDefault(t *testing.T) {
	st, reg, now := &State{Reality: &Reality{}, WS: &WS{}}, &UserRegistry{}, time.Now()
	for _, action := range []string{"disable", "enable", "delete", "set_expire", "set_protocols", "add"} {
		if _, err := mutateUsers(reg, st, UserRequest{Action: action, User: "DEFAULT"}, now); !errors.Is(err, errUserProtected) {
			t.Errorf("%s did not honor the protected default", action)
		}
	}
	if got, err := reg.userInfo(st, "Dun", now); err != nil || got.ID != "dun" || !got.Protected || len(got.Protocols) != 2 {
		t.Fatal("legacy user not available as a protected projection")
	}
	first, err := mutateUsers(reg, st, UserRequest{Action: "add", Name: "Example", Protocols: []string{"reality"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mutateUsers(reg, st, UserRequest{Action: "add", Name: "example"}, now); !errors.Is(err, errUserExists) {
		t.Fatal("case-insensitive name collision not rejected")
	}
	second, err := mutateUsers(reg, st, UserRequest{Action: "add"}, now)
	if err != nil || !strings.HasPrefix(second.Name, "user-") || second.SubscriptionToken == first.SubscriptionToken {
		t.Fatal("automatic username and credential generation failed")
	}
	for _, protocols := range [][]string{nil, {"anytls"}, {"reality", "REALITY"}} {
		if _, err := mutateUsers(reg, st, UserRequest{Action: "set_protocols", User: first.ID, Protocols: protocols}, now); !errors.Is(err, errUserInvalid) {
			t.Errorf("invalid protocol request accepted: %v", protocols)
		}
	}
	updated, err := mutateUsers(reg, st, UserRequest{Action: "set_protocols", User: first.ID, Protocols: []string{"ws"}}, now)
	if err != nil || updated.allows("reality", now) || !updated.allows("ws", now) || updated.WSUUID != first.WSUUID {
		t.Fatal("protocol change did not preserve per-user credentials and replace grants")
	}
	updated, err = mutateUsers(reg, st, UserRequest{Action: "set_protocols", User: first.ID, Protocols: []string{}}, now)
	if err != nil || len(updated.Protocols) != 0 || !updated.Enabled {
		t.Fatal("empty protocol list should revoke all grants without changing administrator state")
	}
	if _, err := mutateUsers(reg, st, UserRequest{Action: "delete", User: first.ID}, now); err != nil || len(reg.Users) != 1 {
		t.Fatal("deletion did not remove only the selected managed user")
	}
}
