package main

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func verifyNATOriginTLS(st *State, config *tls.Config) error {
	if st == nil || st.WS == nil || st.WS.Host == "" || st.WS.Port < 1 || st.WS.Port > 65535 || config == nil {
		return errors.New("WS 回源监听配置不完整")
	}
	probeConfig := config.Clone()
	probeConfig.ServerName = st.WS.Host
	probeConfig.MinVersion = tls.VersionTLS12
	probeConfig.NextProtos = []string{"http/1.1"}
	probeConfig.InsecureSkipVerify = false
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(st.WS.Port))
	conn, err := (&tls.Dialer{Config: probeConfig}).DialContext(ctx, "tcp", addr)
	if err != nil {
		var hostname x509.HostnameError
		var invalid x509.CertificateInvalidError
		var authority x509.UnknownAuthorityError
		switch {
		case errors.As(err, &hostname):
			return errors.New("本地 HTTPS 回源证书不覆盖 WS 主机名")
		case errors.As(err, &invalid), errors.As(err, &authority):
			return errors.New("本地 HTTPS 回源证书无效或信任链验证失败")
		default:
			return errors.New("本地 WS 端口的 HTTPS 握手失败，请检查 dun.service 和监听协议")
		}
	}
	defer conn.Close()
	if conn.(*tls.Conn).ConnectionState().NegotiatedProtocol != "http/1.1" {
		return errors.New("本地 HTTPS 回源未协商 WebSocket 所需的 HTTP/1.1")
	}
	return nil
}

func verifyNATOriginPublic(st *State) error {
	if st == nil || st.WS == nil || !validNATOriginHostname(st.WS.Host) || !strings.HasPrefix(st.WS.Path, "/") {
		return errors.New("无法检测 Cloudflare 回源，WS 主机名或路径无效")
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{
		Protocols:             protocols,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	defer transport.CloseIdleConnections()
	return probeNATOriginPublic(transport, url.URL{Scheme: "https", Host: st.WS.Host}, st.WS.Path)
}

func probeNATOriginPublic(transport http.RoundTripper, target url.URL, path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	defer cancel()

	// Separate per-request randomness for the cache-busting query and WebSocket challenge.
	var random [24]byte
	_, _ = rand.Read(random[:])
	page := target
	page.Path = "/"
	page.RawQuery = "dun-origin-check=" + hex.EncodeToString(random[:8])
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, page.String(), nil)
	if err != nil {
		return errors.New("无法构建 Cloudflare HTTPS 检测请求")
	}
	req.Header.Set("Cache-Control", "no-cache, no-store")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return errors.New("Cloudflare HTTPS 页面检测失败，请检查 DNS、边缘证书和网络")
	}
	resp.Body.Close()
	if resp.Header.Get("CF-Ray") == "" {
		return errors.New("HTTPS 页面响应缺少 Cloudflare CF-Ray 标识，请检查 DNS 代理")
	}
	// The disguise site can legitimately return a redirect or error of its own.
	if resp.StatusCode >= 520 && resp.StatusCode <= 530 {
		return fmt.Errorf("Cloudflare HTTPS 页面检测返回 HTTP %d，请检查回源端口、TLS 和认证规则", resp.StatusCode)
	}

	target.Path = path
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return errors.New("无法构建 Cloudflare WebSocket 检测请求")
	}
	challenge := base64.StdEncoding.EncodeToString(random[8:])
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", challenge)
	req.Header.Set("Sec-WebSocket-Version", "13")
	// A successful NAT-origin upgrade also checks that Cloudflare replaces the client value.
	req.Header.Set(originAuthHeader, "dun-invalid-probe")
	resp, err = transport.RoundTrip(req)
	if err != nil {
		return errors.New("Cloudflare WebSocket 握手请求失败，请检查公网连通性和回源规则")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("Cloudflare WebSocket 握手返回 HTTP %d，需要 HTTP 101", resp.StatusCode)
	}
	if resp.Header.Get("CF-Ray") == "" {
		return errors.New("WebSocket 握手响应缺少 Cloudflare CF-Ray 标识")
	}
	return checkNATOriginUpgrade(resp, challenge)
}

func checkNATOriginUpgrade(resp *http.Response, challenge string) error {
	connectionUpgrade := false
	for _, line := range resp.Header.Values("Connection") {
		for token := range strings.SplitSeq(line, ",") {
			connectionUpgrade = connectionUpgrade || strings.EqualFold(strings.TrimSpace(token), "upgrade")
		}
	}
	protocol := resp.Header.Values("Upgrade")
	if !connectionUpgrade || len(protocol) != 1 || !strings.EqualFold(protocol[0], "websocket") {
		return errors.New("HTTP 101 缺少有效的 WebSocket 升级响应头")
	}
	// RFC 6455 defines SHA-1 for the WebSocket handshake response.
	accept := sha1.Sum([]byte(challenge + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	values := resp.Header.Values("Sec-WebSocket-Accept")
	if len(values) != 1 || values[0] != base64.StdEncoding.EncodeToString(accept[:]) {
		return errors.New("HTTP 101 的 WebSocket 握手校验值无效")
	}
	return nil
}
