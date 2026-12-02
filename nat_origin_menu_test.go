package main

import (
	"bufio"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMainMenuNATDispatchWithoutInitialization(t *testing.T) {
	var checks, initializations int
	nat := &natOriginMenuUI{
		read: func(*State) natOriginMenuStatus {
			return natOriginMenuStatus{Label: natOriginMenuEnabled, Certificate: "有效"}
		},
		command: func(args []string) error {
			if !reflect.DeepEqual(args, []string{"status"}) {
				t.Errorf("unexpected command %v", args)
			}
			checks++
			return nil
		},
	}
	stdout, stderr := runNATMenuTest(t, "99\n19\n6\n22\n2\n5\n22\n0\n23\n11\nq\n", func() {
		menu(&State{}, func() *State {
			initializations++
			return &State{}
		}, nat)
	})
	if initializations != 0 || checks != 1 {
		t.Fatalf("main menu initialized %d times and ran %d explicit checks", initializations, checks)
	}
	legacy := strings.Index(stdout, "21. 出站分流")
	entry := strings.Index(stdout, "22. Cloudflare NAT 回源管理")
	users := strings.Index(stdout, "23. 用户管理")
	exit := strings.Index(stdout, "0. 退出")
	if legacy < 0 || entry <= legacy || users <= entry || exit <= users || !strings.Contains(stdout, "[已启用]") {
		t.Fatal("NAT and user management should follow the original entries and precede exit")
	}
	if strings.Count(stderr, "5. 返回主菜单") != 3 || !strings.Contains(stderr, "Cloudflare 预检通过") {
		t.Fatalf("submenu did not loop after checking or return on both return choices: %q", stderr)
	}
	if !strings.Contains(stderr, "远程 API 管理") {
		t.Fatal("option 23 did not open the user management submenu")
	}
	if !strings.Contains(stderr, "dun-helper 升级") || !strings.Contains(stderr, "更新至指定版本") {
		t.Fatal("option 19 did not open the distribution upgrade submenu")
	}
}

func TestMainMenuInitializesWhenUsingOriginalEntry(t *testing.T) {
	var initializations int
	nat := &natOriginMenuUI{read: func(*State) natOriginMenuStatus {
		return natOriginMenuStatus{Label: natOriginMenuDisabled}
	}}
	_, stderr := runNATMenuTest(t, "21\n0\n21\n0\n0\n", func() {
		menu(&State{}, func() *State {
			initializations++
			return &State{}
		}, nat)
	})
	if initializations != 1 || strings.Count(stderr, "添加 WARP") < 2 {
		t.Fatalf("legacy option was not initialized once and shown twice: %d", initializations)
	}
}

func TestNATMenuValidatesAndConfirmsChanges(t *testing.T) {
	var calls [][]string
	nat := &natOriginMenuUI{
		read: func(*State) natOriginMenuStatus {
			return natOriginMenuStatus{Label: natOriginMenuDisabled, Certificate: "未配置"}
		},
		checkSetup: func(*State) error { return nil },
		command: func(args []string) error {
			calls = append(calls, args)
			if args[0] == "setup" {
				return errors.New("测试配置失败，已恢复")
			}
			return nil
		},
	}
	input := "typo\n1\n192.0.2.0/24\n0\n1\n192.0.2.1\nn\n1\n::ffff:192.0.2.1\ny\n3\nn\n4\nn\n3\ny\n4\ny\n5\n"
	_, stderr := runNATMenuTest(t, input, func() { nat.run(&State{WS: &WS{Port: 7443}}) })
	want := [][]string{{"setup", "--gateway", "192.0.2.1"}, {"rotate"}, {"disable"}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("invalid or cancelled input invoked commands: %v", calls)
	}
	for _, fragment := range []string{"输入列表里的序号", "有效的单个 IP", "sport = :7443", "实际观测到的对端", "测试配置失败，已恢复"} {
		if !strings.Contains(stderr, fragment) {
			t.Errorf("missing prompt or error %q", fragment)
		}
	}
}

func TestNATMenuDisplaysSeparateLocalAndHealthState(t *testing.T) {
	status := natOriginMenuStatus{Label: natOriginMenuEnabled, Host: "ws.example.org", Gateway: netip.MustParseAddr("192.0.2.1"),
		Managed: true, Certificate: "有效", ExpiresAt: time.Date(2090, 4, 12, 12, 0, 0, 0, time.Local)}
	var checks int
	nat := &natOriginMenuUI{
		read: func(*State) natOriginMenuStatus { return status },
		checkSetup: func(*State) error {
			return errors.New("测试缺少凭据")
		},
		command: func(args []string) error {
			if !reflect.DeepEqual(args, []string{"status"}) {
				t.Fatalf("unexpected command %v", args)
			}
			checks++
			if checks == 2 {
				return errors.New("测试握手失败")
			}
			return nil
		},
	}
	_, stderr := runNATMenuTest(t, "1\n2\n2\n5\n", func() { nat.run(&State{}) })
	for _, fragment := range []string{"[已启用]", "ws.example.org", "192.0.2.1", "2090-04-12", "本次菜单会话尚未检查", "要求 Full (strict)，待健康检查核验", "Full (strict)（上次健康检查已核验）", "WebSocket 101", "测试缺少凭据", "测试握手失败", "未通过"} {
		if !strings.Contains(stderr, fragment) {
			t.Errorf("missing local/health output %q", fragment)
		}
	}
	if checks != 2 || nat.last.strict {
		t.Errorf("failed health check should clear strict verification, checks=%d", checks)
	}
}

func runNATMenuTest(t *testing.T, input string, run func()) (stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	errOut, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer errOut.Close()
	oldIn, oldOut, oldErr := in, os.Stdout, os.Stderr
	defer func() { in, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()
	in, os.Stdout, os.Stderr = bufio.NewReader(strings.NewReader(input)), out, errOut
	run()
	outData, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	errData, err := os.ReadFile(errOut.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(outData), string(errData)
}
