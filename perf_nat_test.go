package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Reproduce transport and auth with go test -run '^$' -bench '^BenchmarkNATOrigin(Authentication|Transport)$' -benchmem -count 5.
// Reproduce the live heap with go test -run '^$' -bench '^BenchmarkNATOriginWebSocketHeap$' -benchtime=3x -count 5.
// All connections are on loopback. The baseline simulates a Cloudflare peer
// by setting RemoteAddr in a test wrapper around the production HTTP handler.
func BenchmarkNATOriginAuthentication(b *testing.B) {
	const host = "ws.example.org"
	nat := &natOrigin{gateway: netip.MustParseAddr("192.0.2.1"), token: natTestToken}
	request := httptest.NewRequest(http.MethodGet, "https://"+host+"/ws-test", nil)
	request.Header.Set(originAuthHeader, natTestToken)
	b.Run("CloudflarePeer", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !isCFIP("173.245.48.1") {
				b.Fatal("test Cloudflare peer was denied")
			}
		}
	})
	b.Run("NATGatewayAndHeader", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if isCFIP("192.0.2.1") || !nat.allows(request, "192.0.2.1", host) {
				b.Fatal("test NAT peer was denied")
			}
		}
	})
}

func BenchmarkNATOriginTransport(b *testing.B) {
	const host = "ws.example.org"
	backend := httptest.NewServer(http.HandlerFunc(natPerfBackend))
	b.Cleanup(backend.Close)
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	inner, err := strconv.Atoi(port)
	if err != nil {
		b.Fatal(err)
	}
	st := &State{WS: &WS{Host: host, Path: "/ws-test", Inner: inner}}
	cert, ca := natPerfCertificate(b, host)
	nat := &natOrigin{gateway: netip.MustParseAddr("127.0.0.1"), token: natTestToken, cert: cert}
	for _, mode := range []struct {
		name string
		tls  bool
		nat  bool
	}{
		{"CF_HTTP", false, false},
		{"CF_HTTPS", true, false},
		{"NAT_HTTPS", true, true},
	} {
		b.Run(mode.name, func(b *testing.B) {
			var config *natOrigin
			if mode.tls {
				config = nat
			}
			origin := natPerfServer(b, st, config, !mode.nat)

			for _, work := range []struct {
				name     string
				fresh    bool
				resume   bool
				upgrade  bool
				echoSize int
			}{
				{"RequestKeepalive", false, false, false, 0},
				{"RequestFresh", true, false, false, 0},
				{"RequestResumeTLS13", true, true, false, 0},
				{"WebSocketUpgrade", true, false, true, 0},
				{"WebSocketEcho256B", false, false, true, 256},
				{"WebSocketEcho32KiB", false, false, true, 32 * 1024},
				{"WebSocketEcho1MiB", false, false, true, 1024 * 1024},
			} {
				if work.resume && !mode.tls {
					continue
				}
				b.Run(work.name, func(b *testing.B) {
					transport := &http.Transport{
						DisableKeepAlives: work.fresh,
						TLSClientConfig:   &tls.Config{RootCAs: ca, ServerName: host, MinVersion: tls.VersionTLS13},
					}
					if work.resume {
						transport.TLSClientConfig.ClientSessionCache = tls.NewLRUClientSessionCache(1)
					}
					b.Cleanup(transport.CloseIdleConnections)
					client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
					request, err := http.NewRequest(http.MethodGet, origin.URL+st.WS.Path, nil)
					if err != nil {
						b.Fatal(err)
					}
					request.Host = host
					if mode.nat {
						request.Header.Set(originAuthHeader, natTestToken)
					}
					if work.upgrade {
						request.Header.Set("Connection", "Upgrade")
						request.Header.Set("Upgrade", "websocket")
						request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
						request.Header.Set("Sec-WebSocket-Version", "13")
					}
					if work.echoSize != 0 {
						client.Timeout = 0
						natPerfWebSocketEcho(b, client, request, work.echoSize)
						return
					}
					natPerfRequests(b, client, request, work.upgrade, work.resume)
				})
			}
		})
	}
}

func BenchmarkNATOriginWebSocketHeap(b *testing.B) {
	const (
		host        = "ws.example.org"
		connections = 64
	)
	var stillOpen sync.WaitGroup
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, stream, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer connection.Close()
		if _, err := io.WriteString(stream, natPerfUpgradeResponse); err != nil {
			return
		}
		stillOpen.Add(1)
		defer stillOpen.Done()
		if stream.Flush() != nil {
			return
		}
		var byteRead [1]byte
		_, _ = stream.Read(byteRead[:]) // Wait for the proxy to close the tunnel.
	}))
	b.Cleanup(backend.Close)
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	inner, err := strconv.Atoi(port)
	if err != nil {
		b.Fatal(err)
	}
	st := &State{WS: &WS{Host: host, Path: "/ws-test", Inner: inner}}
	cert, ca := natPerfCertificate(b, host)
	nat := &natOrigin{gateway: netip.MustParseAddr("127.0.0.1"), token: natTestToken, cert: cert}
	for _, useTLS := range []bool{false, true} {
		name := "CF_HTTP"
		if useTLS {
			name = "NAT_HTTPS"
		}
		b.Run(name, func(b *testing.B) {
			var config *natOrigin
			if useTLS {
				config = nat
			}
			origin := natPerfServer(b, st, config, !useTLS)
			transport := &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: ca, ServerName: host, MinVersion: tls.VersionTLS13},
			}
			b.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport}
			request, err := http.NewRequest(http.MethodGet, origin.URL+st.WS.Path, nil)
			if err != nil {
				b.Fatal(err)
			}
			request.Host = host
			request.Header.Set("Connection", "Upgrade")
			request.Header.Set("Upgrade", "websocket")
			request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			request.Header.Set("Sec-WebSocket-Version", "13")
			if useTLS {
				request.Header.Set(originAuthHeader, natTestToken)
			}

			var liveB float64
			for b.Loop() {
				before := natPerfHeap()
				clients := make([]io.ReadCloser, 0, connections)
				for range connections {
					res, err := client.Do(request)
					if err != nil {
						for _, stream := range clients {
							stream.Close()
						}
						b.Fatal(err)
					}
					clients = append(clients, res.Body)
					if res.StatusCode != http.StatusSwitchingProtocols {
						for _, stream := range clients {
							stream.Close()
						}
						b.Fatal("synthetic WebSocket upgrade failed")
					}
				}
				liveB += float64(natPerfHeap()-before) / float64(connections)
				for _, stream := range clients {
					stream.Close()
				}
				stillOpen.Wait()
			}
			b.ReportMetric(liveB/float64(b.N), "live-B/conn")
		})
	}
}

func natPerfServer(b *testing.B, st *State, config *natOrigin, cloudflarePeer bool) *httptest.Server {
	b.Helper()
	server := wsOriginServer(st, config)
	if cloudflarePeer {
		handler := server.Handler
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = "173.245.48.1:1010"
			handler.ServeHTTP(w, r)
		})
	}
	origin := httptest.NewUnstartedServer(nil)
	origin.Config = server
	if config != nil {
		origin.TLS = server.TLSConfig
		origin.StartTLS()
	} else {
		origin.Start()
	}
	b.Cleanup(origin.Close)
	return origin
}

func natPerfHeap() int64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

func natPerfRequests(b *testing.B, c *http.Client, r *http.Request, upgrade, resume bool) {
	wantStatus := http.StatusNoContent
	if upgrade {
		wantStatus = http.StatusSwitchingProtocols
	}
	check := func(ctx context.Context) {
		res, err := c.Do(r.WithContext(ctx))
		if err != nil {
			b.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != wantStatus {
			b.Fatalf("got HTTP %d, want %d", res.StatusCode, wantStatus)
		}
	}
	// Establish the reusable connection or TLS ticket before timing.
	check(context.Background())
	var reused, handshakes, resumed atomic.Int64
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused {
				reused.Add(1)
			}
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			if err == nil {
				handshakes.Add(1)
			}
			if state.DidResume {
				resumed.Add(1)
			}
		},
	}
	ctx := httptrace.WithClientTrace(context.Background(), trace)
	b.ReportAllocs()
	beforeCPU := natPerfCPUTime(b)
	for b.Loop() {
		check(ctx)
	}
	b.ReportMetric(float64(natPerfCPUTime(b)-beforeCPU)/float64(b.N), "cpu-ns/op")
	b.ReportMetric(float64(reused.Load())/float64(b.N), "reused/op")
	b.ReportMetric(float64(handshakes.Load())/float64(b.N), "handshake/op")
	b.ReportMetric(float64(resumed.Load())/float64(b.N), "resumed/op")
	if resume && resumed.Load() != int64(b.N) {
		b.Fatal("not all TLS connections resumed a cached session")
	}
}

func natPerfWebSocketEcho(b *testing.B, c *http.Client, r *http.Request, size int) {
	res, err := c.Do(r)
	if err != nil {
		b.Fatal(err)
	}
	defer res.Body.Close()
	connection, ok := res.Body.(io.ReadWriteCloser)
	if !ok || res.StatusCode != http.StatusSwitchingProtocols {
		b.Fatalf("invalid WebSocket upgrade: HTTP %d", res.StatusCode)
	}
	payload := bytes.Repeat([]byte{0x42}, size)
	response := make([]byte, size)
	// The application upgrades and copies an opaque byte stream. Echo only
	// tests that transport and does not model sing-box or the VPN protocol.
	b.SetBytes(int64(size) * 2)
	b.ReportAllocs()
	beforeCPU := natPerfCPUTime(b)
	for b.Loop() {
		if _, err := connection.Write(payload); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(connection, response); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(natPerfCPUTime(b)-beforeCPU)/float64(b.N), "cpu-ns/op")
	if !bytes.Equal(response, payload) {
		b.Fatal("corrupt echoed payload")
	}
}

func natPerfCPUTime(b *testing.B) time.Duration {
	b.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		b.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

func natPerfBackend(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(originAuthHeader) != "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Header.Get("Upgrade") != "websocket" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	connection, stream, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer connection.Close()
	_, _ = io.WriteString(stream, natPerfUpgradeResponse)
	if stream.Flush() != nil {
		return
	}
	// Wrap the connection interfaces to exercise copying rather than a
	// platform-specific same-socket TCP splice in this synthetic backend.
	_, _ = io.Copy(struct{ io.Writer }{connection}, struct{ io.Reader }{stream})
}

const natPerfUpgradeResponse = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"

func natPerfCertificate(b *testing.B, host string) (tls.Certificate, *x509.CertPool) {
	b.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{host},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		b.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		b.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, roots
}
