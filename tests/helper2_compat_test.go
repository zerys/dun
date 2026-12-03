//go:build helper2_compat

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This fixture is copied into an archive of the original amd64 helper.2 code.
func TestHelper2DualArchRelease(t *testing.T) {
	const installedTag = "v1.1.6-helper.2"
	tag := os.Getenv("DUN_HELPER2_TARGET_TAG")
	dir := os.Getenv("DUN_HELPER2_ASSETS")
	target, err := parseUpgradeVersion(tag)
	if err != nil || !filepath.IsAbs(dir) {
		t.Fatalf("test requires a release tag and an absolute package directory: %v", err)
	}
	installed, err := parseUpgradeVersion(installedTag)
	if err != nil || target.compare(installed) <= 0 {
		t.Fatal("target must be newer than helper.2")
	}
	metadata := githubUpgradeRelease{TagName: tag, Prerelease: target.candidate != 0}
	byURL := make(map[string]githubUpgradeAsset)
	for _, name := range []string{"dun-linux-amd64", "dun-linux-arm64", "DUN-COMPAT.json", "install.sh", "SHA256SUMS"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, f)
		if err := errors.Join(copyErr, f.Close()); err != nil {
			t.Fatal(err)
		}
		asset := githubUpgradeAsset{Name: name, URL: upgradeDownloadBase + tag + "/" + name, State: "uploaded", Size: n, Digest: fmt.Sprintf("sha256:%x", h.Sum(nil))}
		byURL[asset.URL] = asset
		metadata.Assets = append(metadata.Assets, asset)
	}
	previous := githubUpgradeRelease{TagName: installedTag}
	for _, a := range metadata.Assets {
		if a.Name != "dun-linux-arm64" {
			a.URL = upgradeDownloadBase + installedTag + "/" + a.Name
			previous.Assets = append(previous.Assets, a)
		}
	}
	client := &http.Client{Transport: previousReleaseTransport(func(req *http.Request) (*http.Response, error) {
		endpoint := req.URL.String()
		switch endpoint {
		case upgradeReleaseAPI + "/tags/" + tag:
			return previousReleaseJSON(metadata)
		case upgradeReleaseAPI + "?per_page=30&page=1":
			return previousReleaseJSON([]githubUpgradeRelease{metadata, previous})
		}
		a, ok := byURL[endpoint]
		if !ok || (a.Name != upgradeBinaryAsset && a.Name != upgradeSumsAsset && a.Name != upgradeManifestAsset) {
			return nil, fmt.Errorf("helper.2 requested an unexpected asset: %s", endpoint)
		}
		f, err := os.Open(filepath.Join(dir, a.Name))
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: f, ContentLength: a.Size}, nil
	})}
	wantLatest := target
	if metadata.Prerelease {
		wantLatest = installed
	}
	if latest, err := fetchUpgradeReleaseWithClient(client, nil); err != nil || latest.Version != wantLatest {
		t.Fatalf("automatic update selected %s, expected %s: %v", latest.Version.tag(), wantLatest.tag(), err)
	}
	release, err := fetchUpgradeReleaseWithClient(client, &target)
	if err != nil || release.binary.Name != "dun-linux-amd64" {
		t.Fatalf("amd64 selection failed: %v", err)
	}
	path := filepath.Join(t.TempDir(), "dun")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	manifest, downloadErr := downloadUpgradeReleaseWithClient(client, release, f)
	if err := errors.Join(downloadErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	if manifest != currentUpgradeManifest(target.String()) {
		t.Fatalf("helper.2 manifest changed: %+v", manifest)
	}
	got, err := runningUpgradeVersion(path)
	if err != nil || got != target {
		t.Fatalf("helper.2 rejected the downloaded amd64 binary: %v", err)
	}
	emitted, err := probeUpgradeBinary(path, "upgrade", "manifest")
	var gotManifest upgradeManifest
	if err != nil || json.Unmarshal(emitted, &gotManifest) != nil || gotManifest != manifest {
		t.Fatalf("downloaded binary reports a different manifest: %v", err)
	}
	checksums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil || !strings.Contains(string(checksums), "  dun-linux-arm64\n") {
		t.Fatal("checked package did not include the arm64 checksum entry")
	}
}

type previousReleaseTransport func(*http.Request) (*http.Response, error)

func (transport previousReleaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func previousReleaseJSON(value any) (*http.Response, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}, nil
}
