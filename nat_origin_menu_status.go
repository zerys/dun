package main

import (
	"crypto/x509"
	"encoding/pem"
	"net/netip"
	"time"
)

const (
	natOriginMenuDisabled = "未启用"
	natOriginMenuEnabled  = "已启用"
	natOriginMenuAbnormal = "配置异常"
)

type natOriginMenuStatus struct {
	Label, Host, Certificate, Problem string
	Gateway                           netip.Addr
	ExpiresAt                         time.Time
	Managed                           bool
}

func readNATOriginMenuStatus(st *State, paths natOriginLocalPaths) natOriginMenuStatus {
	return readNATOriginMenuStatusWithInspector(st, paths, inspectNATOriginLocal)
}

func readNATOriginMenuStatusWithInspector(st *State, paths natOriginLocalPaths, inspect func(natOriginLocalPaths, *natOriginLocalSnapshot, string) (*natOriginExisting, error)) natOriginMenuStatus {
	status := natOriginMenuStatus{Label: natOriginMenuDisabled, Certificate: "未配置"}
	if st != nil && st.WS != nil && validNATOriginHostname(st.WS.Host) {
		status.Host = st.WS.Host
	}
	abnormal := func(problem string) natOriginMenuStatus {
		status.Label, status.Problem = natOriginMenuAbnormal, problem
		return status
	}
	journal, journalErr := readNATOriginJournal(paths.Backup)
	status.Managed = journal != nil
	snapshot, err := captureNATOriginLocal(paths)
	if err != nil {
		status.Certificate = "无法检查"
		return abnormal(err.Error())
	}
	status.Certificate, status.ExpiresAt = natOriginMenuCertificate(snapshot.Cert, time.Now())
	fields, err := parseNATOriginEnvironment(snapshot.Environment.Data)
	if err != nil {
		return abnormal(err.Error())
	}
	status.Gateway, _ = parseNATOriginGateway(fields["DUN_NAT_GATEWAY"])
	if journalErr != nil {
		return abnormal(journalErr.Error())
	}
	if (journal != nil || len(fields) > 0) && !hasNATOriginWS(st) {
		return abnormal("未找到完整的 CF WS 配置")
	}
	if journal != nil && (journal.Host != status.Host || journal.Zone != st.Zone.ID) {
		return abnormal("当前 WS 主机或区域与 NAT 回源备份不匹配")
	}
	if journal != nil && !journal.matchesManager(paths.Manager) {
		return abnormal("当前服务管理器与 NAT 回源备份不匹配")
	}

	existing, err := inspect(paths, snapshot, status.Host)
	if err != nil {
		return abnormal(err.Error())
	}
	if existing != nil && existing.TLS != nil {
		status.Certificate = "本地验证通过"
	}
	if journal != nil && (!journal.Active || journal.Rotation != nil) {
		return abnormal("检测到未完成的 NAT 回源配置或密钥轮换")
	}
	if existing == nil || existing.Token == "" {
		if journal != nil {
			return abnormal("自动配置备份存在，但本地 NAT 回源设置不完整")
		}
		return status
	}
	if !natOriginServiceConfigured(paths, snapshot.DropIn) {
		if paths.Manager == "openrc" {
			return abnormal("缺少 NAT 回源的 OpenRC 配置")
		}
		return abnormal("缺少 NAT 回源的 systemd 配置")
	}
	status.Label, status.Gateway = natOriginMenuEnabled, existing.Gateway
	return status
}

func natOriginMenuCertificate(file natOriginLocalFile, now time.Time) (string, time.Time) {
	if !file.Present {
		return "未配置", time.Time{}
	}
	for data := file.Data; len(data) > 0; {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		data = rest
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			break
		}
		switch {
		case now.Before(cert.NotBefore):
			return "尚未生效", cert.NotAfter
		case now.After(cert.NotAfter):
			return "已过期", cert.NotAfter
		default:
			return "本地校验未完成", cert.NotAfter
		}
	}
	return "格式无效", time.Time{}
}
