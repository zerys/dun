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
	t.Run("existing entrypoint", func(t *testing.T) { testNATCFRuleLifecycle(t, true, false) })
	t.Run("first entrypoint", func(t *testing.T) { testNATCFRuleLifecycle(t, false, false) })
	t.Run("first entrypoint create denied", func(t *testing.T) { testNATCFRuleLifecycle(t, false, true) })
}

func testNATCFRuleLifecycle(t *testing.T, hasTransform, denyCreate bool) {
	const zone = "/client/v4/zones/" + natCFTestZone
	const sets = zone + "/rulesets"
	const configRulePath = sets + "/" + natCFTestSSL + "/rules/" + natCFTestRule
	const authRulesPath = sets + "/" + natCFTestHead + "/rules"
	const authRulePath = authRulesPath + "/" + natCFTestAuth
	initialized := hasTransform

	original := &natCFRule{
		ID: natCFTestRule, Description: rulePrefix + natCFTestHost,
		Expression: `(http.host eq "ws.example.org")`, Action: "set_config",
		Params: map[string]json.RawMessage{"ssl": json.RawMessage(`"flexible"`), "bic": json.RawMessage(`false`)},
	}
	other := &natCFRule{
		ID: natCFTestOtherRule, Expression: `(http.host eq "another.example.org")`, Action: "set_config",
		Params: map[string]json.RawMessage{"ssl": json.RawMessage(`"strict"`)},
	}
	otherHeader := &natCFRule{ID: natCFTestOtherRule, Expression: `(http.host eq "another.example.org")`, Action: "rewrite",
		Params: map[string]json.RawMessage{"headers": json.RawMessage(`{"x-example":{"operation":"set","value":"unrelated"}}`)},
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
			case sets + "/phases/" + natCFTransformPhase + "/entrypoint/versions":
				if hasTransform {
					t.Fatal("the initialized entrypoint should have been read directly")
				}
				result = []any{}
			case sets + "/phases/" + natCFTransformPhase + "/entrypoint":
				if !hasTransform {
					return cfResponse(http.StatusNotFound, `{"success":false,"errors":[{"code":10003,"message":"Unrecognized missing phase wording"}]}`), nil
				}
				rules := []*natCFRule{otherHeader}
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
		if r.Method == http.MethodPost && path == sets {
			var request struct {
				Kind, Phase string
				Rules       []natCFRule
			}
			if hasTransform || json.NewDecoder(r.Body).Decode(&request) != nil || request.Kind != "zone" || request.Phase != natCFTransformPhase || len(request.Rules) != 1 {
				t.Fatal("first setup did not create exactly one new zone entrypoint and scoped rule")
			}
			rule = request.Rules[0]
			headers := make(map[string]natCFHeaderValue)
			host, ssl := natCFHostScope(rule.Expression)
			if host != natCFTestHost || !ssl || !rule.active() || rule.Action != "rewrite" || json.Unmarshal(rule.Params["headers"], &headers) != nil ||
				len(headers) != 1 || headers[strings.ToLower(originAuthHeader)] != (natCFHeaderValue{Operation: "set", Value: natTestToken}) {
				t.Fatal("first setup did not scope the static credential to HTTPS on the configured hostname")
			}
			if denyCreate {
				return cfResponse(http.StatusForbidden, `{"success":false,"errors":[{"code":10000,"message":"`+natTestToken+`"}]}`), nil
			}
			hasTransform = true
		} else if r.Method != http.MethodDelete {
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
		case r.Method == http.MethodPost && (path == authRulesPath || path == sets), r.Method == http.MethodPatch && path == authRulePath:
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
	if err != nil || plan.HasActiveHeader() || plan.missingConfig || plan.missingTransform == initialized || len(writes) != 0 {
		t.Fatalf("initial preflight did not produce a read-only usable plan: %v", err)
	}
	if err := plan.RestoreSSL(c); err != nil || len(writes) != 0 {
		t.Fatalf("rollback wrote an SSL rule that was already unchanged: %v", err)
	}
	if err := plan.SetHeader(c, natTestToken); err == nil || len(writes) != 0 {
		t.Fatal("header was issued without strict origin configuration")
	}
	if denyCreate {
		if err := plan.SetStrict(c); err != nil {
			t.Fatal(err)
		}
		if err := plan.SetHeader(c, natTestToken); err == nil || !strings.Contains(err.Error(), "HTTP 403") || strings.Contains(err.Error(), natTestToken) {
			t.Fatal("denied create must produce a redacted permissions error")
		}
		for _, restore := range []func(*CF) error{plan.DisableHeader, plan.RestoreHeader, plan.RestoreSSL} {
			if err := restore(c); err != nil {
				t.Fatalf("rollback after denied create: %v", err)
			}
		}
		want := []string{"PATCH " + configRulePath, "POST " + sets, "PATCH " + configRulePath}
		if !reflect.DeepEqual(writes, want) || hasTransform || activeHeader != nil || !reflect.DeepEqual(activeSSL, original) {
			t.Fatalf("denied create did not restore only the original SSL rule: %v", writes)
		}
		return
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
	createPath := authRulesPath
	if !initialized {
		createPath = sets
	}
	want := []string{"PATCH " + configRulePath, "POST " + createPath, "PATCH " + authRulePath, "PATCH " + configRulePath, "DELETE " + authRulePath}
	if !reflect.DeepEqual(writes, want) || !hasTransform || activeHeader != nil || !reflect.DeepEqual(activeSSL, original) {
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
		{"unrelated 404 error code", `{"success":false,"errors":[{"code":19999,"message":"could not find the rule"}]}`, "无法确认", http.StatusNotFound, false},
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

func TestNATCFReadRulesetConfirmsAmbiguousEntrypoint(t *testing.T) {
	const entrypoint = "/client/v4/zones/" + natCFTestZone + "/rulesets/phases/" + natCFTransformPhase + "/entrypoint"
	const versions = entrypoint + "/versions"
	const ruleset = "/client/v4/zones/" + natCFTestZone + "/rulesets/" + natCFTestHead
	const sensitive = "test-token-that-must-not-leak-in-ruleset-diagnostics"
	const ambiguous = `{"success":false,"errors":[{"code":10003,"message":"` + sensitive + `"}]}`
	const nested = `{"success":false,"errors":[{"error_chain":[{"code":10003,"message":"` + sensitive + `"}]}]}`
	const empty = `{"success":true,"result":[]}`
	const metadata = `"id":"` + natCFTestHead + `","kind":"zone","phase":"` + natCFTransformPhase + `","version":"2"`
	const record = `{` + metadata + `}`
	const found = `{"success":true,"result":[` + record + `]}`
	const rule = `{"id":"` + natCFTestOtherRule + `","expression":"true","action":"rewrite"}`
	const detail = `{"success":true,"result":{` + metadata + `,"rules":[` + rule + `]}}`
	const direct = `{"success":true,"result":{"id":"` + natCFTestHead + `","rules":[` + rule + `]}}`
	for _, tc := range []struct {
		name, entryBody, versionsBody, detailBody string
		entryStatus, versionsStatus               int
		wantID                                    string
		wantErr                                   bool
	}{
		{name: "existing direct response", entryBody: direct, entryStatus: 200, wantID: natCFTestHead},
		{name: "unknown 10003 confirmed empty", entryBody: ambiguous, versionsBody: empty},
		{name: "nested 10003 confirmed empty", entryBody: nested, versionsBody: empty},
		{name: "unknown 10003 resolves existing phase", entryBody: ambiguous, versionsBody: found, detailBody: detail, wantID: natCFTestHead},
		{name: "403 forbids fallback even with 10003", entryBody: ambiguous, entryStatus: 403, wantErr: true},
		{name: "other code forbids fallback", entryBody: `{"success":false,"errors":[{"code":19999}]}`, wantErr: true},
		{name: "mixed nested authorization code forbids fallback", entryBody: `{"success":false,"errors":[{"code":10003,"error_chain":[{"code":10000}]}]}`, wantErr: true},
		{name: "authorization message forbids fallback", entryBody: `{"success":false,"errors":[{"code":10003,"message":"Permission denied"}]}`, wantErr: true},
		{name: "malformed entrypoint response forbids fallback", entryBody: "upstream 404", wantErr: true},
		{name: "confirmation denied", entryBody: ambiguous, versionsBody: ambiguous, versionsStatus: 403, wantErr: true},
		{name: "confirmation also returns 404", entryBody: ambiguous, versionsBody: ambiguous, versionsStatus: 404, wantErr: true},
		{name: "confirmation omits result", entryBody: ambiguous, versionsBody: `{"success":true}`, wantErr: true},
		{name: "confirmation returns null", entryBody: ambiguous, versionsBody: `{"success":true,"result":null}`, wantErr: true},
		{name: "confirmation returns the wrong schema", entryBody: ambiguous, versionsBody: `{"success":true,"result":{}}`, wantErr: true},
		{name: "empty confirmation indicates another page", entryBody: ambiguous, versionsBody: `{"success":true,"result":[],"result_info":{"cursors":{"after":"next-page"}}}`, wantErr: true},
		{name: "confirmation returns an invalid ruleset ID", entryBody: ambiguous, versionsBody: strings.Replace(found, natCFTestHead, "not-an-id", 1), wantErr: true},
		{name: "confirmation returns a different phase", entryBody: ambiguous, versionsBody: strings.Replace(found, natCFTransformPhase, natCFConfigPhase, 1), wantErr: true},
		{name: "confirmation returns a managed ruleset", entryBody: ambiguous, versionsBody: strings.Replace(found, `"zone"`, `"managed"`, 1), wantErr: true},
		{name: "detail returns a different ID", entryBody: ambiguous, versionsBody: found, detailBody: strings.Replace(detail, natCFTestHead, natCFTestSSL, 1), wantErr: true},
		{name: "detail returns a different phase", entryBody: ambiguous, versionsBody: found, detailBody: strings.Replace(detail, natCFTransformPhase, natCFConfigPhase, 1), wantErr: true},
		{name: "detail returns a managed ruleset", entryBody: ambiguous, versionsBody: found, detailBody: strings.Replace(detail, `"zone"`, `"managed"`, 1), wantErr: true},
		{name: "detail omits rules", entryBody: ambiguous, versionsBody: found, detailBody: `{"success":true,"result":` + record + `}`, wantErr: true},
		{name: "detail returns null rules", entryBody: ambiguous, versionsBody: found, detailBody: strings.Replace(detail, `[`+rule+`]`, `null`, 1), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads []string
			mockCF(t, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatalf("ruleset reads must never modify Cloudflare: %s", r.Method)
				}
				path := r.URL.Path
				reads = append(reads, path)
				switch {
				case path == entrypoint:
					status := tc.entryStatus
					if status == 0 {
						status = http.StatusNotFound
					}
					return cfResponse(status, tc.entryBody), nil
				case path == versions && tc.versionsBody != "":
					status := tc.versionsStatus
					if status == 0 {
						status = http.StatusOK
					}
					return cfResponse(status, tc.versionsBody), nil
				case path == ruleset && tc.detailBody != "":
					return cfResponse(http.StatusOK, tc.detailBody), nil
				default:
					t.Fatalf("unexpected GET %s", path)
					return nil, nil
				}
			})
			plan := &natCFPlan{ZoneID: natCFTestZone, Host: natCFTestHost}
			rs, err := plan.readRuleset(&CF{Token: sensitive}, natCFTransformPhase)
			if tc.wantErr {
				if rs != nil || err == nil || strings.Contains(err.Error(), sensitive) {
					t.Fatalf("uncertain phase state must fail with a redacted error: result=%v, error=%t", rs != nil, err != nil)
				}
			} else {
				if err != nil || rs == nil || rs.ID != tc.wantID {
					t.Fatalf("wrong phase state: %v", err)
				}
				if tc.wantID != "" && (len(rs.Rules) != 1 || rs.Rules[0].ID != natCFTestOtherRule) {
					t.Fatal("reading an existing phase lost its unrelated rule")
				}
			}
			wantReads := []string{entrypoint}
			if tc.versionsBody != "" {
				wantReads = append(wantReads, versions)
			}
			if tc.detailBody != "" {
				wantReads = append(wantReads, ruleset)
			}
			if !reflect.DeepEqual(reads, wantReads) {
				t.Fatalf("unexpected ruleset confirmation sequence: %v", reads)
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
