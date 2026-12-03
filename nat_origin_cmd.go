package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type natOriginJournal struct {
	Host          string
	Zone          string
	Manager       string `json:",omitempty"`
	Local         *natOriginLocalSnapshot
	Cloud         *natCFPlan
	CertificateID string
	LocalTouched  bool
	SSLTouched    bool
	HeaderTouched bool
	Active        bool
	Rotation      *natOriginLocalSnapshot `json:",omitempty"`
}

func (j *natOriginJournal) matchesManager(manager string) bool {
	previous := j.Manager
	if previous == "" {
		previous = "systemd" // Journals before OpenRC support were always systemd.
	}
	if manager == "" {
		manager = "systemd"
	}
	return previous == manager
}

func hasNATOriginWS(st *State) bool {
	return st != nil && st.WS != nil && st.Zone != nil && st.WS.Host != "" && st.Zone.ID != "" &&
		st.WS.Port >= 1 && st.WS.Port <= 65535 && st.WS.PubPort >= 1 && st.WS.PubPort <= 65535
}

func natOriginCommand(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println("dun nat-origin status | setup --gateway <实际观测的 TCP 对端 IP> | rotate | disable")
		return nil
	}
	command := args[0]
	var gateway netip.Addr
	switch command {
	case "setup":
		flags := flag.NewFlagSet("nat-origin setup", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		observed := flags.String("gateway", "", "")
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
			return errors.New("用法：dun nat-origin setup --gateway <实际观测的 TCP 对端 IP>")
		}
		var err error
		gateway, err = parseNATOriginGateway(*observed)
		if err != nil {
			return errors.New("请通过 ss 将外部 HTTPS 请求与 WS 监听端口上的 TCP 对端关联，再用 --gateway 指定该 IP")
		}
	case "status", "rotate", "disable":
		if len(args) != 1 {
			return errors.New("此 NAT 回源子命令不接受额外参数")
		}
	default:
		return errors.New("未知 NAT 回源命令，请运行 dun nat-origin help")
	}
	detectOS()
	if !serviceManagerReady() {
		return errors.New("NAT 回源自动化需要运行中的 systemd 或 OpenRC")
	}
	unlock, err := lockNATOrigin()
	if err != nil {
		return err
	}
	defer unlock()

	st := loadState()
	local := defaultNATOriginLocalPaths()
	journalPath := local.Backup
	j, err := readNATOriginJournal(journalPath)
	if err != nil {
		return err
	}
	if !hasNATOriginWS(st) {
		return errors.New("未找到完整的 CF WS 配置")
	}
	if j != nil && (j.Host != st.WS.Host || j.Zone != st.Zone.ID) {
		return errors.New("当前 WS 主机或区域与 NAT 回源备份不匹配，请先恢复对应的 WS 配置")
	}
	if j != nil && !j.matchesManager(local.Manager) {
		return errors.New("当前服务管理器与 NAT 回源备份不匹配，请先恢复原服务管理器")
	}
	if command == "disable" && j == nil {
		fmt.Println("没有由此命令管理的 NAT 回源配置")
		return nil
	}
	c := cfLoad()
	if c == nil {
		return errors.New("无法读取 /etc/dun/cf.json 中现有的 Cloudflare 凭据")
	}
	if command == "disable" {
		if err := rollbackNATSetup(c, local, journalPath, j); err != nil {
			return fmt.Errorf("回滚未完成，备份已保留，可再次运行 dun nat-origin disable：%w", err)
		}
		fmt.Println("已恢复自动配置前的 WS 回源规则和本地配置")
		return nil
	}

	snapshot, err := captureNATOriginLocal(local)
	if err != nil {
		return err
	}
	existing, err := inspectNATOriginLocal(local, snapshot, st.WS.Host)
	if err != nil {
		return err
	}
	if command == "status" {
		fmt.Printf("dun %s，dun-sb %s\n", natServiceStatus(svcWeb), natServiceStatus(svcBox))
		if j == nil {
			fmt.Println("自动配置未启用，正在检查当前 Token 的 Cloudflare 读取权限")
			if existing != nil && existing.Token != "" {
				fmt.Println("发现手动配置的 NAT 回源")
			}
			plan, err := natCFPreflight(c, st)
			if err == nil {
				fmt.Println("Cloudflare 读取检查通过，写入权限将在实际配置时确认")
				if plan.missingConfig {
					fmt.Println("目标区域的 Configuration Rules 规则集尚未创建，setup 会自动初始化")
				}
				if plan.missingTransform {
					fmt.Println("目标区域的请求头转换规则集尚未创建，setup 会自动初始化")
				}
			}
			return err
		}
	}
	if j != nil && (!j.Active || j.Rotation != nil) {
		if command == "rotate" && j.Active && j.Rotation != nil {
			if err := restoreNATRotation(c, st, local, journalPath, j); err != nil {
				return fmt.Errorf("上次密钥轮换恢复失败，备份已保留：%w", err)
			}
			fmt.Println("已恢复上次轮换前的密钥，可重新运行 rotate")
			return nil
		}
		return errors.New("检测到未完成的配置事务，请用 dun nat-origin disable 恢复，或用 rotate 恢复中断的密钥轮换")
	}
	if !svcActive(svcWeb) || !svcActive(svcBox) {
		return errors.New("dun 和 dun-sb 服务必须都处于运行状态")
	}
	if err := checkNATOriginService(nil); err != nil {
		return err
	}
	if j != nil {
		if existing == nil || existing.Token == "" {
			return errors.New("自动配置备份存在，但当前 NAT 回源文件不完整，请运行 dun nat-origin disable")
		}
		if command == "setup" && gateway != existing.Gateway {
			return errors.New("指定的对端与当前配置不同，请先运行 dun nat-origin disable 再重新配置")
		}
		if command == "rotate" {
			return rotateNATOrigin(c, st, local, journalPath, j, snapshot, existing)
		}
		if err := verifyManagedNAT(c, st, j.Cloud, existing); err != nil {
			return err
		}
		fmt.Printf("NAT 回源已启用，已验证 TLS、Cloudflare 规则和 WebSocket 101，TCP 对端 %s\n", existing.Gateway)
		return nil
	}
	if command != "setup" {
		return errors.New("请先运行 dun nat-origin setup")
	}
	if existing != nil && existing.Token != "" {
		return errors.New("发现已启用的手动 NAT 回源配置，请先按其原有流程安全停用")
	}
	return setupNATOrigin(c, st, local, journalPath, snapshot, existing, gateway)
}

func setupNATOrigin(c *CF, st *State, local natOriginLocalPaths, path string, snapshot *natOriginLocalSnapshot, existing *natOriginExisting, gateway netip.Addr) (err error) {
	if _, err := validateNATOriginDropIn(local, snapshot.DropIn); err != nil {
		return err
	}
	fmt.Println("正在使用已保存的凭据检查 Cloudflare 区域、证书和规则")
	cloud, err := natCFPreflight(c, st)
	if err != nil {
		return err
	}
	if cloud.HasActiveHeader() {
		return errors.New("发现已有启用的回源认证头规则，请在确认其用途后先停用，再运行 setup")
	}
	j := &natOriginJournal{Host: st.WS.Host, Zone: st.Zone.ID, Manager: local.Manager, Local: snapshot, Cloud: cloud}
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if restoreErr := rollbackNATSetup(c, local, path, j); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("回滚未完成，备份已保留，请运行 dun nat-origin disable：%w", restoreErr))
			} else {
				err = errors.Join(err, errors.New("已恢复自动配置前的状态"))
			}
		}
	}()
	token, err := newNATOriginToken()
	if err != nil {
		return err
	}
	var cert, key []byte
	var config *tls.Config
	if existing != nil {
		cert, key, config = existing.Cert, existing.Key, existing.TLS
	} else {
		fmt.Println("正在为现有 WS 主机申请 Cloudflare Origin CA 证书")
		csr, privateKey, err := newNATOriginCSR(st.WS.Host)
		if err != nil {
			return err
		}
		issued, id, err := natCFIssueCertificate(c, st.WS.Host, string(csr))
		j.CertificateID = id
		if err != nil {
			return err
		}
		if err := saveNATOriginJournal(path, j); err != nil {
			return err
		}
		cert, key = []byte(issued), privateKey
		config, err = validateIssuedNATOriginCertificate(st.WS.Host, cert, key)
		if err != nil {
			return err
		}
	}
	j.LocalTouched = true
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	if err := installNATOriginLocal(local, gateway.String(), token, cert, key); err != nil {
		return err
	}
	if err := restartNATOrigin(); err != nil {
		return err
	}
	if err := checkNATOriginService(natOriginEnvironment(local, gateway, token)); err != nil {
		return err
	}
	if err := verifyNATOriginTLS(st, config); err != nil {
		return err
	}

	fmt.Println("本地 TLS 验证通过，正在切换目标主机的 Cloudflare 回源规则")
	j.SSLTouched = true
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	if err := cloud.SetStrict(c); err != nil {
		return err
	}
	if err := cloud.CheckStrict(c); err != nil {
		return err
	}
	j.HeaderTouched = true
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	if err := cloud.SetHeader(c, token); err != nil {
		return err
	}
	if err := cloud.CheckHeader(c, token); err != nil {
		return err
	}
	if err := waitNATOriginPublic(st); err != nil {
		return err
	}
	if !svcActive(svcWeb) || !svcActive(svcBox) {
		return errors.New("切换后 dun 或 dun-sb 服务未保持运行")
	}
	j.Active = true
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	fmt.Println("NAT 回源已配置，已验证 HTTPS 及 WebSocket 101。请使用原节点复测流量和订阅")
	return nil
}

func rollbackNATSetup(c *CF, local natOriginLocalPaths, path string, j *natOriginJournal) error {
	if !j.matchesManager(local.Manager) {
		return errors.New("当前服务管理器与 NAT 回源备份不匹配，未执行自动回滚")
	}
	if j.HeaderTouched {
		if err := j.Cloud.DisableHeader(c); err != nil {
			return err
		}
		if err := j.Cloud.RestoreHeader(c); err != nil {
			return err
		}
	}
	if j.SSLTouched {
		if err := j.Cloud.RestoreSSL(c); err != nil {
			return err
		}
	}
	if j.LocalTouched {
		if err := restoreNATOriginLocal(local, j.Local); err != nil {
			return err
		}
		if err := restartNATOrigin(); err != nil {
			return err
		}
	}
	if j.CertificateID != "" {
		if err := natCFRevokeCertificate(c, j.CertificateID); err != nil {
			return err
		}
	}
	return removeNATOriginFile(path)
}

func rotateNATOrigin(c *CF, st *State, local natOriginLocalPaths, path string, j *natOriginJournal, snapshot *natOriginLocalSnapshot, existing *natOriginExisting) (err error) {
	if err := j.Cloud.CheckStrict(c); err != nil {
		return err
	}
	if err := j.Cloud.CheckHeader(c, existing.Token); err != nil {
		return err
	}
	token, err := newNATOriginToken()
	if err != nil {
		return err
	}
	j.Rotation = snapshot
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			j.Rotation = snapshot
			if restoreErr := restoreNATRotation(c, st, local, path, j); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("轮换恢复未完成，请再次运行 rotate 或 disable：%w", restoreErr))
			} else {
				err = errors.Join(err, errors.New("已恢复原密钥"))
			}
		}
	}()
	if err := j.Cloud.DisableHeader(c); err != nil {
		return err
	}
	if err := installNATOriginLocal(local, existing.Gateway.String(), token, existing.Cert, existing.Key); err != nil {
		return err
	}
	if err := restartNATOrigin(); err != nil {
		return err
	}
	if err := checkNATOriginService(natOriginEnvironment(local, existing.Gateway, token)); err != nil {
		return err
	}
	if err := verifyNATOriginTLS(st, existing.TLS); err != nil {
		return err
	}
	if err := j.Cloud.CheckStrict(c); err != nil {
		return err
	}
	if err := j.Cloud.SetHeader(c, token); err != nil {
		return err
	}
	if err := j.Cloud.CheckHeader(c, token); err != nil {
		return err
	}
	if err := waitNATOriginPublic(st); err != nil {
		return err
	}
	j.Rotation = nil
	if err := saveNATOriginJournal(path, j); err != nil {
		return err
	}
	fmt.Println("回源密钥已轮换，WebSocket 101 验证通过")
	return nil
}

func restoreNATRotation(c *CF, st *State, local natOriginLocalPaths, path string, j *natOriginJournal) error {
	previous, err := inspectNATOriginLocal(local, j.Rotation, st.WS.Host)
	if err != nil {
		return err
	}
	if previous == nil || previous.Token == "" {
		return errors.New("轮换备份缺少原密钥")
	}
	if err := j.Cloud.DisableHeader(c); err != nil {
		return err
	}
	if err := restoreNATOriginLocal(local, j.Rotation); err != nil {
		return err
	}
	if err := restartNATOrigin(); err != nil {
		return err
	}
	if err := checkNATOriginService(natOriginEnvironment(local, previous.Gateway, previous.Token)); err != nil {
		return err
	}
	if err := verifyNATOriginTLS(st, previous.TLS); err != nil {
		return err
	}
	if err := j.Cloud.CheckStrict(c); err != nil {
		return err
	}
	if err := j.Cloud.SetHeader(c, previous.Token); err != nil {
		return err
	}
	if err := j.Cloud.CheckHeader(c, previous.Token); err != nil {
		return err
	}
	j.Rotation = nil
	return saveNATOriginJournal(path, j)
}

func verifyManagedNAT(c *CF, st *State, cloud *natCFPlan, existing *natOriginExisting) error {
	if err := checkNATOriginService(natOriginEnvironment(defaultNATOriginLocalPaths(), existing.Gateway, existing.Token)); err != nil {
		return err
	}
	if err := verifyNATOriginTLS(st, existing.TLS); err != nil {
		return err
	}
	if err := cloud.CheckStrict(c); err != nil {
		return err
	}
	if err := cloud.CheckHeader(c, existing.Token); err != nil {
		return err
	}
	return verifyNATOriginPublic(st)
}

func waitNATOriginPublic(st *State) error {
	var err error
	for _, delay := range []time.Duration{0, 3 * time.Second, 8 * time.Second} {
		time.Sleep(delay)
		if err = verifyNATOriginPublic(st); err == nil {
			return nil
		}
	}
	return err
}

func natOriginEnvironment(local natOriginLocalPaths, gateway netip.Addr, token string) map[string]string {
	return map[string]string{
		"DUN_NAT_GATEWAY": gateway.String(), "DUN_ORIGIN_TOKEN": token,
		"DUN_ORIGIN_TLS_CERT": local.Cert, "DUN_ORIGIN_TLS_KEY": local.Key,
	}
}

func checkNATOriginService(expected map[string]string) error {
	pid, err := managedServicePID(svcWeb)
	if err != nil || pid < 1 {
		return errors.New("无法确认 dun 服务当前运行的进程")
	}
	procDir := filepath.Join("/proc", strconv.Itoa(pid))
	cli, err := os.Stat("/proc/self/exe")
	if err != nil {
		return errors.New("无法核对当前 dun 命令的二进制")
	}
	service, err := os.Stat(filepath.Join(procDir, "exe"))
	if err != nil || !os.SameFile(cli, service) {
		return errors.New("dun 服务未运行当前命令对应的二进制，请先启动已安装版本的服务")
	}
	if expected == nil {
		return nil
	}
	variables, err := os.ReadFile(filepath.Join(procDir, "environ"))
	if err != nil || !natOriginEnvironmentMatches(variables, expected) {
		return errors.New("dun 服务未载入预期的四个 NAT 回源环境变量，请检查服务配置")
	}
	return nil
}

func natOriginEnvironmentMatches(variables []byte, expected map[string]string) bool {
	matched := make(map[string]bool, len(expected))
	for entry := range bytes.SplitSeq(variables, []byte{0}) {
		name, value, ok := strings.Cut(string(entry), "=")
		if want, found := expected[name]; ok && found {
			if matched[name] || value != want {
				return false
			}
			matched[name] = true
		}
	}
	return len(matched) == len(expected)
}

func natServiceStatus(name string) string {
	if svcActive(name) {
		return "active"
	}
	return "inactive"
}

func restartNATOrigin() error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := reloadManagedServices(ctx); err != nil {
		return errors.New("服务配置重新加载失败")
	}
	if err := restartManagedService(ctx, svcWeb); err != nil {
		return errors.New("重启 dun 服务失败，请检查服务日志")
	}
	for i := 0; i < 10; i++ {
		if svcActive(svcWeb) {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return errors.New("重启后 dun 服务未进入运行状态")
}

func lockNATOrigin() (func(), error) {
	fd, err := unix.Open(filepath.Join(baseDir, ".nat-origin.lock"), unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_RDWR, 0600)
	if err != nil {
		return nil, errors.New("无法锁定 /etc/dun，请确认这是已安装的 dun")
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		return nil, errors.New("已有 WS 或 NAT 回源配置操作正在运行")
	}
	return func() { unix.Close(fd) }, nil
}

func readNATOriginJournal(path string) (*natOriginJournal, error) {
	if _, err := checkNATOriginDirectory(filepath.Dir(path), true); err != nil {
		return nil, err
	}
	file, err := readNATOriginFile(path, true)
	if err != nil || !file.Present {
		return nil, err
	}
	var j natOriginJournal
	if json.Unmarshal(file.Data, &j) != nil || j.Local == nil || j.Cloud == nil || j.Host == "" || j.Zone == "" ||
		(j.Manager != "" && j.Manager != "systemd" && j.Manager != "openrc") {
		return nil, errors.New("无法读取 NAT 回源备份")
	}
	return &j, nil
}

func saveNATOriginJournal(path string, j *natOriginJournal) error {
	if err := ensureNATOriginDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := json.Marshal(j)
	if err != nil {
		return errors.New("无法编码 NAT 回源备份")
	}
	return writeNATOriginFile(path, data, 0600)
}

func blockNATOriginChanges() (func(), error) {
	unlock, err := lockNATOrigin()
	if err != nil {
		return nil, err
	}
	paths := defaultNATOriginLocalPaths()
	_, journalErr := os.Lstat(paths.Backup)
	env, envErr := readNATOriginFile(paths.Environment, true)
	fields, parseErr := parseNATOriginEnvironment(env.Data)
	if !errors.Is(journalErr, os.ErrNotExist) || envErr != nil || parseErr != nil || len(fields) != 0 {
		unlock()
		return nil, errors.New("此操作会改动 WS 回源或替换 dun，请先安全停用 NAT 回源（自动配置使用 dun nat-origin disable）")
	}
	return unlock, nil
}
