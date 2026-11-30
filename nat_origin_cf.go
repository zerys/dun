package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
)

const (
	natCFConfigPhase    = "http_config_settings"
	natCFTransformPhase = "http_request_late_transform"
	natCFRootPermission = "Zone · SSL and Certificates · Edit"
)

var (
	natCFID       = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
	natCFHostExpr = regexp.MustCompile(`^http\.host\s+eq\s+"([a-zA-Z0-9.-]+)"(\s+and\s+ssl)?$`)
)

type natCFRule struct {
	ID          string                     `json:"id,omitempty"`
	Ref         string                     `json:"ref,omitempty"`
	Description string                     `json:"description,omitempty"`
	Expression  string                     `json:"expression"`
	Action      string                     `json:"action"`
	Params      map[string]json.RawMessage `json:"action_parameters,omitempty"`
	Enabled     *bool                      `json:"enabled,omitempty"`
	Logging     json.RawMessage            `json:"logging,omitempty"`
}

func (r *natCFRule) active() bool { return r != nil && (r.Enabled == nil || *r.Enabled) }

type natCFRulesetIdentity struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Phase string `json:"phase"`
}

type natCFRuleset struct {
	ID    string       `json:"id"`
	Kind  string       `json:"kind,omitempty"`
	Phase string       `json:"phase,omitempty"`
	Rules []*natCFRule `json:"rules"`
}

// The header snapshot may contain a credential. Store this plan with mode 0600.
type natCFPlan struct {
	ZoneID string     `json:"zone_id"`
	Host   string     `json:"host"`
	SSL    *natCFRule `json:"ssl,omitempty"`
	Header *natCFRule `json:"header,omitempty"`

	missingConfig, missingTransform bool
}

func (p *natCFPlan) HasActiveHeader() bool { return p.Header.active() }

func natCFPreflight(c *CF, st *State) (*natCFPlan, error) {
	if c == nil || !c.valid() {
		return nil, errors.New("无法读取 dun 保存的 Cloudflare 凭据")
	}
	if st == nil || st.Zone == nil || st.WS == nil || !natCFID.MatchString(st.Zone.ID) || !validNATOriginHostname(st.WS.Host) {
		return nil, errors.New("状态文件缺少有效的 Cloudflare 区域或 WS 主机名")
	}
	p := &natCFPlan{ZoneID: st.Zone.ID, Host: strings.ToLower(st.WS.Host)}
	var zone cfZone
	if err := c.do(http.MethodGet, p.zonePath(), nil, &zone); err != nil {
		return nil, natCFError(err, "读取目标区域", "Zone · Zone · Read，且区域资源包含当前 WS 区域")
	}
	zoneHost := strings.ToLower(zone.Name)
	if !strings.EqualFold(zone.ID, p.ZoneID) || !strings.EqualFold(zone.Name, st.Zone.Name) || p.Host != zoneHost && !strings.HasSuffix(p.Host, "."+zoneHost) {
		return nil, errors.New("Cloudflare 返回的区域与当前 WS 主机配置不匹配")
	}
	if err := c.do(http.MethodGet, "/certificates?zone_id="+url.QueryEscape(p.ZoneID), nil, nil); err != nil {
		return nil, natCFError(err, "读取 Origin CA 证书", natCFRootPermission)
	}
	config, err := p.readRuleset(c, natCFConfigPhase)
	if err != nil {
		return nil, err
	}
	p.missingConfig = config.ID == ""
	if p.SSL, err = p.sslRule(config); err != nil {
		return nil, err
	}
	if err := p.checkSSLPrecedence(config, p.SSL); err != nil {
		return nil, err
	}
	transform, err := p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return nil, err
	}
	p.missingTransform = transform.ID == ""
	p.Header, err = p.headerRule(transform)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func natCFIssueCertificate(c *CF, host, csr string) (certPEM, certificateID string, err error) {
	if !validNATOriginHostname(host) || csr == "" {
		return "", "", errors.New("Origin CA 证书签发需要有效的 WS 主机名和 CSR")
	}
	var result struct {
		ID          string `json:"id"`
		Certificate string `json:"certificate"`
	}
	body := map[string]any{
		"hostnames":          []string{host},
		"request_type":       "origin-ecc",
		"requested_validity": 365,
		"csr":                csr,
	}
	if err := c.do(http.MethodPost, "/certificates", body, &result); err != nil {
		return "", "", natCFError(err, "签发 Origin CA 证书", natCFRootPermission)
	}
	if result.ID == "" || result.Certificate == "" {
		return "", result.ID, errors.New("Cloudflare 未返回完整的 Origin CA 证书")
	}
	return result.Certificate, result.ID, nil
}

func natCFRevokeCertificate(c *CF, id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/?#%") {
		return errors.New("Origin CA 证书 ID 无效")
	}
	err := c.do(http.MethodDelete, "/certificates/"+url.PathEscape(id), nil, nil)
	if detail, ok := natCFNotFound(err); ok && detail.Code != 0 {
		switch natCFDetailMessage(detail) {
		case "certificate not found", "could not find the certificate", "could not find certificate":
			return nil
		}
	}
	return natCFError(err, "撤销本次签发的 Origin CA 证书", natCFRootPermission)
}

func (p *natCFPlan) zonePath() string { return "/zones/" + url.PathEscape(p.ZoneID) }

func (p *natCFPlan) ruleRef(kind string) string {
	hostHash := sha256.Sum256([]byte(p.Host))
	return fmt.Sprintf("dun-nat-origin-%s-%x", kind, hostHash[:8])
}

func natCFRulePermission(phase string) string {
	if phase == natCFConfigPhase {
		return "Zone · Config Rules · Edit"
	}
	return "Zone · Transform Rules · Edit"
}

func (p *natCFPlan) readRuleset(c *CF, phase string) (*natCFRuleset, error) {
	var rs natCFRuleset
	entrypoint := p.zonePath() + "/rulesets/phases/" + phase + "/entrypoint"
	err := c.do(http.MethodGet, entrypoint, nil, &rs)
	if natCFMissingRuleset(err, phase) {
		return &rs, nil
	}
	if natCFCanCheckRulesetVersions(err) {
		return p.readRulesetFromVersions(c, phase, entrypoint, err)
	}
	if err != nil {
		return nil, natCFError(err, "读取规则集 "+phase, natCFRulePermission(phase))
	}
	if err := rs.validate(); err != nil {
		return nil, err
	}
	return &rs, nil
}

func (rs *natCFRuleset) validate() error {
	if !natCFID.MatchString(rs.ID) {
		return errors.New("Cloudflare 返回的规则集缺少有效 ID")
	}
	for _, rule := range rs.Rules {
		if rule == nil || !natCFID.MatchString(rule.ID) {
			return errors.New("Cloudflare 返回的规则缺少有效 ID")
		}
	}
	return nil
}

func (p *natCFPlan) readRulesetFromVersions(c *CF, phase, entrypoint string, entrypointErr error) (*natCFRuleset, error) {
	// The phase-specific versions endpoint explicitly returns [] when no entry point exists.
	// https://developers.cloudflare.com/ruleset-engine/rulesets-api/view/#list-all-versions-of-a-ruleset
	var versions []natCFRulesetIdentity
	var resultInfo json.RawMessage
	permission := natCFRulePermission(phase)
	op := "查询目标阶段规则集版本 " + phase
	if err := c.doWithResultInfo(http.MethodGet, entrypoint+"/versions", nil, &versions, &resultInfo); err != nil {
		return nil, errors.Join(natCFError(entrypointErr, "读取规则集 "+phase, permission), natCFError(err, op, permission))
	}
	if versions == nil {
		return nil, fmt.Errorf("%s未返回有效的版本列表，无法确认规则集是否存在", op)
	}
	if len(versions) == 0 {
		var page struct {
			Cursors struct {
				Before string `json:"before"`
				After  string `json:"after"`
			} `json:"cursors"`
			Count int `json:"count"`
			Total int `json:"total_count"`
			Pages int `json:"total_pages"`
			Page  int `json:"page"`
		}
		if (len(resultInfo) != 0 && json.Unmarshal(resultInfo, &page) != nil) || page.Cursors.Before != "" || page.Cursors.After != "" || page.Count != 0 || page.Total != 0 || page.Pages < 0 || page.Pages > 1 || page.Page < 0 || page.Page > 1 {
			return nil, fmt.Errorf("%s返回的空列表包含不完整的分页信息，无法确认规则集是否存在", op)
		}
		return &natCFRuleset{}, nil
	}
	id := versions[0].ID
	for _, version := range versions {
		if version.ID != id || !natCFID.MatchString(version.ID) || version.Kind != "zone" || version.Phase != phase {
			return nil, fmt.Errorf("%s与目标区域和阶段不匹配，无法安全确认规则集", op)
		}
	}
	var rs natCFRuleset
	if err := c.do(http.MethodGet, p.zonePath()+"/rulesets/"+id, nil, &rs); err != nil {
		return nil, natCFError(err, "按 ID 读取已存在的规则集 "+phase, permission)
	}
	if rs.ID != id || rs.Kind != "zone" || rs.Phase != phase || rs.Rules == nil {
		return nil, fmt.Errorf("按 ID 读取的规则集与目标阶段不匹配或缺少完整规则列表 (%s)", phase)
	}
	if err := rs.validate(); err != nil {
		return nil, err
	}
	return &rs, nil
}

func natCFCanCheckRulesetVersions(err error) bool {
	var e *cfAPIError
	if !errors.As(err, &e) || e.status != http.StatusNotFound {
		return false
	}
	hasRulesetCode := false
	var eligible func([]cfErr) bool
	eligible = func(details []cfErr) bool {
		for _, detail := range details {
			if detail.Code != 0 && detail.Code != 10003 {
				return false
			}
			switch natCFDetailMessage(detail) {
			case "authentication error", "authorization error", "permission denied", "access denied", "forbidden", "not authorized", "not permitted", "invalid access token", "invalid zone identifier", "unknown zone", "zone not found":
				return false
			}
			hasRulesetCode = hasRulesetCode || detail.Code == 10003
			if !eligible(detail.Chain) {
				return false
			}
		}
		return true
	}
	return eligible(e.details) && hasRulesetCode
}

func natCFMissingRuleset(err error, phase string) bool {
	detail, ok := natCFNotFound(err)
	if !ok || detail.Code != 0 && detail.Code != 10003 {
		return false
	}
	switch natCFDetailMessage(detail) {
	case "could not find the ruleset", "could not find the entrypoint ruleset", "could not find the entry point ruleset", "could not find an entry point ruleset", "ruleset not found", "entry point ruleset not found", "could not find a ruleset with phase " + phase, "could not find entrypoint ruleset for phase " + phase:
		return true
	}
	return false
}

func natCFNotFound(err error) (cfErr, bool) {
	var e *cfAPIError
	if !errors.As(err, &e) || e.status != http.StatusNotFound || len(e.details) != 1 || len(e.details[0].Chain) != 0 {
		return cfErr{}, false
	}
	return e.details[0], true
}

func natCFDetailMessage(d cfErr) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d.Message)), ".")
}

func natCFError(err error, op, permission string) error {
	if err == nil {
		return nil
	}
	var apiErr *cfAPIError
	var decodeErr *cfHTTPDecodeError
	if errors.As(err, &decodeErr) {
		return fmt.Errorf("%s失败（HTTP %d），Cloudflare 返回的内容不是有效 API 响应", op, decodeErr.status)
	}
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("%s失败，无法连接 Cloudflare 或解析其 API 响应", op)
	}
	var codes, knownReasons []string
	var redacted bool
	var collectCodes func([]cfErr)
	collectCodes = func(details []cfErr) {
		for _, detail := range details {
			if detail.Code != 0 {
				codes = append(codes, fmt.Sprint(detail.Code))
			}
			// Never display a response field that could echo a posted request header or credential.
			switch message := natCFDetailMessage(detail); message {
			case "authentication error", "authorization error", "permission denied", "access denied", "forbidden", "not authorized", "not permitted", "invalid access token", "invalid request headers", "invalid zone identifier", "unknown zone", "resource not found", "certificate not found", "could not find the ruleset", "could not find the entry point ruleset", "ruleset not found":
				knownReasons = append(knownReasons, message)
			case "":
			default:
				redacted = true
			}
			collectCodes(detail.Chain)
		}
	}
	collectCodes(apiErr.details)
	status := fmt.Sprintf("HTTP %d", apiErr.status)
	if len(codes) > 0 {
		status += "，Cloudflare 错误码 " + strings.Join(codes, "/")
	} else {
		status += "，Cloudflare 未返回可用错误码"
	}
	if len(knownReasons) > 0 {
		status += "，已识别原因 " + strings.Join(knownReasons, " / ")
	}
	if redacted {
		status += "，其他错误文本已隐藏以保护凭据"
	}
	switch apiErr.status {
	case http.StatusUnauthorized:
		return fmt.Errorf("%s失败（%s），请检查保存的 Cloudflare 凭据是否有效", op, status)
	case http.StatusForbidden:
		return fmt.Errorf("%s被拒绝（%s），请检查 %s 和 Token 的目标区域授权范围", op, status, permission)
	case http.StatusNotFound:
		return fmt.Errorf("%s失败（%s），无法确认是资源不存在还是目标区域不可见", op, status)
	default:
		return fmt.Errorf("%s失败（%s），请检查 %s 和对应资源配置", op, status, permission)
	}
}

func natCFHostScope(expression string) (host string, https bool) {
	expression = strings.TrimSpace(expression)
	for strings.HasPrefix(expression, "(") && strings.HasSuffix(expression, ")") {
		expression = strings.TrimSpace(expression[1 : len(expression)-1])
	}
	match := natCFHostExpr.FindStringSubmatch(expression)
	if match == nil {
		return "", false
	}
	return strings.ToLower(match[1]), match[2] != ""
}

func (p *natCFPlan) sslRule(rs *natCFRuleset) (*natCFRule, error) {
	var found *natCFRule
	ref := p.ruleRef("ssl")
	for _, rule := range rs.Rules {
		if rule.Ref != ref && rule.Description != rulePrefix+p.Host && (p.SSL == nil || p.SSL.ID != rule.ID) {
			continue
		}
		host, https := natCFHostScope(rule.Expression)
		if found != nil || host != p.Host || https || rule.Action != "set_config" {
			return nil, errors.New("无法唯一识别当前 WS 主机的 dun SSL 规则")
		}
		found = rule
	}
	return found, nil
}

func (p *natCFPlan) checkSSLPrecedence(rs *natCFRuleset, target *natCFRule) error {
	if target == nil {
		return nil // A new rule is appended to the zone phase's evaluation order.
	}
	afterTarget := false
	for _, rule := range rs.Rules {
		if rule.ID == target.ID {
			afterTarget = true
			continue
		}
		if !afterTarget || !rule.active() || rule.Params["ssl"] == nil {
			continue
		}
		host, _ := natCFHostScope(rule.Expression)
		if host == "" || host == p.Host {
			return errors.New("后续 Configuration Rule 可能覆盖目标主机的 SSL 模式，请确认其规则作用域或顺序")
		}
	}
	return nil
}

type natCFHeaderValue struct {
	Operation string `json:"operation"`
	Value     string `json:"value,omitempty"`
}

func (p *natCFPlan) headerRule(rs *natCFRuleset) (*natCFRule, error) {
	var found *natCFRule
	ref := p.ruleRef("header")
	for _, rule := range rs.Rules {
		var headers map[string]natCFHeaderValue
		if rule.Params["headers"] != nil && json.Unmarshal(rule.Params["headers"], &headers) != nil {
			return nil, errors.New("Cloudflare 请求头规则的格式无法识别")
		}
		var originAuthOperation string
		for name, header := range headers {
			if strings.EqualFold(name, originAuthHeader) {
				originAuthOperation = header.Operation
			}
		}
		setsOriginAuth := originAuthOperation != "" && originAuthOperation != "remove"
		host, _ := natCFHostScope(rule.Expression)
		managed := rule.Ref == ref || p.Header != nil && p.Header.ID == rule.ID
		switch {
		case managed || host == p.Host && setsOriginAuth && len(headers) == 1:
			if found != nil || host != p.Host || originAuthOperation != "set" || len(headers) != 1 || len(rule.Params) != 1 || rule.Action != "rewrite" {
				return nil, errors.New("无法唯一识别当前 WS 主机的回源认证请求头规则")
			}
			found = rule
		case rule.active() && setsOriginAuth && (host == "" || host == p.Host):
			return nil, errors.New("另一条请求头规则可能向目标主机发送回源认证头，请先核对该规则的作用域")
		}
	}
	return found, nil
}

func (p *natCFPlan) checkHeaderPrecedence(rs *natCFRuleset, target *natCFRule) error {
	if target == nil {
		return nil // A new rule is appended after any existing removals.
	}
	afterTarget := false
	for _, rule := range rs.Rules {
		if rule.ID == target.ID {
			afterTarget = true
			continue
		}
		host, _ := natCFHostScope(rule.Expression)
		if !afterTarget || !rule.active() || (host != "" && host != p.Host) || rule.Params["headers"] == nil {
			continue
		}
		var headers map[string]natCFHeaderValue
		if json.Unmarshal(rule.Params["headers"], &headers) != nil {
			return errors.New("Cloudflare 请求头规则的格式无法识别")
		}
		for name, header := range headers {
			if strings.EqualFold(name, originAuthHeader) && header.Operation == "remove" {
				return errors.New("后续请求头规则可能移除当前 WS 主机的回源认证头")
			}
		}
	}
	return nil
}

func (p *natCFPlan) writeRule(c *CF, phase string, rs *natCFRuleset, current *natCFRule, desired *natCFRule) error {
	if reflect.DeepEqual(current, desired) {
		return nil
	}
	path := p.zonePath() + "/rulesets"
	var method string
	var body any
	if desired != nil {
		copy := *desired
		copy.ID = ""
		body = copy
	}
	switch {
	case current != nil && desired == nil:
		method, path = http.MethodDelete, path+"/"+rs.ID+"/rules/"+current.ID
	case current != nil:
		method, path = http.MethodPatch, path+"/"+rs.ID+"/rules/"+current.ID
	case rs.ID != "":
		method, path = http.MethodPost, path+"/"+rs.ID+"/rules"
	default:
		method = http.MethodPost
		body = map[string]any{"name": "dun " + phase, "kind": "zone", "phase": phase, "rules": []any{body}}
	}
	return natCFError(c.do(method, path, body, nil), "修改目标 WS 主机的 "+phase+" 规则", natCFRulePermission(phase))
}

func (p *natCFPlan) SetStrict(c *CF) error {
	rs, err := p.readRuleset(c, natCFConfigPhase)
	if err != nil {
		return err
	}
	current, err := p.sslRule(rs)
	if err != nil {
		return err
	}
	if err := p.checkSSLPrecedence(rs, current); err != nil {
		return err
	}
	if current.active() && string(current.Params["ssl"]) == `"strict"` {
		return nil
	}
	if current != nil && !current.active() {
		for name := range current.Params {
			if name != "ssl" {
				return errors.New("dun 管理的 SSL 规则已停用且包含其他设置，无法只启用回源 SSL")
			}
		}
	}
	desired := natCFRule{
		Ref: p.ruleRef("ssl"), Description: rulePrefix + p.Host,
		Expression: fmt.Sprintf(`(http.host eq %q)`, p.Host), Action: "set_config",
	}
	if current != nil {
		desired = *current
	}
	desired.Enabled = new(true)
	params := make(map[string]json.RawMessage, len(desired.Params)+1)
	for name, param := range desired.Params {
		params[name] = param
	}
	params["ssl"] = json.RawMessage(`"strict"`)
	desired.Params = params
	return p.writeRule(c, natCFConfigPhase, rs, current, &desired)
}

func (p *natCFPlan) CheckStrict(c *CF) error {
	rs, err := p.readRuleset(c, natCFConfigPhase)
	if err != nil {
		return err
	}
	current, err := p.sslRule(rs)
	if err != nil {
		return err
	}
	if !current.active() || string(current.Params["ssl"]) != `"strict"` {
		return errors.New("目标 WS 主机的 Full (strict) 规则尚未生效")
	}
	return p.checkSSLPrecedence(rs, current)
}

func (p *natCFPlan) SetHeader(c *CF, token string) error {
	if !validNATOriginToken(token) {
		return errors.New("回源认证密钥格式不正确")
	}
	if err := p.CheckStrict(c); err != nil {
		return err
	}
	rs, err := p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return err
	}
	current, err := p.headerRule(rs)
	if err != nil {
		return err
	}
	if err := p.checkHeaderPrecedence(rs, current); err != nil {
		return err
	}
	if p.matchesHeader(current, token) {
		return nil
	}
	desired := natCFRule{
		Ref: p.ruleRef("header"), Description: "dun NAT WS origin authentication " + p.Host,
		Expression: fmt.Sprintf(`(http.host eq %q and ssl)`, p.Host), Action: "rewrite", Enabled: new(true),
	}
	if current != nil {
		desired.Ref, desired.Description, desired.Logging = current.Ref, current.Description, current.Logging
	}
	headers, err := json.Marshal(map[string]natCFHeaderValue{strings.ToLower(originAuthHeader): {Operation: "set", Value: token}})
	if err != nil {
		return errors.New("无法生成 Cloudflare 回源认证规则")
	}
	desired.Params = map[string]json.RawMessage{"headers": headers}
	return p.writeRule(c, natCFTransformPhase, rs, current, &desired)
}

func (p *natCFPlan) matchesHeader(rule *natCFRule, token string) bool {
	if !rule.active() {
		return false
	}
	host, https := natCFHostScope(rule.Expression)
	var headers map[string]natCFHeaderValue
	if host != p.Host || !https || json.Unmarshal(rule.Params["headers"], &headers) != nil || len(headers) != 1 {
		return false
	}
	for name, header := range headers {
		return strings.EqualFold(name, originAuthHeader) && header.Operation == "set" && header.Value == token
	}
	return false
}

func (p *natCFPlan) CheckHeader(c *CF, token string) error {
	rs, err := p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return err
	}
	current, err := p.headerRule(rs)
	if err != nil {
		return err
	}
	if !p.matchesHeader(current, token) {
		return errors.New("目标 WS 主机的认证请求头规则尚未启用、作用域不正确或密钥不同")
	}
	return p.checkHeaderPrecedence(rs, current)
}

func (p *natCFPlan) DisableHeader(c *CF) error {
	rs, err := p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return err
	}
	current, err := p.headerRule(rs)
	if err != nil || !current.active() {
		return err
	}
	desired := *current
	desired.Enabled = new(false)
	if err := p.writeRule(c, natCFTransformPhase, rs, current, &desired); err != nil {
		return err
	}
	rs, err = p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return err
	}
	current, err = p.headerRule(rs)
	if err == nil && current.active() {
		return errors.New("Cloudflare 认证请求头规则仍在启用")
	}
	return err
}

func (p *natCFPlan) RestoreSSL(c *CF) error {
	transform, err := p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return err
	}
	header, err := p.headerRule(transform)
	if err != nil {
		return err
	}
	if header.active() {
		return errors.New("恢复 SSL 规则前必须停用回源认证请求头")
	}
	rs, err := p.readRuleset(c, natCFConfigPhase)
	if err != nil {
		return err
	}
	current, err := p.sslRule(rs)
	if err != nil {
		return err
	}
	if err := natCFCheckRollbackRule(current, p.SSL, p.ruleRef("ssl")); err != nil {
		return err
	}
	return p.writeRule(c, natCFConfigPhase, rs, current, p.SSL)
}

func (p *natCFPlan) RestoreHeader(c *CF) error {
	if p.Header.active() {
		_, https := natCFHostScope(p.Header.Expression)
		if !https {
			return errors.New("备份的回源认证请求头可能使用明文，无法自动重新启用")
		}
		if err := p.CheckStrict(c); err != nil {
			return err
		}
	}
	rs, err := p.readRuleset(c, natCFTransformPhase)
	if err != nil {
		return err
	}
	current, err := p.headerRule(rs)
	if err != nil {
		return err
	}
	if err := natCFCheckRollbackRule(current, p.Header, p.ruleRef("header")); err != nil {
		return err
	}
	return p.writeRule(c, natCFTransformPhase, rs, current, p.Header)
}

func natCFCheckRollbackRule(current, original *natCFRule, ref string) error {
	if original != nil && (current == nil || current.ID != original.ID) || original == nil && current != nil && current.Ref != ref {
		return errors.New("Cloudflare 目标规则已被其他操作替换，无法自动恢复")
	}
	return nil
}
