package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNATOriginMenuStatusUnconfigured(t *testing.T) {
	paths := natOriginTestPaths(t)
	paths.Backup = filepath.Join(paths.Dir, "automation.json")
	status := readNATOriginMenuStatus(&State{}, paths)
	if status.Label != natOriginMenuDisabled || status.Managed || status.Certificate != "未配置" {
		t.Fatalf("unexpected unconfigured state: %v", status)
	}
	if _, err := os.Stat(paths.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reading status changed the filesystem: %v", err)
	}
}

func TestNATOriginMenuStatusReadsExistingAutomationWithoutChanges(t *testing.T) {
	const host = "ws.example.org"
	const zone = "example-zone"
	const gateway = "192.0.2.1"
	paths := natOriginTestPaths(t)
	paths.Backup = filepath.Join(paths.Dir, "automation.json")
	st := &State{Zone: &Zone{ID: zone}, WS: &WS{Host: host, Port: 8443, PubPort: 8443}}
	expiry := time.Now().Add(time.Hour).Truncate(time.Second)
	cert, key, roots := natOriginLocalTestCertificate(t, host, expiry)
	if err := installNATOriginLocal(paths, gateway, natTestToken, cert, key); err != nil {
		t.Fatal(err)
	}
	// Use the .3 journal format directly, independent of the current writer.
	backupBefore := []byte(`{"Host":"ws.example.org","Zone":"example-zone","Local":{},"Cloud":{"zone_id":"example-zone","host":"ws.example.org"},"CertificateID":"cert-id","LocalTouched":true,"SSLTouched":true,"HeaderTouched":true,"Active":true}`)
	if err := os.WriteFile(paths.Backup, backupBefore, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := captureNATOriginLocal(paths)
	if err != nil {
		t.Fatal(err)
	}
	inspect := func(_ natOriginLocalPaths, snapshot *natOriginLocalSnapshot, host string) (*natOriginExisting, error) {
		tlsConfig, err := verifyNATOriginCertificate(host, snapshot.Cert.Data, snapshot.Key.Data, roots, false)
		if err != nil {
			return nil, err
		}
		fields, err := parseNATOriginEnvironment(snapshot.Environment.Data)
		if err != nil {
			return nil, err
		}
		gateway, err := parseNATOriginGateway(fields["DUN_NAT_GATEWAY"])
		return &natOriginExisting{Gateway: gateway, Token: fields["DUN_ORIGIN_TOKEN"], TLS: tlsConfig}, err
	}
	status := readNATOriginMenuStatusWithInspector(st, paths, inspect)
	if status.Label != natOriginMenuEnabled || !status.Managed || status.Host != host || status.Gateway.String() != gateway || status.Certificate != "本地验证通过" || !status.ExpiresAt.Equal(expiry) {
		t.Fatalf("unexpected active status: %v", status)
	}
	after, err := captureNATOriginLocal(paths)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("existing local files changed while reading the status")
	}
	backupAfter, err := os.ReadFile(paths.Backup)
	if err != nil || !bytes.Equal(backupBefore, backupAfter) {
		t.Fatal("automation journal changed while reading the status")
	}
	journal, err := readNATOriginJournal(paths.Backup)
	if err != nil || journal == nil {
		t.Fatalf("cannot read the .3 journal: %v", err)
	}
	journal.Rotation = &natOriginLocalSnapshot{}
	if err := saveNATOriginJournal(paths.Backup, journal); err != nil {
		t.Fatal(err)
	}
	status = readNATOriginMenuStatusWithInspector(st, paths, inspect)
	if status.Label != natOriginMenuAbnormal || !status.Managed || !strings.Contains(status.Problem, "未完成") {
		t.Fatalf("interrupted transaction not reported: %v", status)
	}
	st.WS.Host = "other.example.org"
	status = readNATOriginMenuStatusWithInspector(st, paths, inspect)
	if status.Label != natOriginMenuAbnormal || !strings.Contains(status.Problem, "不匹配") {
		t.Fatalf("mismatched journal not reported: %v", status)
	}
	st.WS.Host = host
	if err := os.Remove(paths.Backup); err != nil {
		t.Fatal(err)
	}
	status = readNATOriginMenuStatusWithInspector(st, paths, inspect)
	if status.Label != natOriginMenuEnabled || status.Managed {
		t.Fatalf("manual configuration not distinguished: %v", status)
	}
	if err := os.Remove(paths.DropIn); err != nil {
		t.Fatal(err)
	}
	status = readNATOriginMenuStatusWithInspector(st, paths, inspect)
	if status.Label != natOriginMenuAbnormal || !strings.Contains(status.Problem, "systemd") {
		t.Fatalf("missing drop-in not detected: %v", status)
	}
}

func TestNATOriginMenuStatusShowsExpiredCertificate(t *testing.T) {
	const host = "ws.example.org"
	paths := natOriginTestPaths(t)
	paths.Backup = filepath.Join(paths.Dir, "automation.json")
	st := &State{Zone: &Zone{ID: "example-zone"}, WS: &WS{Host: host, Port: 8443, PubPort: 8443}}
	expiry := time.Now().Add(-time.Minute).Truncate(time.Second)
	cert, key, _ := natOriginLocalTestCertificate(t, host, expiry)
	if err := installNATOriginLocal(paths, "192.0.2.1", natTestToken, cert, key); err != nil {
		t.Fatal(err)
	}
	status := readNATOriginMenuStatus(st, paths)
	if status.Label != natOriginMenuAbnormal || status.Certificate != "已过期" || !status.ExpiresAt.Equal(expiry) || !status.Gateway.IsValid() {
		t.Fatalf("unexpected certificate expiry status: %v", status)
	}
	if strings.Contains(status.Problem, natTestToken) || strings.Contains(status.Problem, "PRIVATE KEY") {
		t.Fatal("certificate diagnostic exposed credentials")
	}
}
