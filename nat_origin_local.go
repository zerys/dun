package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

type natOriginLocalPaths struct {
	Dir, Environment, DropIn, Cert, Key, Backup, Manager string
}

func defaultNATOriginLocalPaths() natOriginLocalPaths {
	dir := filepath.Join(baseDir, "nat-origin")
	hook, manager := "/etc/systemd/system/dun.service.d/90-nat-origin.conf", "systemd"
	if initSys == "openrc" {
		hook, manager = "/etc/conf.d/dun", "openrc"
	}
	return natOriginLocalPaths{
		Dir:         dir,
		Environment: filepath.Join(baseDir, "nat-origin.env"),
		DropIn:      hook,
		Cert:        filepath.Join(dir, "cert.pem"),
		Key:         filepath.Join(dir, "key.pem"),
		Backup:      filepath.Join(dir, "automation.json"),
		Manager:     manager,
	}
}

type natOriginLocalFile struct {
	Present bool        `json:"present"`
	Data    []byte      `json:"data,omitempty"`
	Mode    os.FileMode `json:"mode,omitempty"`
}

type natOriginLocalSnapshot struct {
	Environment natOriginLocalFile `json:"environment"`
	DropIn      natOriginLocalFile `json:"drop_in"`
	Cert        natOriginLocalFile `json:"cert"`
	Key         natOriginLocalFile `json:"key"`
}

type natOriginExisting struct {
	Gateway   netip.Addr
	Token     string
	Cert, Key []byte
	TLS       *tls.Config
}

func newNATOriginCSR(host string) (csrPEM, keyPEM []byte, err error) {
	if !validNATOriginHostname(host) {
		return nil, nil, errors.New("无效的 WS 回源主机名")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, errors.New("生成回源私钥失败")
	}
	template := &x509.CertificateRequest{DNSNames: []string{host}}
	if len(host) <= 64 {
		template.Subject = pkix.Name{CommonName: host}
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		return nil, nil, errors.New("生成回源证书签名请求失败")
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, errors.New("编码回源私钥失败")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func validNATOriginHostname(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' || strings.ContainsFunc(label, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
		}) {
			return false
		}
	}
	return true
}

func newNATOriginToken() (string, error) {
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", errors.New("生成 WS 回源认证密钥失败")
	}
	return hex.EncodeToString(entropy[:]), nil
}

func validateNATOriginCertificate(host string, certPEM, keyPEM []byte) (*tls.Config, error) {
	roots, err := natOriginRoots()
	if err != nil {
		return nil, err
	}
	return verifyNATOriginCertificate(host, certPEM, keyPEM, roots, true)
}

func validateIssuedNATOriginCertificate(host string, certPEM, keyPEM []byte) (*tls.Config, error) {
	roots, err := natOriginRoots()
	if err != nil {
		return nil, err
	}
	return verifyNATOriginCertificate(host, certPEM, keyPEM, roots, false)
}

func verifyNATOriginCertificate(host string, certPEM, keyPEM []byte, roots *x509.CertPool, allowSystemRoots bool) (*tls.Config, error) {
	if !validNATOriginHostname(host) {
		return nil, errors.New("无效的 WS 回源主机名")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, errors.New("回源证书和私钥的 PEM 格式无效或不匹配")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.IsCA {
		return nil, errors.New("回源 PEM 不包含有效的服务器证书")
	}
	intermediates := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, errors.New("回源证书包含无效的中间证书")
		}
		intermediates.AddCert(cert)
	}
	opts := x509.VerifyOptions{DNSName: host, Intermediates: intermediates, Roots: roots}
	_, err = leaf.Verify(opts)
	var unknownAuthority x509.UnknownAuthorityError
	if allowSystemRoots && errors.As(err, &unknownAuthority) {
		// Reuse an existing publicly trusted certificate when available.
		opts.Roots = nil
		_, err = leaf.Verify(opts)
	}
	if err != nil {
		return nil, errors.New("回源证书验证失败，检查主机名、证书有效期和信任链")
	}
	return &tls.Config{ServerName: host, RootCAs: opts.Roots, MinVersion: tls.VersionTLS12}, nil
}

func captureNATOriginLocal(paths natOriginLocalPaths) (*natOriginLocalSnapshot, error) {
	if _, err := checkNATOriginDirectory(paths.Dir, true); err != nil {
		return nil, err
	}
	for _, dir := range []string{filepath.Dir(paths.Environment), filepath.Dir(paths.DropIn)} {
		if _, err := checkNATOriginDirectory(dir, false); err != nil {
			return nil, err
		}
	}
	snapshot := &natOriginLocalSnapshot{}
	for _, entry := range []struct {
		path string
		file *natOriginLocalFile
		priv bool
	}{
		{paths.Environment, &snapshot.Environment, true},
		{paths.DropIn, &snapshot.DropIn, false},
		{paths.Cert, &snapshot.Cert, false},
		{paths.Key, &snapshot.Key, true},
	} {
		file, err := readNATOriginFile(entry.path, entry.priv)
		if err != nil {
			return nil, err
		}
		*entry.file = file
	}
	return snapshot, nil
}

func readNATOriginFile(path string, private bool) (natOriginLocalFile, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return natOriginLocalFile{}, nil
	}
	if err != nil {
		return natOriginLocalFile{}, err
	}
	if !info.Mode().IsRegular() || !natOriginFileOwnedByCurrentUser(info) || info.Mode().Perm()&0022 != 0 {
		return natOriginLocalFile{}, fmt.Errorf("%s 必须是由当前用户拥有且仅其可写的常规文件", path)
	}
	if private && info.Mode().Perm() != 0600 {
		return natOriginLocalFile{}, fmt.Errorf("%s 的权限必须为 0600", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return natOriginLocalFile{}, err
	}
	return natOriginLocalFile{Present: true, Data: data, Mode: info.Mode().Perm()}, nil
}

func natOriginFileOwnedByCurrentUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func inspectNATOriginLocal(paths natOriginLocalPaths, snapshot *natOriginLocalSnapshot, host string) (*natOriginExisting, error) {
	fields, err := parseNATOriginEnvironment(snapshot.Environment.Data)
	if err != nil {
		return nil, err
	}
	_, err = validateNATOriginDropIn(paths, snapshot.DropIn)
	if err != nil && (paths.Manager != "openrc" || len(fields) != 0 || natOriginOpenRCMarker(snapshot.DropIn)) {
		return nil, err
	}
	existing := &natOriginExisting{Cert: snapshot.Cert.Data, Key: snapshot.Key.Data}
	if snapshot.Cert.Present != snapshot.Key.Present {
		return nil, errors.New("回源证书或私钥缺失，请先修复已有文件")
	}
	if snapshot.Cert.Present {
		var err error
		existing.TLS, err = validateNATOriginCertificate(host, existing.Cert, existing.Key)
		if err != nil {
			return nil, err
		}
	}
	if len(fields) == 0 {
		if existing.TLS == nil {
			return nil, nil
		}
		return existing, nil
	}
	if existing.TLS == nil || fields["DUN_ORIGIN_TLS_CERT"] != paths.Cert || fields["DUN_ORIGIN_TLS_KEY"] != paths.Key {
		return nil, errors.New("已有 NAT 配置指向缺失或自定义路径的证书，请先备份并检查环境文件")
	}
	existing.Gateway, err = parseNATOriginGateway(fields["DUN_NAT_GATEWAY"])
	if err != nil {
		return nil, err
	}
	existing.Token = fields["DUN_ORIGIN_TOKEN"]
	if !validNATOriginToken(existing.Token) {
		return nil, errors.New("已有 DUN_ORIGIN_TOKEN 不是有效的 64 位小写十六进制密钥")
	}
	return existing, nil
}

func parseNATOriginEnvironment(data []byte) (map[string]string, error) {
	fields := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		name, value, found := strings.Cut(line, "=")
		if !found {
			return nil, errors.New("已有 NAT 环境文件包含无法自动处理的内容")
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		switch name {
		case "DUN_NAT_GATEWAY", "DUN_ORIGIN_TOKEN", "DUN_ORIGIN_TLS_CERT", "DUN_ORIGIN_TLS_KEY":
		default:
			return nil, errors.New("已有 NAT 环境文件包含自定义变量，请先备份并检查")
		}
		if _, exists := fields[name]; exists {
			return nil, errors.New("已有 NAT 环境文件重复定义变量")
		}
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
			value = value[1 : len(value)-1]
		}
		fields[name] = value
	}
	return fields, nil
}

func parseNATOriginGateway(gateway string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(gateway)
	if err != nil || ip.Zone() != "" || ip.Unmap().IsUnspecified() || ip.Unmap().IsMulticast() {
		return netip.Addr{}, errors.New("NAT 网关必须是单个有效 IP 地址")
	}
	return ip.Unmap(), nil
}

func validNATOriginToken(token string) bool {
	return len(token) == 64 && !strings.ContainsFunc(token, func(c rune) bool {
		return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f')
	})
}

func natOriginDropIn(paths natOriginLocalPaths) []byte {
	return []byte("[Service]\nEnvironmentFile=" + paths.Environment + "\n")
}

const natOriginOpenRCMarkerLine = "# Managed by dun nat-origin"

func natOriginOpenRCMarker(file natOriginLocalFile) bool {
	for line := range bytes.Lines(file.Data) {
		if string(bytes.TrimSpace(line)) == natOriginOpenRCMarkerLine {
			return true
		}
	}
	return false
}

func natOriginOpenRCConfig(paths natOriginLocalPaths) []byte {
	// conf.d files run in a shell. Read the environment file as data, and avoid
	// shell tracing while handling its secret, including under rc-service --debug.
	env := "'" + strings.ReplaceAll(paths.Environment, "'", "'\"'\"'") + "'"
	return fmt.Appendf(nil, `%s
if [ -r %s ]; then
    case $- in
        *x*) set +x; _dun_nat_trace=1 ;;
        *) _dun_nat_trace=0 ;;
    esac
    while IFS= read -r _dun_nat_entry || [ -n "${_dun_nat_entry:-}" ]; do
        case $_dun_nat_entry in
            DUN_NAT_GATEWAY=*|DUN_ORIGIN_TOKEN=*|DUN_ORIGIN_TLS_CERT=*|DUN_ORIGIN_TLS_KEY=*)
                export "$_dun_nat_entry" ;;
        esac
    done < %s
    unset _dun_nat_entry
    if [ "$_dun_nat_trace" = 1 ]; then
        unset _dun_nat_trace
        set -x
    else
        unset _dun_nat_trace
    fi
fi
`, natOriginOpenRCMarkerLine, env, env)
}

func natOriginOpenRCComments(data []byte) bool {
	for line := range bytes.Lines(data) {
		line = bytes.TrimSpace(line)
		if len(line) > 0 && line[0] != '#' {
			return false
		}
	}
	return true
}

func validateNATOriginDropIn(paths natOriginLocalPaths, file natOriginLocalFile) (bool, error) {
	if !file.Present {
		return false, nil
	}
	if paths.Manager == "openrc" {
		hook := natOriginOpenRCConfig(paths)
		if bytes.HasSuffix(file.Data, hook) && natOriginOpenRCComments(file.Data[:len(file.Data)-len(hook)]) {
			return true, nil
		}
		if natOriginOpenRCMarker(file) || !natOriginOpenRCComments(file.Data) {
			return false, fmt.Errorf("%s 含有自定义 OpenRC 配置，自动化不会覆盖", paths.DropIn)
		}
		return false, nil
	}
	var lines []string
	for _, line := range strings.Split(string(file.Data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, ";") {
			lines = append(lines, line)
		}
	}
	if strings.Join(lines, "\n") != strings.TrimSpace(string(natOriginDropIn(paths))) {
		return false, fmt.Errorf("%s 含有自定义 systemd 配置，自动化不会覆盖", paths.DropIn)
	}
	return true, nil
}

func natOriginServiceConfigured(paths natOriginLocalPaths, file natOriginLocalFile) bool {
	configured, _ := validateNATOriginDropIn(paths, file)
	return configured
}

func natOriginInstalledDropIn(paths natOriginLocalPaths, previous natOriginLocalFile) natOriginLocalFile {
	if natOriginServiceConfigured(paths, previous) {
		return previous
	}
	if paths.Manager != "openrc" {
		return natOriginLocalFile{Present: true, Mode: 0644, Data: natOriginDropIn(paths)}
	}
	data := bytes.Clone(previous.Data)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	mode := os.FileMode(0644)
	if previous.Present {
		mode = previous.Mode
	}
	return natOriginLocalFile{Present: true, Mode: mode, Data: append(data, natOriginOpenRCConfig(paths)...)}
}

func installNATOriginLocal(paths natOriginLocalPaths, gateway, token string, cert, key []byte) error {
	ip, err := parseNATOriginGateway(gateway)
	if err != nil {
		return err
	}
	if !validNATOriginToken(token) || len(cert) == 0 || len(key) == 0 {
		return errors.New("NAT 密钥、证书或私钥缺失或无效")
	}
	before, err := captureNATOriginLocal(paths)
	if err != nil {
		return err
	}
	if _, err := validateNATOriginDropIn(paths, before.DropIn); err != nil {
		return err
	}
	if _, err := parseNATOriginEnvironment(before.Environment.Data); err != nil {
		return err
	}
	if err := ensureNATOriginDirectory(paths.Dir); err != nil {
		return err
	}
	if err := ensureNATOriginServiceDirectory(filepath.Dir(paths.DropIn)); err != nil {
		return err
	}
	environment := fmt.Appendf(nil, "DUN_NAT_GATEWAY=%s\nDUN_ORIGIN_TOKEN=%s\nDUN_ORIGIN_TLS_CERT=%s\nDUN_ORIGIN_TLS_KEY=%s\n", ip, token, paths.Cert, paths.Key)
	for _, file := range []struct {
		path string
		data []byte
		mode os.FileMode
		prev natOriginLocalFile
	}{
		{paths.Cert, cert, 0600, before.Cert},
		{paths.Key, key, 0600, before.Key},
		{paths.Environment, environment, 0600, before.Environment},
	} {
		if !file.prev.Present || file.prev.Mode != file.mode || !bytes.Equal(file.prev.Data, file.data) {
			if err := writeNATOriginFile(file.path, file.data, file.mode); err != nil {
				return err
			}
		}
	}
	hook := natOriginInstalledDropIn(paths, before.DropIn)
	if !natOriginLocalFilesEqual(hook, before.DropIn) {
		return writeNATOriginFile(paths.DropIn, hook.Data, hook.Mode)
	}
	return nil
}

func restoreNATOriginLocal(paths natOriginLocalPaths, snapshot *natOriginLocalSnapshot) error {
	if paths.Manager == "openrc" {
		current, err := readNATOriginFile(paths.DropIn, false)
		if err != nil {
			return err
		}
		installed := natOriginInstalledDropIn(paths, snapshot.DropIn)
		if !natOriginLocalFilesEqual(current, snapshot.DropIn) && !natOriginLocalFilesEqual(current, installed) {
			return errors.New("OpenRC 配置在启用 NAT 回源后已被修改，自动恢复不会覆盖")
		}
	}
	var restoreErr error
	for _, entry := range []struct {
		path string
		file natOriginLocalFile
	}{
		{paths.Cert, snapshot.Cert}, {paths.Key, snapshot.Key},
		{paths.Environment, snapshot.Environment}, {paths.DropIn, snapshot.DropIn},
	} {
		if entry.file.Present {
			restoreErr = errors.Join(restoreErr, writeNATOriginFile(entry.path, entry.file.Data, entry.file.Mode))
		} else {
			restoreErr = errors.Join(restoreErr, removeNATOriginFile(entry.path))
		}
	}
	return restoreErr
}

func natOriginLocalFilesEqual(a, b natOriginLocalFile) bool {
	return a.Present == b.Present && a.Mode == b.Mode && bytes.Equal(a.Data, b.Data)
}

func checkNATOriginDirectory(dir string, private bool) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || !natOriginFileOwnedByCurrentUser(info) || info.Mode().Perm()&0022 != 0 {
		return false, fmt.Errorf("%s 必须是由当前用户拥有且仅其可写的常规目录", dir)
	}
	if private && info.Mode().Perm() != 0700 {
		return false, fmt.Errorf("%s 的权限必须为 0700", dir)
	}
	return true, nil
}

func ensureNATOriginDirectory(dir string) error {
	exists, err := checkNATOriginDirectory(dir, true)
	if err != nil || exists {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if _, err := checkNATOriginDirectory(dir, true); err != nil {
		return err
	}
	return syncNATOriginDirectory(filepath.Dir(dir))
}

func ensureNATOriginServiceDirectory(dir string) error {
	exists, err := checkNATOriginDirectory(dir, false)
	if err != nil || exists {
		return err
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		return err
	}
	return syncNATOriginDirectory(filepath.Dir(dir))
}

func writeNATOriginFile(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".nat-origin-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(mode); err != nil {
		file.Close()
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	return syncNATOriginDirectory(filepath.Dir(path))
}

func removeNATOriginFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !natOriginFileOwnedByCurrentUser(info) {
		return fmt.Errorf("%s 并非当前用户拥有的常规文件，未移除", path)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncNATOriginDirectory(filepath.Dir(path))
}

func syncNATOriginDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func natOriginRoots() (*x509.CertPool, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(natOriginECCRoot)) || !roots.AppendCertsFromPEM([]byte(natOriginRSARoot)) {
		return nil, errors.New("Cloudflare Origin CA 根证书不可用")
	}
	return roots, nil
}

// https://developers.cloudflare.com/ssl/origin-configuration/origin-ca/#cloudflare-origin-ca-root-certificate
const natOriginECCRoot = `-----BEGIN CERTIFICATE-----
MIICiTCCAi6gAwIBAgIUXZP3MWb8MKwBE1Qbawsp1sfA/Y4wCgYIKoZIzj0EAwIw
gY8xCzAJBgNVBAYTAlVTMRMwEQYDVQQIEwpDYWxpZm9ybmlhMRYwFAYDVQQHEw1T
YW4gRnJhbmNpc2NvMRkwFwYDVQQKExBDbG91ZEZsYXJlLCBJbmMuMTgwNgYDVQQL
Ey9DbG91ZEZsYXJlIE9yaWdpbiBTU0wgRUNDIENlcnRpZmljYXRlIEF1dGhvcml0
eTAeFw0xOTA4MjMyMTA4MDBaFw0yOTA4MTUxNzAwMDBaMIGPMQswCQYDVQQGEwJV
UzETMBEGA1UECBMKQ2FsaWZvcm5pYTEWMBQGA1UEBxMNU2FuIEZyYW5jaXNjbzEZ
MBcGA1UEChMQQ2xvdWRGbGFyZSwgSW5jLjE4MDYGA1UECxMvQ2xvdWRGbGFyZSBP
cmlnaW4gU1NMIEVDQyBDZXJ0aWZpY2F0ZSBBdXRob3JpdHkwWTATBgcqhkjOPQIB
BggqhkjOPQMBBwNCAASR+sGALuaGshnUbcxKry+0LEXZ4NY6JUAtSeA6g87K3jaA
xpIg9G50PokpfWkhbarLfpcZu0UAoYy2su0EhN7wo2YwZDAOBgNVHQ8BAf8EBAMC
AQYwEgYDVR0TAQH/BAgwBgEB/wIBAjAdBgNVHQ4EFgQUhTBdOypw1O3VkmcH/es5
tBoOOKcwHwYDVR0jBBgwFoAUhTBdOypw1O3VkmcH/es5tBoOOKcwCgYIKoZIzj0E
AwIDSQAwRgIhAKilfntP2ILGZjwajktkBtXE1pB4Y/fjAfLkIRUzrI15AiEA5UCL
XYZZ9m2c3fKwIenMMojL1eqydsgqj/wK4p5kagQ=
-----END CERTIFICATE-----`

const natOriginRSARoot = `-----BEGIN CERTIFICATE-----
MIIEADCCAuigAwIBAgIID+rOSdTGfGcwDQYJKoZIhvcNAQELBQAwgYsxCzAJBgNV
BAYTAlVTMRkwFwYDVQQKExBDbG91ZEZsYXJlLCBJbmMuMTQwMgYDVQQLEytDbG91
ZEZsYXJlIE9yaWdpbiBTU0wgQ2VydGlmaWNhdGUgQXV0aG9yaXR5MRYwFAYDVQQH
Ew1TYW4gRnJhbmNpc2NvMRMwEQYDVQQIEwpDYWxpZm9ybmlhMB4XDTE5MDgyMzIx
MDgwMFoXDTI5MDgxNTE3MDAwMFowgYsxCzAJBgNVBAYTAlVTMRkwFwYDVQQKExBD
bG91ZEZsYXJlLCBJbmMuMTQwMgYDVQQLEytDbG91ZEZsYXJlIE9yaWdpbiBTU0wg
Q2VydGlmaWNhdGUgQXV0aG9yaXR5MRYwFAYDVQQHEw1TYW4gRnJhbmNpc2NvMRMw
EQYDVQQIEwpDYWxpZm9ybmlhMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKC
AQEAwEiVZ/UoQpHmFsHvk5isBxRehukP8DG9JhFev3WZtG76WoTthvLJFRKFCHXm
V6Z5/66Z4S09mgsUuFwvJzMnE6Ej6yIsYNCb9r9QORa8BdhrkNn6kdTly3mdnykb
OomnwbUfLlExVgNdlP0XoRoeMwbQ4598foiHblO2B/LKuNfJzAMfS7oZe34b+vLB
yrP/1bgCSLdc1AxQc1AC0EsQQhgcyTJNgnG4va1c7ogPlwKyhbDyZ4e59N5lbYPJ
SmXI/cAe3jXj1FBLJZkwnoDKe0v13xeF+nF32smSH0qB7aJX2tBMW4TWtFPmzs5I
lwrFSySWAdwYdgxw180yKU0dvwIDAQABo2YwZDAOBgNVHQ8BAf8EBAMCAQYwEgYD
VR0TAQH/BAgwBgEB/wIBAjAdBgNVHQ4EFgQUJOhTV118NECHqeuU27rhFnj8KaQw
HwYDVR0jBBgwFoAUJOhTV118NECHqeuU27rhFnj8KaQwDQYJKoZIhvcNAQELBQAD
ggEBAHwOf9Ur1l0Ar5vFE6PNrZWrDfQIMyEfdgSKofCdTckbqXNTiXdgbHs+TWoQ
wAB0pfJDAHJDXOTCWRyTeXOseeOi5Btj5CnEuw3P0oXqdqevM1/+uWp0CM35zgZ8
VD4aITxity0djzE6Qnx3Syzz+ZkoBgTnNum7d9A66/V636x4vTeqbZFBr9erJzgz
hhurjcoacvRNhnjtDRM0dPeiCJ50CP3wEYuvUzDHUaowOsnLCjQIkWbR7Ni6KEIk
MOz2U0OBSif3FTkhCgZWQKOOLo1P42jHC3ssUZAtVNXrCk3fw9/E15k8NPkBazZ6
0iykLhH1trywrKRMVw67F44IE8Y=
-----END CERTIFICATE-----`
