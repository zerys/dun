package main

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"runtime"
	"strings"
	"time"
)

func sbArch() string {
	switch runtime.GOARCH {
	case "arm":
		return "armv7"
	default:
		return runtime.GOARCH
	}
}

// 跟 releases/latest 的跳转拿版本号，不走 API，免得被限流
func ghLatest(repo string) string {
	c := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get("https://github.com/" + repo + "/releases/latest")
	if err != nil {
		return ""
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if i := strings.LastIndex(loc, "/tag/"); i >= 0 {
		return strings.TrimPrefix(loc[i+5:], "v")
	}
	return ""
}

func sbVersion() string {
	out, err := runOut(sbBin, "version")
	if err != nil {
		return ""
	}
	f := strings.Fields(strings.SplitN(out, "\n", 2)[0])
	if len(f) >= 3 {
		return f[2]
	}
	return ""
}

func sbInstall(ver string) {
	if ver == "" {
		ver = ghLatest("SagerNet/sing-box")
	}
	if ver == "" {
		die("拿不到 sing-box 最新版本号，检查能不能访问 GitHub")
	}
	// 一律用 musl 静态包：不带后缀的那版要 glibc 的加载器，Alpine 上跑不起来；官方 deb、rpm、apk 装的也是这一版
	u := fmt.Sprintf("https://github.com/SagerNet/sing-box/releases/download/v%s/sing-box-%s-linux-%s-musl.tar.gz", ver, ver, sbArch())
	info("下载 sing-box %s (%s)", ver, sbArch())
	c := &http.Client{Timeout: 5 * time.Minute}
	resp, err := c.Get(u)
	if err != nil || resp.StatusCode != 200 {
		die("sing-box 下载失败: %s", u)
	}
	defer resp.Body.Close()
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		die("sing-box 包解不开: %v", err)
	}
	tr := tar.NewReader(gz)
	os.MkdirAll(path.Dir(sbBin), 0755)
	for {
		h, err := tr.Next()
		if err != nil {
			die("包里没找到 sing-box")
		}
		if path.Base(h.Name) != "sing-box" || h.Typeflag != tar.TypeReg {
			continue
		}
		f, err := os.OpenFile(sbBin+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		if err != nil {
			die("%v", err)
		}
		_, err = io.Copy(f, tr)
		f.Close()
		if err != nil {
			die("sing-box 下载不完整: %v", err)
		}
		break
	}
	if exists(sbBin) {
		os.Rename(sbBin, sbBin+".old")
	}
	os.Rename(sbBin+".new", sbBin)
	if sbVersion() == "" {
		die("sing-box 跑不起来")
	}
	ok("sing-box %s", sbVersion())
}

func sbConfig(st *State) (map[string]any, int) {
	return sbConfigWithUsers(st, nil, time.Time{})
}

func sbConfigWithUsers(st *State, reg *UserRegistry, now time.Time) (map[string]any, int) {
	var inb []any
	if r := st.Reality; r != nil {
		inb = append(inb, map[string]any{
			"type": "vless", "tag": "reality", "listen": listenAll(), "listen_port": r.Port,
			"users": managedInboundUsers(reg, "reality", r.UUID, now),
			"tls": map[string]any{"enabled": true, "server_name": st.TLS.Host,
				"reality": map[string]any{"enabled": true,
					"handshake":   map[string]any{"server": "127.0.0.1", "server_port": r.Fallback},
					"private_key": r.PrivateKey, "short_id": []string{r.ShortID}}},
		})
	}
	if a := st.AnyTLS; a != nil {
		in := map[string]any{
			"type": "anytls", "tag": "anytls", "listen": listenAll(), "listen_port": a.Port,
			"users": managedInboundUsers(reg, "anytls", a.Password, now),
			"tls": map[string]any{"enabled": true, "server_name": st.TLS.Host, "alpn": []string{"h2", "http/1.1"},
				"certificate_path": certFile, "key_path": keyFile},
		}
		if len(a.Padding) > 0 {
			in["padding_scheme"] = a.Padding
		}
		inb = append(inb, in)
	}
	if h := st.Hy2; h != nil {
		in := map[string]any{
			"type": "hysteria2", "tag": "hy2", "listen": listenAll(), "listen_port": h.Port,
			"users": managedInboundUsers(reg, "hy2", h.Password, now),
			"tls": map[string]any{"enabled": true, "server_name": st.TLS.Host, "alpn": []string{"h3"},
				"certificate_path": certFile, "key_path": keyFile},
		}
		in["obfs"] = map[string]any{"type": "gecko", "password": h.Obfs,
			"min_packet_size": h.MinPkt, "max_packet_size": h.MaxPkt}
		inb = append(inb, in)
	}
	if w := st.WS; w != nil {
		inb = append(inb, map[string]any{
			"type": "vless", "tag": "ws", "listen": "127.0.0.1", "listen_port": w.Inner,
			"users":     managedInboundUsers(reg, "ws", w.UUID, now),
			"transport": map[string]any{"type": "ws", "path": w.Path},
		})
	}
	n := len(inb)
	// 服务端只拦两样：BT（商家看到会封机）和访问内网地址
	rules := []any{
		map[string]any{"action": "sniff"},
		map[string]any{"protocol": "bittorrent", "action": "reject"},
		map[string]any{"ip_is_private": true, "action": "reject"},
	}
	outs := []any{map[string]any{"type": "direct", "tag": "direct"}}
	var eps []any
	for _, o := range st.Outbounds {
		c := cloneMap(o.Config)
		c["tag"] = o.Name
		if o.Endpoint {
			eps = append(eps, c)
		} else {
			outs = append(outs, c)
		}
	}
	// 本机测试入口：dun 测出站时走正在跑的 sing-box，用户名决定走哪个出站
	if len(st.Outbounds) > 0 && st.TestPort > 0 {
		var users []any
		for _, o := range st.Outbounds {
			u := testUser(o.Name)
			users = append(users, map[string]any{"username": u, "password": st.TestPass})
			rules = append(rules, map[string]any{"inbound": []string{testTag}, "auth_user": []string{u}, "outbound": o.Name})
		}
		inb = append(inb, map[string]any{"type": "mixed", "tag": testTag, "listen": "127.0.0.1",
			"listen_port": st.TestPort, "users": users})
	}
	rr, sets := routeRules(st)
	route := map[string]any{"rules": append(rules, rr...)}
	if len(sets) > 0 {
		route["rule_set"] = sets
	}
	if len(st.Outbounds) > 0 || len(st.Rules) > 0 {
		route["final"] = finalOut(st)
	}
	cfg := map[string]any{
		"log":       map[string]any{"level": "warn", "timestamp": true},
		"inbounds":  inb,
		"outbounds": outs,
		"route":     route,
	}
	if len(eps) > 0 {
		cfg["endpoints"] = eps
	}
	return cfg, n
}

// 出站和规则是用户填的：先在临时文件上检查，过了才能保存、重启
func tryConfig(st *State) error {
	if err := ensureRuleSets(st); err != nil {
		return fmt.Errorf("规则集下载失败：%v", err)
	}
	unlock, err := lockDunConfig()
	if err != nil {
		return err
	}
	defer unlock()
	b, _, err := currentSBConfig(st)
	if err != nil {
		return err
	}
	return systemUserStore().check(b)
}

// 先 check 再替换，检查不过旧配置不动
func applyAll(st *State) {
	if err := ensureRuleSets(st); err != nil {
		warn("规则集下载失败：%v", err)
	}
	unlock, err := lockDunConfig()
	if err != nil {
		die("%v", err)
	}
	defer unlock()
	store := systemUserStore()
	b, n, err := currentSBConfig(st)
	if err != nil {
		die("%v", err)
	}
	if n != 0 {
		if err := store.check(b); err != nil {
			die("%v", err)
		}
	}
	if err := st.saveLocked(); err != nil {
		die("%v", err)
	}
	users, err := store.readUsers()
	if err != nil {
		die("%v", err)
	}
	managed := len(users.Users) != 0 || exists(store.expiryStop)
	if managed && (store.active() || n != 0) {
		if err := writeNATOriginFile(store.expiryStop, []byte("restart\n"), 0600); err != nil {
			die("无法记录 sing-box 待应用的用户配置")
		}
	}
	if err := writeNATOriginFile(sbConf, b, 0600); err != nil {
		if managed {
			die("%v", store.failExpiry(fmt.Errorf("无法保存 sing-box 配置")))
		}
		die("无法保存 sing-box 配置")
	}
	if n == 0 {
		if managed && (store.stop() != nil || store.active()) {
			die("无法确认 sing-box 已停止，待应用标记仍保留")
		}
		svcDisable(svcBox)
	} else {
		svcEnable(svcBox)
		if managed {
			if err := store.restart(st); err != nil {
				die("%v", store.failExpiry(err))
			}
		} else {
			svcDo("restart", svcBox)
		}
	}
	if managed {
		if err := removeNATOriginFile(store.expiryStop); err != nil {
			warn("无法清理 sing-box 待应用标记，dun 将重新核对")
		}
	}
	cleanRuleSets(st)
	hopApply(st)
	if st.installed() {
		svcEnable(svcWeb)
		svcDo("restart", svcWeb)
	} else {
		svcDisable(svcWeb)
	}
	if !st.installed() {
		info("没有协议了，服务已停")
		return
	}
	// 等端口起来再报成功
	want := []int{}
	if st.Reality != nil {
		want = append(want, st.Reality.Port, st.Reality.Fallback)
	}
	if st.AnyTLS != nil {
		want = append(want, st.AnyTLS.Port)
	}
	if st.WS != nil {
		want = append(want, st.WS.Port, st.WS.Inner)
	}
	for i := 0; i < 20; i++ {
		bad := 0
		for _, p := range want {
			if portOwner(p) != "ours" {
				bad = p
			}
		}
		if st.Hy2 != nil && udpOwner(st.Hy2.Port) != "ours" {
			bad = st.Hy2.Port
		}
		if bad == 0 {
			ok("服务已运行")
			return
		}
		if i == 19 {
			svcLog(30, false)
			die("端口 %d 没起来，看上面的日志", bad)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func currentSBConfig(st *State) ([]byte, int, error) {
	if err := systemUserStore().checkJournal(); err != nil {
		return nil, 0, err
	}
	users, err := userRegistryFromDisk()
	if err != nil {
		return nil, 0, err
	}
	return marshalSBConfig(st, users, time.Now().UTC())
}

// ── Hysteria2 端口跳跃 ───────────────────────────────
// 把一段 UDP 端口转到 hy2 端口上；dun 服务启动时会重新加一遍，重启机器也不丢
const hopTag = "dun-hy2"

func hopClear() {
	for _, bin := range []string{"iptables", "ip6tables"} {
		if !have(bin) {
			continue
		}
		out, _ := runOut(bin, "-t", "nat", "-S", "PREROUTING")
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "-A ") && strings.Contains(l, hopTag) {
				run(bin, append([]string{"-t", "nat", "-D"}, strings.Fields(l)[1:]...)...)
			}
		}
	}
}

func hopApply(st *State) {
	hopClear()
	h := st.Hy2
	if h == nil || h.HopStart == 0 {
		return
	}
	rng := fmt.Sprintf("%d:%d", h.HopStart, h.HopEnd)
	added := false
	for _, bin := range []string{"iptables", "ip6tables"} {
		if have(bin) && run(bin, "-t", "nat", "-A", "PREROUTING", "-p", "udp", "--dport", rng,
			"-m", "comment", "--comment", hopTag, "-j", "REDIRECT", "--to-ports", fmt.Sprint(h.Port)) == nil {
			added = true
		}
	}
	if !added {
		warn("端口跳跃规则加不上，只能用单端口 %d", h.Port)
	}
}
