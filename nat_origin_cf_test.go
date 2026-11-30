package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const (
	natCFTestZone      = "00000000000000000000000000000001"
	natCFTestHost      = "ws.example.org"
	natCFTestSSL       = "00000000000000000000000000000002"
	natCFTestRule      = "00000000000000000000000000000003"
	natCFTestHead      = "00000000000000000000000000000004"
	natCFTestAuth      = "00000000000000000000000000000005"
	natCFTestOtherRule = "00000000000000000000000000000006"
)

func TestNATCFRuleLifecycle(t *testing.T) {
	const zone = "/client/v4/zones/" + natCFTestZone
	const sets = zone + "/rulesets"
	const configRulePath = sets + "/" + natCFTestSSL + "/rules/" + natCFTestRule
	const authRulesPath = sets + "/" + natCFTestHead + "/rules"
	const authRulePath = authRulesPath + "/" + natCFTestAuth

	original := &natCFRule{
		ID: natCFTestRule, Description: rulePrefix + natCFTestHost,
		Expression: `(http.host eq "ws.example.org")`, Action: "set_config",
		Params: map[string]json.RawMessage{"ssl": json.RawMessage(`"flexible"`), "bic": json.RawMessage(`false`)},
	}
	other := &natCFRule{
		ID: natCFTestOtherRule, Expression: `(http.host eq "another.example.org")`, Action: "set_config",
		Params: map[string]json.RawMessage{"ssl": json.RawMessage(`"strict"`)},
	}
	var activeSSL = original
	var activeHeader *natCFRule
	var writes []string
	mockCF(t, func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		if r.Method == http.MethodGet {
			var result any
			switch path {
			case zone:
				result = cfZone{ID: natCFTestZone, Name: "example.org"}
			case "/client/v4/certificates":
				if r.URL.Query().Get("zone_id") != natCFTestZone {
					t.Error("certificates list omitted target zone")
				}
				result = []any{}
			case sets + "/phases/" + natCFConfigPhase + "/entrypoint":
				result = natCFRuleset{ID: natCFTestSSL, Rules: []*natCFRule{activeSSL, other}}
			case sets + "/phases/" + natCFTransformPhase + "/entrypoint":
				var rules []*natCFRule
				if activeHeader != nil {
					rules = append(rules, activeHeader)
				}
				result = natCFRuleset{ID: natCFTestHead, Rules: rules}
			default:
				t.Fatalf("unexpected GET to %s", path)
			}
			return natCFTestResult(t, result), nil
		}
		writes = append(writes, r.Method+" "+path)
		var rule natCFRule
		if r.Method != http.MethodDelete {
			if err := json.NewDecoder(r.Body).Decode(&rule); err != nil || rule.ID != "" {
				t.Fatalf("invalid request for per-rule edit (%s %s)", r.Method, path)
			}
		}
		switch {
		case r.Method == http.MethodPatch && path == configRulePath:
			rule.ID = natCFTestRule
			activeSSL = &rule
			if string(rule.Params["bic"]) != "false" {
				t.Error("updating SSL lost an unrelated configuration parameter")
			}
		case r.Method == http.MethodPost && path == authRulesPath, r.Method == http.MethodPatch && path == authRulePath:
			rule.ID = natCFTestAuth
			activeHeader = &rule
		case r.Method == http.MethodDelete && path == authRulePath:
			activeHeader = nil
		default:
			t.Fatalf("unexpected mutation %s %s", r.Method, path)
		}
		return natCFTestResult(t, nil), nil
	})
	c := &CF{Token: "test-api-token"}
	st := &State{Zone: &Zone{ID: natCFTestZone, Name: "example.org"}, WS: &WS{Host: natCFTestHost}}
	plan, err := natCFPreflight(c, st)
	if err != nil || plan.HasActiveHeader() || len(writes) != 0 {
		t.Fatalf("initial preflight did not produce a read-only usable plan: %v", err)
	}
	if err := plan.RestoreSSL(c); err != nil || len(writes) != 0 {
		t.Fatalf("rollback wrote an SSL rule that was already unchanged: %v", err)
	}
	if err := plan.SetHeader(c, natTestToken); err == nil || len(writes) != 0 {
		t.Fatal("header was issued without strict origin configuration")
	}
	steps := []struct {
		name string
		run  func() error
	}{
		{"enable strict", func() error { return plan.SetStrict(c) }},
		{"verify strict", func() error { return plan.CheckStrict(c) }},
		{"repeat strict", func() error { return plan.SetStrict(c) }},
		{"setup header", func() error { return plan.SetHeader(c, natTestToken) }},
		{"verify header", func() error { return plan.CheckHeader(c, natTestToken) }},
		{"repeat header", func() error { return plan.SetHeader(c, natTestToken) }},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
	}
	if len(writes) != 2 || plan.RestoreSSL(c) == nil || len(writes) != 2 {
		t.Fatal("duplicate writes or restored a plaintext mode with the header still configured")
	}
	for _, step := range []func(*CF) error{plan.DisableHeader, plan.DisableHeader, plan.RestoreSSL, plan.RestoreHeader, plan.RestoreHeader} {
		if err := step(c); err != nil {
			t.Fatalf("rollback failed: %v", err)
		}
	}
	want := []string{"PATCH " + configRulePath, "POST " + authRulesPath, "PATCH " + authRulePath, "PATCH " + configRulePath, "DELETE " + authRulePath}
	if !reflect.DeepEqual(writes, want) || activeHeader != nil || !reflect.DeepEqual(activeSSL, original) {
		t.Fatalf("rollback did not restore scoped rules: %v", writes)
	}
}

func TestNATCFPreflightReportsSafeAPIDiagnostics(t *testing.T) {
	const sensitive = "test-api-token-that-must-not-leak"
	for _, tc := range []struct {
		name, body, detail string
		status             int
		missing            bool
	}{
		{"missing rule set", `{"success":false,"errors":[{"code":10003,"message":"could not find the ruleset"}]}`, "", http.StatusNotFound, true},
		{"missing phase without error code", `{"success":false,"errors":[{"message":"could not find entrypoint ruleset for phase http_request_late_transform"}]}`, "", http.StatusNotFound, true},
		{"ambiguous 404", `{"success":false,"errors":[null]}`, "无法确认", http.StatusNotFound, false},
		{"invalid JSON", "not valid JSON", "不是有效", http.StatusBadGateway, false},
		{"permission", `{"success":false,"errors":[{"code":10000,"message":"` + sensitive + `","error_chain":[{"code":10001,"message":"` + natTestToken + `"}]}]}`, "10000/10001", http.StatusForbidden, false},
		{"unrelated missing field", `{"success":false,"errors":[{"code":10003,"message":"could not find the rule"}]}`, "无法确认", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCF(t, func(r *http.Request) (*http.Response, error) {
				return cfResponse(tc.status, tc.body), nil
			})
			plan := &natCFPlan{ZoneID: natCFTestZone, Host: natCFTestHost}
			rs, err := plan.readRuleset(&CF{Token: sensitive}, natCFTransformPhase)
			if tc.missing {
				if err != nil || rs == nil || rs.ID != "" {
					t.Fatalf("known missing entrypoint should return an empty ruleset: %v", err)
				}
				return
			}
			if err == nil || rs != nil || !strings.Contains(err.Error(), tc.detail) || strings.Contains(err.Error(), sensitive) || strings.Contains(err.Error(), natTestToken) {
				t.Error("response was not diagnosed with redacted Cloudflare details")
			}
			if tc.status == http.StatusForbidden && !strings.Contains(err.Error(), "Transform Rules") {
				t.Error("permission guidance should identify the specific API permission")
			}
		})
	}
}

func TestNATCFRulePrecedence(t *testing.T) {
	plan := &natCFPlan{Host: natCFTestHost}
	ssl := &natCFRule{ID: natCFTestRule, Expression: `(http.host eq "ws.example.org")`}
	override := &natCFRule{
		ID: natCFTestOtherRule, Expression: `http.host contains "example.org"`,
		Params: map[string]json.RawMessage{"ssl": json.RawMessage(`"flexible"`)},
	}
	if err := plan.checkSSLPrecedence(&natCFRuleset{Rules: []*natCFRule{ssl, override}}, ssl); err == nil {
		t.Error("a later SSL mode that might affect the target host should block enabling the credential")
	}
	header := &natCFRule{
		ID: natCFTestAuth, Ref: plan.ruleRef("header"), Expression: `(http.host eq "ws.example.org" and ssl)`, Action: "rewrite",
		Params: map[string]json.RawMessage{"headers": json.RawMessage(`{"x-dun-origin-auth":{"operation":"set","value":"fake"}}`)},
	}
	remove := &natCFRule{
		ID: natCFTestOtherRule, Expression: `(http.host eq "ws.example.org")`, Action: "rewrite",
		Params: map[string]json.RawMessage{"headers": json.RawMessage(`{"x-dun-origin-auth":{"operation":"remove"}}`)},
	}
	if err := plan.checkHeaderPrecedence(&natCFRuleset{Rules: []*natCFRule{header, remove}}, header); err == nil {
		t.Error("a later header removal should block enabling the credential")
	}
	if err := plan.checkHeaderPrecedence(&natCFRuleset{Rules: []*natCFRule{remove, header}}, header); err != nil {
		t.Error("an earlier header removal is compatible with a later replacement")
	}
}

func TestNATCFCertificateRequest(t *testing.T) {
	const testCSR = "synthetic CSR"
	const testID = "certificate-id"
	revoked := false
	mockCF(t, func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Hostnames []string `json:"hostnames"`
				Type      string   `json:"request_type"`
				CSR       string   `json:"csr"`
			}
			if r.URL.Path != "/client/v4/certificates" || r.Header.Get("Authorization") != "Bearer test-api-token" || json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Fatal("origin certificate request should use the saved API token")
			}
			if !reflect.DeepEqual(body.Hostnames, []string{natCFTestHost}) || body.Type != "origin-ecc" || body.CSR != testCSR {
				t.Fatal("origin certificate request should scope the CSR to a single named host")
			}
			return natCFTestResult(t, map[string]any{"certificate": "test-certificate", "id": testID}), nil
		case http.MethodDelete:
			if r.URL.Path != "/client/v4/certificates/"+testID {
				t.Fatal("certificate rollback should revoke only the issued certificate")
			}
			if revoked {
				return cfResponse(http.StatusNotFound, `{"success":false,"errors":[{"code":1000,"message":"certificate not found"}]}`), nil
			}
			revoked = true
			return natCFTestResult(t, nil), nil
		}
		t.Fatalf("unexpected method %s", r.Method)
		return nil, nil
	})
	c := &CF{Token: "test-api-token"}
	cert, id, err := natCFIssueCertificate(c, natCFTestHost, testCSR)
	if err != nil || cert != "test-certificate" || id != testID {
		t.Fatalf("issue certificate: %v", err)
	}
	if err := natCFRevokeCertificate(c, id); err != nil {
		t.Fatalf("revoke issued certificate: %v", err)
	}
	if err := natCFRevokeCertificate(c, id); err != nil {
		t.Fatalf("revocation retry after precise missing response: %v", err)
	}
}

func natCFTestResult(t *testing.T, result any) *http.Response {
	t.Helper()
	blob, err := json.Marshal(map[string]any{"success": true, "result": result})
	if err != nil {
		t.Fatal(err)
	}
	return cfResponse(http.StatusOK, string(blob))
}
