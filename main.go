package main

import (
	"bytes"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"os"
	"runtime"
	"strings"
)

const productName = "dun-helper"

var version = "dev"

func productVersionLine(release string) string {
	// Legacy updaters require this exact prefix before installing the bridge.
	if strings.Contains(release, "-podman.") {
		return "dun " + release
	}
	return productName + " " + release
}

func usage() {
	fmt.Printf(`%s %s：Reality 偷自己 / AnyTLS / CF WS 一键节点
  dun                          打开管理菜单
  dun install <reality|anytls|ws|all|hy2>
  dun remove  <reality|anytls|ws|hy2>
  dun links                    查看订阅和链接
  dun mihomo                   输出 mihomo / Clash 配置
  dun cfip                     立即刷新优选 IP
  dun restart|stop|start|log
  dun update                   更新 sing-box
  dun upgrade help             检查、升级或回滚 dun-helper
  dun nat-origin help          配置或检查 Cloudflare WS 的 Podman/NAT 回源
  dun user help                管理用户、到期时间、协议及独立订阅
  dun api help                 管理远程 HTTPS API
  dun renew                    立即续期证书（平时会自动续）
  dun bbr                      开启 BBR
  dun syncip                   IP 变了以后同步解析
  dun rehost                   更换节点域名（证书一起换）
  dun uninstall                全部卸载

出站分流（服务端）：
  dun warp [WARP+授权码]       添加 WARP 出站，已有就测一下
  dun out add <链接> [名字]    导入出站：vless/vmess/trojan/ss/hy2/tuic/anytls/wireguard/socks5/http 链接，
                               IP:端口:用户:密码，sing-box JSON，WireGuard 配置文件路径
  dun out ls|test [名字]|rm <名字>
  dun route add <出站|direct|block> <规则>
                               规则逗号分隔：geosite:openai,claude.ai,tiktok；也可以写预设名 ai、stream
  dun route ls|rm <序号>|presets
  dun route final <出站|direct>  没匹配到规则的流量走哪
`, productName, version)
}

// 把自己装到 /usr/local/bin/dun；先写临时文件再改名，正在运行的服务不受影响
func installSelf() {
	exe, err := os.Executable()
	if err != nil || exe == selfPath {
		return
	}
	src, err := os.Open(exe)
	if err != nil {
		return
	}
	defer src.Close()
	dst, err := os.OpenFile(selfPath+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return
	}
	io.Copy(dst, src)
	dst.Close()
	os.Rename(selfPath+".new", selfPath)
}

func firstSetup() *State {
	os.MkdirAll(baseDir, 0700)
	os.Chmod(baseDir, 0700)
	ensureCA()
	installSelf()
	st := loadState()
	if !exists(sbBin) {
		sbInstall("")
	}
	if !servicesWritten() {
		writeServices()
	}
	if st.IP4 == "" && st.IP6 == "" {
		detectIP(st)
	}
	// 老版本装的 AnyTLS 用的是官方默认填充，补一份随机的
	if st.AnyTLS != nil && len(st.AnyTLS.Padding) == 0 {
		st.AnyTLS.Padding = randPadding()
		applyAll(st)
		ok("AnyTLS 已换成随机填充方案，密码不变")
	}
	if st.Disguise.Seed == 0 {
		st.Disguise.Seed = mrand.Uint64() | 1
		st.save()
		if st.installed() {
			svcDo("restart", svcWeb)
		}
	}
	// 升级 dun 以后配置格式可能变了，对不上就按新版本重新生成；检查不过就先用旧的，别把命令行卡死
	if want, n, err := currentSBConfig(st); err != nil {
		warn("无法核对当前 sing-box 配置：%v", err)
	} else if n > 0 {
		if cur, _ := os.ReadFile(sbConf); !bytes.Equal(cur, want) {
			if err := tryConfig(st); err != nil {
				warn("新配置用不了，先保持现在的：%v", err)
			} else {
				applyAll(st)
				ok("配置已按 dun %s 更新", version)
			}
		}
	}
	return st
}

func main() {
	args := append(os.Args[1:], "", "")
	switch args[0] {
	case "version", "-v", "--version":
		fmt.Println(productVersionLine(version))
		return
	case "help", "-h", "--help":
		usage()
		return
	case "serve":
		serve()
		return
	}
	if args[0] == "upgrade" && (args[1] == "manifest" || args[1] == "help" || args[1] == "--help" || args[1] == "-h") {
		if err := upgradeCommand(os.Args[2:]); err != nil {
			die("%v", err)
		}
		return
	}
	if args[0] == "user" || args[0] == "api" {
		switch args[1] {
		case "", "help", "-h", "--help":
			if args[0] == "user" {
				_ = userCommand(nil)
			} else {
				_ = userAPICommand(nil)
			}
			return
		}
	}
	if runtime.GOOS != "linux" {
		die("只支持 Linux")
	}
	if os.Geteuid() != 0 {
		die("请用 root 运行")
	}
	if args[0] == "upgrade" {
		initTTY()
		if err := upgradeCommand(os.Args[2:]); err != nil {
			die("%v", err)
		}
		return
	}
	if args[0] == "nat-origin" {
		if err := natOriginCommand(os.Args[2:]); err != nil {
			die("%v", err)
		}
		return
	}
	if args[0] == "user" || args[0] == "api" {
		detectOS()
		var err error
		if args[0] == "user" {
			err = userCommand(os.Args[2:])
		} else {
			err = userAPICommand(os.Args[2:])
		}
		if err != nil {
			die("%v", err)
		}
		return
	}
	initTTY()
	detectOS()
	if initSys == "" {
		die("没找到 systemd 或 OpenRC，这个系统用不了")
	}
	if args[0] == "" {
		menu(loadState(), firstSetup, newNATOriginMenuUI())
		return
	}
	st := firstSetup()
	switch args[0] {
	case "apply": // 升级后由 dun upgrade 调用，配置同步在 firstSetup 里已经做了
		if st.installed() {
			svcDo("restart", svcWeb)
		}
	case "install":
		switch args[1] {
		case "reality":
			installReality(st)
		case "anytls":
			installAnyTLS(st)
		case "ws":
			installWS(st)
		case "hy2":
			installHy2(st)
		case "all":
			installReality(st)
			installAnyTLS(st)
			installWS(st)
		default:
			usage()
			os.Exit(1)
		}
		showLinks(st)
	case "remove":
		switch args[1] {
		case "reality":
			removeReality(st)
		case "anytls":
			removeAnyTLS(st)
		case "ws":
			removeWS(st)
		case "hy2":
			removeHy2(st)
		default:
			usage()
			os.Exit(1)
		}
	case "links":
		showLinks(st)
	case "mihomo":
		showMihomo(st)
	case "cfip":
		if n, err := refreshWetest(st); err != nil {
			die("刷新失败: %v", err)
		} else {
			ok("拉到 %d 个优选 IP", n)
		}
	case "restart", "stop", "start":
		serviceAction(args[0])
	case "log":
		svcLog(100, false)
	case "update":
		updateCore(st)
	case "renew":
		if st.TLS == nil || st.Zone == nil {
			die("没有用到证书的协议")
		}
		info("重新申请 %s 的证书", st.TLS.Host)
		if err := issueCert(st, cfLogin()); err != nil {
			die("续期失败：%v", err)
		}
		if st.AnyTLS != nil {
			restartExistingBox()
		}
		exp, _ := certExpiry()
		ok("证书已更新，到期时间 %s", exp.Local().Format("2006-01-02"))
	case "bbr":
		enableBBR()
	case "syncip":
		syncIP(st)
	case "rehost":
		changeNodeHost(st)
	case "uninstall":
		uninstallAll(st)
	case "warp":
		warpCmd(st, args[1:])
	case "out", "outbound":
		outCmd(st, args[1:])
	case "route", "rule":
		routeCmd(st, args[1:])
	default:
		usage()
		os.Exit(1)
	}
}
