package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	userAPIHTTPSPath            = baseDir + "/user-api-https.json"
	userAPIHTTPSMarker          = "X-Dun-Management-Transport"
	userAPIHTTPSConnectionLimit = 16
)

type userAPIHTTPSConfig struct {
	Listen   string `json:"listen"`
	Host     string `json:"host"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
	CAFile   string `json:"ca_file,omitempty"`
}

func loadUserAPIHTTPSConfig() (*userAPIHTTPSConfig, error) {
	return readUserAPIHTTPSConfig(userAPIHTTPSPath)
}

func readUserAPIHTTPSConfig(path string) (*userAPIHTTPSConfig, error) {
	f, info, err := openUpgradeRegular(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("无法安全读取独立 HTTPS API 配置")
	}
	defer f.Close()
	if !natOriginFileOwnedByCurrentUser(info) || info.Mode().Perm() != 0600 || info.Size() > 16<<10 {
		return nil, errors.New("独立 HTTPS API 配置应为当前服务用户拥有的 0600 文件，最大 16 KiB")
	}
	var cfg *userAPIHTTPSConfig
	decoder := json.NewDecoder(io.LimitReader(f, 16<<10+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil || cfg == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("独立 HTTPS API 配置 JSON 无效")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (cfg *userAPIHTTPSConfig) validate() error {
	bind, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil || bind.Port() == 0 || bind.Addr().Zone() != "" || bind.Addr().IsMulticast() || bind.Addr().Is4In6() {
		return errors.New("独立 HTTPS API 的 listen 必须是明确的数字 IP 地址和非零端口")
	}
	if ip, err := netip.ParseAddr(cfg.Host); err == nil {
		if ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.Is4In6() {
			return errors.New("独立 HTTPS API 的 host 必须是证书支持的 FQDN 或 IP 地址")
		}
	} else if !validNATOriginHostname(cfg.Host) {
		return errors.New("独立 HTTPS API 的 host 必须是证书支持的 FQDN 或 IP 地址")
	}
	if !filepath.IsAbs(cfg.CertFile) || !filepath.IsAbs(cfg.KeyFile) || (cfg.CAFile != "" && !filepath.IsAbs(cfg.CAFile)) {
		return errors.New("独立 HTTPS API 的证书、私钥和可选 CA 文件必须使用绝对路径")
	}
	return nil
}

func (cfg *userAPIHTTPSConfig) url() string {
	bind, _ := netip.ParseAddrPort(cfg.Listen)
	authority := net.JoinHostPort(cfg.Host, strconv.Itoa(int(bind.Port())))
	if bind.Port() == 443 {
		authority = strings.TrimSuffix(authority, ":443")
	}
	return "https://" + authority
}

func readUserAPIHTTPSPEM(path string, private bool, limit int64) ([]byte, error) {
	// Resolve legitimate ACME rotation links, then verify the resolved location
	// and open the regular file without following replacement symbolic links.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	f, info, err := openUpgradeRegular(resolved)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > limit || (private && info.Mode().Perm()&0007 != 0) {
		return nil, errors.New("证书文件大小或私钥权限不正确")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("无法读取有效的证书文件")
	}
	return data, nil
}

func (cfg *userAPIHTTPSConfig) certificate() (tls.Certificate, *x509.CertPool, error) {
	if err := cfg.validate(); err != nil {
		return tls.Certificate{}, nil, err
	}
	certPEM, err := readUserAPIHTTPSPEM(cfg.CertFile, false, 256<<10)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("无法安全读取独立 HTTPS API 证书")
	}
	keyPEM, err := readUserAPIHTTPSPEM(cfg.KeyFile, true, 64<<10)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("无法安全读取独立 HTTPS API 私钥")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("独立 HTTPS API 证书或私钥格式无效或不匹配")
	}
	if pair.Leaf == nil {
		pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
	}
	if err != nil || pair.Leaf.IsCA {
		return tls.Certificate{}, nil, errors.New("独立 HTTPS API 没有有效的服务器证书")
	}
	var roots *x509.CertPool
	if cfg.CAFile != "" {
		caPEM, err := readUserAPIHTTPSPEM(cfg.CAFile, false, 512<<10)
		roots = x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(caPEM) {
			return tls.Certificate{}, nil, errors.New("无法安全读取独立 HTTPS API 的 CA 文件")
		}
	}
	intermediates := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return tls.Certificate{}, nil, errors.New("独立 HTTPS API 证书链格式无效")
		}
		intermediates.AddCert(cert)
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{DNSName: cfg.Host, Roots: roots, Intermediates: intermediates}); err != nil {
		return tls.Certificate{}, nil, errors.New("独立 HTTPS API 证书验证失败，请核对主机名、有效期和信任链")
	}
	return pair, roots, nil
}

func (cfg *userAPIHTTPSConfig) acceptsSNI(name string) bool {
	if _, err := netip.ParseAddr(cfg.Host); err == nil {
		// TLS clients omit the SNI extension for IP literals.
		return name == "" || sameUserAPIHTTPSHost(cfg.Host, name)
	}
	return strings.EqualFold(name, cfg.Host)
}

func sameUserAPIHTTPSHost(expected, actual string) bool {
	if want, err := netip.ParseAddr(expected); err == nil {
		got, err := netip.ParseAddr(actual)
		return err == nil && got == want
	}
	return strings.EqualFold(expected, actual)
}

func (cfg *userAPIHTTPSConfig) acceptsHost(authority string) bool {
	if host, port, err := net.SplitHostPort(authority); err == nil {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return false
		}
		authority = host
	} else if strings.HasPrefix(authority, "[") && strings.HasSuffix(authority, "]") {
		authority = authority[1 : len(authority)-1]
		if ip, err := netip.ParseAddr(authority); err != nil || !ip.Is6() {
			return false
		}
	}
	return sameUserAPIHTTPSHost(cfg.Host, authority)
}

func (cfg *userAPIHTTPSConfig) server(api *userAPIHandler) (*http.Server, error) {
	pair, _, err := cfg.certificate()
	if err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Server{
		Handler: cfg.handler(api),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				if !cfg.acceptsSNI(hello.ServerName) {
					return nil, errors.New("独立 HTTPS API 主机名不匹配")
				}
				return &pair, nil
			},
		},
		Protocols:         protocols,
		ErrorLog:          quietLog,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       5 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}, nil
}

func (cfg *userAPIHTTPSConfig) handler(api *userAPIHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || !cfg.acceptsSNI(r.TLS.ServerName) || !cfg.acceptsHost(r.Host) || r.URL.IsAbs() || r.URL.Path != userAPIPath || r.URL.EscapedPath() != userAPIPath {
			userAPIUnavailable(w)
			return
		}
		w.Header().Set(userAPIHTTPSMarker, "standalone")
		api.ServeHTTP(w, r)
	})
}

func (cfg *userAPIHTTPSConfig) serve(api *userAPIHandler) error {
	server, err := cfg.server(api)
	if err != nil {
		return err
	}
	addr, _ := netip.ParseAddrPort(cfg.Listen)
	network := "tcp4"
	if addr.Addr().Is6() {
		network = "tcp6"
	}
	listener, err := net.Listen(network, cfg.Listen)
	if err != nil {
		return errors.New("无法绑定独立 HTTPS API 的 TCP 地址，请检查端口占用和监听地址")
	}
	return server.ServeTLS(limitUserAPIHTTPSListener(listener, userAPIHTTPSConnectionLimit), "", "")
}

func (cfg *userAPIHTTPSConfig) verify() error {
	pair, roots, err := cfg.certificate()
	if err != nil {
		return err
	}
	bind, _ := netip.ParseAddrPort(cfg.Listen)
	dialAddress := bind.String()
	if bind.Addr().IsUnspecified() {
		loopback := "127.0.0.1"
		if bind.Addr().Is6() {
			loopback = "::1"
		}
		dialAddress = net.JoinHostPort(loopback, strconv.Itoa(int(bind.Port())))
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, dialAddress)
		},
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{ServerName: cfg.Host, RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Post(cfg.url()+userAPIPath, "application/json", http.NoBody)
	if err != nil {
		return errors.New("独立 HTTPS API 本地握手失败，请检查 dun 服务、监听地址和证书")
	}
	resp.Body.Close()
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 || !bytes.Equal(resp.TLS.PeerCertificates[0].Raw, pair.Certificate[0]) ||
		resp.Header.Get(userAPIHTTPSMarker) != "standalone" || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusNotFound) {
		return errors.New("独立 HTTPS API 本地验证失败，请确认监听器已加载当前配置并保护管理路由")
	}
	return nil
}

type userAPIHTTPSListener struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}

func limitUserAPIHTTPSListener(listener net.Listener, limit int) *userAPIHTTPSListener {
	return &userAPIHTTPSListener{Listener: listener, slots: make(chan struct{}, limit), done: make(chan struct{})}
}

func (l *userAPIHTTPSListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &userAPIHTTPSConnection{Conn: conn, release: func() { <-l.slots }}, nil
}

func (l *userAPIHTTPSListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type userAPIHTTPSConnection struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *userAPIHTTPSConnection) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}
