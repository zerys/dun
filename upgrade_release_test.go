package main

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpgradeVersionCanonicalOrdering(t *testing.T) {
	for _, value := range []string{"v1.1.5", "v1.1.5-podman.0", "1.1.5-podman.06", "v01.1.5-podman.6", "1.1.5-podman.6/extra", " v1.1.5-podman.6", "v1.1.5-podman.6+build"} {
		if _, err := parseUpgradeVersion(value); err == nil {
			t.Errorf("accepted invalid tag %q", value)
		}
	}
	ordered := []string{"v1.1.5-podman.6", "1.1.5-podman.10", "1.1.6-podman.1", "1.10.0-podman.1", "2.0.0-podman.1"}
	var previous upgradeVersion
	for _, tag := range ordered {
		got, err := parseUpgradeVersion(tag)
		if err != nil || got.compare(previous) <= 0 || got.tag() != "v"+strings.TrimPrefix(tag, "v") {
			t.Fatalf("invalid comparison or round-trip for %q: %v, %v", tag, got, err)
		}
		previous = got
	}
}

func TestUpgradeReleaseSelectionPaginatesAndAcceptsPrereleases(t *testing.T) {
	old := fixtureUpgradeRelease("v1.1.5-podman.9")
	old.Prerelease = false
	draft := fixtureUpgradeRelease("v9.0.0-podman.99")
	draft.Draft = true
	broken := fixtureUpgradeRelease("v1.1.5-podman.11")
	broken.Assets = broken.Assets[:2]
	latest := fixtureUpgradeRelease("v1.1.5-podman.10")
	var requests []string
	client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
		requests = append(requests, req.URL.String())
		switch req.URL.Query().Get("page") {
		case "1":
			response := upgradeFixtureJSON(t, []githubUpgradeRelease{old, draft, broken, fixtureUpgradeRelease("v99.0.0")})
			response.Header.Set("Link", `<https://not-used.invalid/2>; rel="next"`)
			return response
		case "2":
			return upgradeFixtureJSON(t, []githubUpgradeRelease{old, latest, latest})
		default:
			t.Fatalf("unexpected request: %s", req.URL.String())
			return nil
		}
	})}
	got, err := fetchUpgradeReleaseWithClient(client, nil)
	if err != nil || got.Version.tag() != latest.TagName || !got.Prerelease || got.BinarySize != 128 || len(requests) != 2 {
		t.Fatalf("wrong newest installable prerelease: %+v, %v, %v", got, err, requests)
	}
	for _, request := range requests {
		if !strings.HasPrefix(request, upgradeReleaseAPI+"?per_page=30&page=") {
			t.Fatalf("release selection left pinned GitHub API: %s", request)
		}
	}
}

func TestExplicitUpgradeReleaseRejectsAmbiguousAssetsAndWrongTag(t *testing.T) {
	want, _ := parseUpgradeVersion("v1.1.5-podman.6")
	for _, tc := range []struct {
		name   string
		mutate func(*githubUpgradeRelease)
	}{
		{"wrong tag", func(r *githubUpgradeRelease) { *r = fixtureUpgradeRelease("v1.1.5-podman.7") }},
		{"draft", func(r *githubUpgradeRelease) { r.Draft = true }},
		{"cross repository", func(r *githubUpgradeRelease) {
			r.Assets[0].URL = strings.Replace(r.Assets[0].URL, "zerys/dun", "another/dun", 1)
		}},
		{"duplicate", func(r *githubUpgradeRelease) { r.Assets = append(r.Assets, r.Assets[0]) }},
		{"binary size cap", func(r *githubUpgradeRelease) { r.Assets[0].Size = maxUpgradeBinarySize + 1 }},
		{"manifest missing", func(r *githubUpgradeRelease) { r.Assets = r.Assets[:2] }},
		{"asset not uploaded", func(r *githubUpgradeRelease) { r.Assets[0].State = "new" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := fixtureUpgradeRelease(want.tag())
			tc.mutate(&fixture)
			client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
				if endpoint := upgradeReleaseAPI + "/tags/" + want.tag(); req.URL.String() != endpoint {
					t.Fatalf("requested %s; want %s", req.URL, endpoint)
				}
				return upgradeFixtureJSON(t, fixture)
			})}
			if _, err := fetchUpgradeReleaseWithClient(client, &want); err == nil {
				t.Fatal("accepted untrusted release assets")
			}
		})
	}
}

func TestUpgradeAssetVerification(t *testing.T) {
	fixture := fixtureUpgradeRelease("v1.1.5-podman.6")
	binary := []byte("synthetic fixture, not executable")
	manifest := []byte(`{"version":"1.1.5-podman.6","format":1,"state_schema":1,"users_schema":1,"nat_schema":1,"api_schema":1}`)
	sums := []byte(sumUpgradeTest(binary) + "  " + upgradeBinaryAsset + "\n" + sumUpgradeTest(manifest) + "  " + upgradeManifestAsset + "\n")
	for _, tc := range []struct {
		name                   string
		binary, manifest, sums []byte
		setAPIDigest           bool
		wantErr                string
	}{
		{"verified", binary, manifest, sums, true, ""},
		{"wrong binary hash", []byte(strings.Repeat("x", len(binary))), manifest, sums, false, "SHA256"},
		{"wrong manifest hash", binary, []byte(strings.Repeat(" ", len(manifest))), sums, false, "SHA256"},
		{"wrong metadata digest", binary, manifest, sums, false, "SHA256"},
		{"missing manifest checksum", binary, manifest, []byte(sumUpgradeTest(binary) + "  " + upgradeBinaryAsset + "\n"), false, "SHA256SUMS"},
		{"duplicate binary checksum", binary, manifest, append(bytes.Clone(sums), sums...), false, "重复"},
		{"short binary", binary[:len(binary)-1], manifest, sums, false, "大小"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := fixture
			item.Assets = append([]githubUpgradeAsset(nil), fixture.Assets...)
			assets := map[string][]byte{upgradeBinaryAsset: tc.binary, upgradeManifestAsset: tc.manifest, upgradeSumsAsset: tc.sums}
			for i := range item.Assets {
				a := &item.Assets[i]
				a.Size = int64(len(assets[a.Name]))
				if tc.setAPIDigest {
					a.Digest = "sha256:" + sumUpgradeTest(assets[a.Name])
				}
			}
			if tc.name == "short binary" {
				item.Assets[0].Size++
			}
			if tc.name == "wrong metadata digest" {
				item.Assets[0].Digest = "sha256:" + strings.Repeat("0", 64)
			}
			selected, err := validateUpgradeRelease(item)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
				var data []byte
				for _, asset := range item.Assets {
					if req.URL.String() == asset.URL {
						data = assets[asset.Name]
					}
				}
				if data == nil {
					t.Fatalf("unexpected download %s", req.URL)
				}
				return &http.Response{StatusCode: 200, ContentLength: int64(len(data)), Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}
			})}
			var output bytes.Buffer
			m, err := downloadUpgradeReleaseWithClient(client, selected, &output)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got %v, want %s", err, tc.wantErr)
				}
				return
			}
			if err != nil || m.Version != "1.1.5-podman.6" || m.UserSchema != 1 || !bytes.Equal(binary, output.Bytes()) {
				t.Fatalf("verified upgrade assets not returned: %+v, %v", m, err)
			}
		})
	}
}

func TestUpgradeRedirectsCannotLeavePinnedHosts(t *testing.T) {
	start := upgradeDownloadBase + "v1.1.5-podman.6/" + upgradeBinaryAsset
	for _, tc := range []struct {
		origin, target string
		wantOK         bool
	}{
		{start, "https://release-assets.githubusercontent.com/github-production-release-asset/file?signature=signed", true},
		{start, "https://objects.githubusercontent.com/github-production-release-asset/file", true},
		{start, "https://github.com/other/dun/releases/download/v1.1.5-podman.6/dun-linux-amd64", false},
		{start, "http://release-assets.githubusercontent.com/file", false},
		{start, "https://user@release-assets.githubusercontent.com/file", false},
		{start, "https://release-assets.githubusercontent.com:8443/file", false},
		{start, "https://release-assets.githubusercontent.com.attacker.org/file", false},
		{upgradeReleaseAPI, "https://objects.githubusercontent.com/unexpected", false},
	} {
		origin, _ := url.Parse(tc.origin)
		target, _ := url.Parse(tc.target)
		if trustedUpgradeRedirect(target, origin) != tc.wantOK {
			t.Errorf("invalid redirect decision for %s -> %s", tc.origin, tc.target)
		}
	}
	client := newUpgradeHTTPClient()
	hostile := "https://elsewhere.invalid/unsafe"
	seen := 0
	client.Transport = upgradeTestTransport(func(req *http.Request) *http.Response {
		seen++
		if req.URL.String() != start {
			t.Errorf("redirect was incorrectly followed: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {hostile}}, Body: io.NopCloser(strings.NewReader(""))}
	})
	if _, err := getUpgradeResponse(client, start, "application/octet-stream"); err == nil || seen != 1 {
		t.Fatalf("hostile redirect result: %v after %d requests", err, seen)
	}
}

func TestUpgradeELFRequiresStaticAMD64(t *testing.T) {
	for _, tc := range []struct {
		name    string
		machine elf.Machine
		segment elf.ProgType
		wantOK  bool
	}{
		{"amd64", elf.EM_X86_64, elf.PT_LOAD, true},
		{"arm64", elf.EM_AARCH64, elf.PT_LOAD, false},
		{"dynamic interpreter", elf.EM_X86_64, elf.PT_INTERP, false},
		{"invalid entry", elf.EM_X86_64, elf.PT_PHDR, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "candidate")
			if err := os.WriteFile(path, upgradeFixtureELF(tc.machine, tc.segment), 0600); err != nil {
				t.Fatal(err)
			}
			if err := verifyUpgradeELF(path); (err == nil) != tc.wantOK {
				t.Fatalf("ELF verification: %v", err)
			}
		})
	}
}

func fixtureUpgradeRelease(tag string) githubUpgradeRelease {
	fixture := githubUpgradeRelease{TagName: tag, Prerelease: true}
	for _, name := range []string{upgradeBinaryAsset, upgradeSumsAsset, upgradeManifestAsset} {
		fixture.Assets = append(fixture.Assets, githubUpgradeAsset{Name: name, URL: upgradeDownloadBase + tag + "/" + name, State: "uploaded", Size: 128})
	}
	return fixture
}

func upgradeFixtureJSON(t *testing.T, v any) *http.Response {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
}

func sumUpgradeTest(b []byte) string {
	want := sha256.Sum256(b)
	return hex.EncodeToString(want[:])
}

func upgradeFixtureELF(machine elf.Machine, segment elf.ProgType) []byte {
	const base = 0x400000
	b := make([]byte, 120)
	copy(b, "\x7fELF\x02\x01\x01")
	binary.LittleEndian.PutUint16(b[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(b[18:], uint16(machine))
	binary.LittleEndian.PutUint32(b[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint64(b[24:], base+64)
	binary.LittleEndian.PutUint64(b[32:], 64)
	binary.LittleEndian.PutUint16(b[52:], 64)
	binary.LittleEndian.PutUint16(b[54:], 56)
	binary.LittleEndian.PutUint16(b[56:], 1)
	binary.LittleEndian.PutUint16(b[58:], 64)
	binary.LittleEndian.PutUint32(b[64:], uint32(segment))
	binary.LittleEndian.PutUint32(b[68:], uint32(elf.PF_R|elf.PF_X))
	binary.LittleEndian.PutUint64(b[80:], base)
	binary.LittleEndian.PutUint64(b[96:], uint64(len(b)))
	binary.LittleEndian.PutUint64(b[104:], uint64(len(b)))
	binary.LittleEndian.PutUint64(b[112:], 4096)
	return b
}

type upgradeTestTransport func(*http.Request) *http.Response

func (f upgradeTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if response := f(req); response != nil {
		return response, nil
	}
	return nil, fmt.Errorf("malformed test request")
}
