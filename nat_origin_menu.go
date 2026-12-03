package main

import (
	"errors"
	"fmt"
	"os"
	"time"
)

type natOriginMenuUI struct {
	read       func(*State) natOriginMenuStatus
	checkSetup func(*State) error
	command    func([]string) error
	last       natOriginMenuHealth
}

type natOriginMenuHealth struct {
	checkedAt time.Time
	local     natOriginMenuStatus
	result    string
	strict    bool
	stale     bool
}

func newNATOriginMenuUI() *natOriginMenuUI {
	return &natOriginMenuUI{
		read: func(st *State) natOriginMenuStatus {
			return readNATOriginMenuStatus(st, defaultNATOriginLocalPaths())
		},
		checkSetup: func(st *State) error {
			if !serviceManagerReady() {
				return errors.New("NAT 回源自动化需要运行中的 systemd 或 OpenRC")
			}
			if !hasNATOriginWS(st) {
				return errors.New("未找到完整的 CF WS 配置，请先安装 CF WS")
			}
			if cfLoad() == nil {
				return errors.New("无法读取已保存的 Cloudflare 凭据")
			}
			return nil
		},
		command: natOriginCommand,
	}
}

func natOriginMenuBadge(label string) string {
	switch label {
	case natOriginMenuEnabled:
		return "\033[32m[" + label + "]\033[0m"
	case natOriginMenuAbnormal:
		return "\033[33m[" + label + "]\033[0m"
	default:
		return "[" + label + "]"
	}
}

func (m *natOriginMenuUI) run(st *State) {
	for {
		local := m.read(st)
		hr()
		fmt.Fprintln(os.Stderr, "Cloudflare NAT 回源管理")
		m.showStatus(local)
		switch choose([]string{
			"启用 NAT 回源兼容模式", "查看状态及健康检查", "轮换回源认证密钥", "停用 NAT 回源并恢复配置", "返回主菜单",
		}, 5) {
		case 0:
			m.setup(st, local)
		case 1:
			m.checkHealth(local)
		case 2:
			if confirm("轮换期间 WS 可能短暂中断，确定更换回源认证密钥？", false) {
				m.change("rotate")
			}
		case 3:
			if confirm("确定停用并恢复原回源配置？原有 NAT 520 可能再次出现", false) {
				m.change("disable")
			}
		case -1, 4:
			return
		}
	}
}

func (m *natOriginMenuUI) showStatus(local natOriginMenuStatus) {
	host, gateway := local.Host, "未配置"
	if host == "" {
		host = "未配置"
	}
	if local.Gateway.IsValid() {
		gateway = local.Gateway.String()
	}
	certificate := local.Certificate
	if !local.ExpiresAt.IsZero() {
		certificate += "，到期 " + local.ExpiresAt.Local().Format("2006-01-02 15:04 MST")
	}
	ssl := "待健康检查核验"
	if local.Label == natOriginMenuEnabled {
		ssl = "要求 Full (strict)，待健康检查核验"
	}
	if m.last.strict && !m.last.stale && local == m.last.local {
		ssl = "Full (strict)（上次健康检查已核验）"
	}
	health := "本次菜单会话尚未检查"
	if !m.last.checkedAt.IsZero() {
		health = m.last.checkedAt.Local().Format("2006-01-02 15:04:05") + " " + m.last.result
		if m.last.stale {
			health += "（配置操作后待复查）"
		} else if local != m.last.local {
			health += "（本地配置已变化）"
		}
	}
	fmt.Fprintf(os.Stderr, "  本地配置 %s\n  WS 域名 %s\n  NAT 网关 %s\n  回源 SSL %s\n  TLS 证书 %s\n  最近一次健康检查 %s\n",
		natOriginMenuBadge(local.Label), host, gateway, ssl, certificate, health)
	if local.Problem != "" {
		warn("%s", local.Problem)
	}
}

func (m *natOriginMenuUI) setup(st *State, local natOriginMenuStatus) {
	if err := m.checkSetup(st); err != nil {
		warn("%v", err)
		return
	}
	switch local.Label {
	case natOriginMenuEnabled:
		info("NAT 回源已启用，可选择健康检查或轮换密钥")
		return
	case natOriginMenuAbnormal:
		warn("当前配置异常，请先根据本地提示或健康检查处理")
		return
	}
	info("从容器外请求 WS 域名，在容器内用 ss -tan '( sport = :%d )' 观察实际 TCP 对端", st.WS.Port)
	info("请填写实际观测到的对端 IP。默认路由网关仅供比对。")
	for {
		observed := ask("实际 TCP 对端 IP（0 返回）", "0")
		if observed == "0" {
			return
		}
		gateway, err := parseNATOriginGateway(observed)
		if err != nil {
			warn("请输入有效的单个 IP 地址，或输入 0 返回")
			continue
		}
		if confirm("切换期间 WS 可能短暂中断，确定启用？", false) {
			m.change("setup", "--gateway", gateway.String())
		}
		return
	}
}

func (m *natOriginMenuUI) checkHealth(local natOriginMenuStatus) {
	err := m.command([]string{"status"})
	last := natOriginMenuHealth{checkedAt: time.Now(), local: local}
	switch {
	case err != nil:
		last.result = "未通过"
		warn("%v", err)
	case local.Managed && local.Label == natOriginMenuEnabled:
		last.result = "通过（TLS、Cloudflare 规则、WebSocket 101）"
		last.strict = true
	default:
		last.result = "Cloudflare 预检通过，未执行 WebSocket 握手检查"
	}
	m.last = last
}

func (m *natOriginMenuUI) change(args ...string) {
	m.last.stale = true
	if err := m.command(args); err != nil {
		warn("%v", err)
	}
}
