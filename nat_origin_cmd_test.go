package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNATOriginEnvironmentMatches(t *testing.T) {
	want := map[string]string{"DUN_NAT_GATEWAY": "192.0.2.6", "DUN_ORIGIN_TOKEN": "synthetic-value"}
	good := "TERM=xterm\x00DUN_NAT_GATEWAY=192.0.2.6\x00DUN_ORIGIN_TOKEN=synthetic-value\x00"
	if !natOriginEnvironmentMatches([]byte(good), want) {
		t.Fatal("expected process environment matched incorrectly")
	}
	for _, env := range []string{
		good + "DUN_ORIGIN_TOKEN=synthetic-value\x00",
		"DUN_NAT_GATEWAY=192.0.2.6\x00",
		strings.Replace(good, "synthetic-value", "other-value", 1),
	} {
		if natOriginEnvironmentMatches([]byte(env), want) {
			t.Error("unexpected process environment accepted")
		}
	}
}

func TestNATOriginJournalServiceManager(t *testing.T) {
	legacy := &natOriginJournal{}
	openrc := &natOriginJournal{Manager: "openrc"}
	if !legacy.matchesManager("systemd") || legacy.matchesManager("openrc") ||
		!openrc.matchesManager("openrc") || openrc.matchesManager("systemd") {
		t.Fatal("NAT journal must match its original service manager, with systemd as the legacy default")
	}
}

func TestNATOriginRollbackDisablesHeaderBeforeSSL(t *testing.T) {
	const zoneID = "11111111111111111111111111111111"
	const sslID = "22222222222222222222222222222222"
	const headerID = "33333333333333333333333333333333"
	const configID = "44444444444444444444444444444444"
	const transformID = "55555555555555555555555555555555"
	for _, deny := range []bool{false, true} {
		name := "success"
		if deny {
			name = "header disable denied"
		}
		t.Run(name, func(t *testing.T) {
			const host = "ws.example.org"
			original := &natCFRule{ID: sslID, Description: rulePrefix + host, Expression: `(http.host eq "ws.example.org")`, Action: "set_config",
				Enabled: new(true), Params: map[string]json.RawMessage{"ssl": json.RawMessage(`"flexible"`)}}
			plan := &natCFPlan{ZoneID: zoneID, Host: host, SSL: original}
			strict := *original
			strict.Params = map[string]json.RawMessage{"ssl": json.RawMessage(`"strict"`)}
			header := &natCFRule{ID: headerID, Ref: plan.ruleRef("header"), Expression: `(http.host eq "ws.example.org" and ssl)`, Action: "rewrite",
				Enabled: new(true), Params: map[string]json.RawMessage{"headers": json.RawMessage(`{"x-dun-origin-auth":{"operation":"set","value":"synthetic"}}`)}}
			var writes []string
			mockCF(t, func(req *http.Request) (*http.Response, error) {
				path := req.URL.Path
				var rs *natCFRuleset
				switch {
				case req.Method == http.MethodGet && strings.Contains(path, natCFTransformPhase):
					rs = &natCFRuleset{ID: transformID}
					if header != nil {
						rs.Rules = []*natCFRule{header}
					}
				case req.Method == http.MethodGet && strings.Contains(path, natCFConfigPhase):
					rs = &natCFRuleset{ID: configID, Rules: []*natCFRule{&strict}}
				case req.Method == http.MethodPatch && strings.HasSuffix(path, headerID):
					writes = append(writes, "disable header")
					if deny {
						return cfResponse(403, `{"success":false,"errors":[{"code":10000}]}`), nil
					}
					header.Enabled = new(false)
				case req.Method == http.MethodDelete && strings.HasSuffix(path, headerID):
					writes = append(writes, "delete header")
					header = nil
				case req.Method == http.MethodPatch && strings.HasSuffix(path, sslID):
					writes = append(writes, "restore SSL")
				default:
					t.Errorf("unexpected mock API operation %s %s", req.Method, path)
				}
				data, _ := json.Marshal(rs)
				return cfResponse(200, `{"success":true,"result":`+string(data)+`}`), nil
			})
			local := natOriginLocalPaths{Dir: filepath.Join(t.TempDir(), "nat-origin")}
			path := filepath.Join(local.Dir, "automation.json")
			journal := &natOriginJournal{Host: host, Zone: zoneID, Local: &natOriginLocalSnapshot{}, Cloud: plan, HeaderTouched: true, SSLTouched: true}
			if err := saveNATOriginJournal(path, journal); err != nil {
				t.Fatal(err)
			}
			loaded, err := readNATOriginJournal(path)
			if err != nil || loaded == nil {
				t.Fatalf("failed to reload rollback journal: %v", err)
			}
			err = rollbackNATSetup(&CF{Token: "mock-token"}, local, path, loaded)
			leftover, readErr := readNATOriginJournal(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			want := []string{"disable header", "delete header", "restore SSL"}
			if deny {
				want = want[:1]
			}
			if (err != nil) != deny || (leftover != nil) != deny || !reflect.DeepEqual(writes, want) {
				t.Errorf("err = %v, backup retained = %t, write order = %v", err, leftover != nil, writes)
			}
		})
	}
}
