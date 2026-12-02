package main

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"
)

func TestNSHint(t *testing.T) {
	cf := []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"}
	notFound := func(string) ([]string, error) { return nil, &net.DNSError{Err: "no such host", IsNotFound: true} }
	cases := []struct {
		name   string
		lookup func(string) ([]string, error)
		want   string
	}{
		{"已委托给 CF", func(string) ([]string, error) { return []string{"ADA.ns.cloudflare.com", "bob.ns.cloudflare.com"}, nil }, ""},
		{"NS 在别家", func(string) ([]string, error) { return []string{"ns1.ipv64.net", "ns2.ipv64.net"}, nil }, "公网查到 a.ipv64.net 的 NS 是 ns1.ipv64.net"},
		{"上一级没委托", notFound, "公网查不到 a.ipv64.net 的 NS 记录"},
		{"查询超时不乱下结论", func(string) ([]string, error) { return nil, errors.New("i/o timeout") }, ""},
	}
	for _, c := range cases {
		got := nsHint("a.ipv64.net", cf, c.lookup)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: 得到 %q", c.name, got)
		}
	}
	if nsHint("a.ipv64.net", nil, notFound) != "" {
		t.Error("不知道 CF 的 NS 时不该提示")
	}
}

// 真查一次公网，确认没委托的子域名会被当成查不到；离线环境用 DUN_NET_TEST 打开
func TestPublicNSLive(t *testing.T) {
	if os.Getenv("DUN_NET_TEST") == "" {
		t.Skip("DUN_NET_TEST 没开")
	}
	_, err := publicNS("dun-probe-none.ipv64.net")
	var de *net.DNSError
	if !errors.As(err, &de) || !de.IsNotFound {
		t.Fatalf("没委托的子域名应当查不到，得到 %v", err)
	}
	ns, err := publicNS("joeyblog.tech")
	if err != nil || len(ns) == 0 || !strings.HasSuffix(ns[0], ".ns.cloudflare.com") {
		t.Fatalf("joeyblog.tech 应当是 CF 的 NS，得到 %v %v", ns, err)
	}
}

func TestSubMoved(t *testing.T) {
	st := &State{Token: "tok", TLS: &TLSHost{Host: "n.example.com"}, Reality: &Reality{Port: 443, PubPort: 443}}
	old := subBase(st)
	if subMoved(st, old) {
		t.Fatal("没变不该提示")
	}
	st.Reality.Port, st.Reality.PubPort = 8443, 8443
	if !subMoved(st, old) || subBase(st) != "https://n.example.com:8443/tok" {
		t.Fatalf("Reality 改端口后订阅地址应当变成带 8443 的，得到 %s", subBase(st))
	}
	st.WS = &WS{Host: "w.example.com"}
	old = subBase(st)
	st.Reality.PubPort = 9443
	if subMoved(st, old) {
		t.Fatal("装了 CF WS 时订阅走 CF 域名，改 Reality 端口不该提示")
	}
}
