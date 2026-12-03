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

const upgradeAMD64TestAsset = "dun-linux-amd64"

func TestUpgradeVersionCanonicalOrdering(t *testing.T) {
	invalid := []string{"v1.1.5", "v1.1.5-podman.0", "1.1.5-podman.06", "v01.1.5-podman.6", "1.1.5-podman.6/extra",
		" v1.1.5-podman.6", "v1.1.5-podman.6+build", "v1.1.5-podman.8-rc.1", "v1.1.5-helper.0", "v1.1.5-helper.1-rc.0", "v1.1.5-helper.1-rc.01",
		"v1.1.5-helper.1-rc.1-rc.2", "v1.1.5-helper.1-beta.1", "v1.1.5-helper.1+metadata"}
	for _, value := range invalid {
		if _, err := parseUpgradeVersion(value); err == nil {
			t.Errorf("accepted invalid tag %q", value)
		}
	}
	ordered := []string{"v1.1.5-podman.6", "1.1.5-podman.10", "1.1.5-helper.1-rc.1", "1.1.5-helper.1-rc.2", "1.1.5-helper.1-rc.10",
		"1.1.5-helper.1", "1.1.5-helper.2-rc.1", "1.1.5-helper.10", "1.1.6-helper.1", "1.10.0-helper.1", "2.0.0-helper.1"}
	var previous upgradeVersion
	for _, tag := range ordered {
		got, err := parseUpgradeVersion(tag)
		if err != nil || got.compare(previous) <= 0 || got.tag() != "v"+strings.TrimPrefix(tag, "v") {
			t.Fatalf("invalid comparison or round-trip for %q: %v, %v", tag, got, err)
		}
		previous = got
	}
}

func TestUpgradeReleaseSelectionPaginatesAndSelectsStableHelper(t *testing.T) {
	old := fixtureUpgradeRelease("v1.1.5-helper.9")
	draft := fixtureUpgradeRelease("v9.0.0-helper.99")
	draft.Draft = true
	broken := fixtureUpgradeRelease("v1.1.5-helper.11")
	broken.Assets = broken.Assets[:2]
	wrongFlag := fixtureUpgradeRelease("v1.1.5-helper.12")
	wrongFlag.Prerelease = true
	latest := fixtureUpgradeRelease("v1.1.5-helper.10")
	bridge := fixtureUpgradeRelease(upgradeBridgeTag)
	rc := fixtureUpgradeRelease("v1.1.5-helper.12-rc.2")
	var requests []string
	client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
		requests = append(requests, req.URL.String())
		switch req.URL.Query().Get("page") {
		case "1":
			response := upgradeFixtureJSON(t, []githubUpgradeRelease{rc, old, bridge, draft, broken, wrongFlag, fixtureUpgradeRelease("v99.0.0")})
			response.Header.Set("Link", `<https://not-used.invalid/2>; rel="next"`)
			return response
		case "2":
			return upgradeFixtureJSON(t, []githubUpgradeRelease{old, latest, latest})
		default:
			t.Fatalf("unexpected request: %s", req.URL.String())
			return nil
		}
	})}
	got, err := fetchUpgradeReleaseWithClient(client, nil, "amd64")
	if err != nil || got.Version.tag() != latest.TagName || got.Prerelease || got.BinarySize != 128 || len(requests) != 2 {
		t.Fatalf("wrong newest installable stable release: %+v, %v, %v", got, err, requests)
	}
	for _, request := range requests {
		if !strings.HasPrefix(request, upgradeReleaseAPI+"?per_page=30&page=") {
			t.Fatalf("release selection left pinned GitHub API: %s", request)
		}
	}
}

func TestLatestUpgradeUsesOnlyBridgeWithoutStableHelper(t *testing.T) {
	bridge := fixtureUpgradeRelease(upgradeBridgeTag)
	old := fixtureUpgradeRelease("v1.1.5-podman.10")
	rc := fixtureUpgradeRelease("v1.1.5-helper.1-rc.1")
	client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
		return upgradeFixtureJSON(t, []githubUpgradeRelease{rc, old, bridge})
	})}
	got, err := fetchUpgradeReleaseWithClient(client, nil, "amd64")
	if err != nil || got.Version.tag() != upgradeBridgeTag || !got.Prerelease {
		t.Fatalf("bridge fallback: %+v, %v", got, err)
	}
	client.Transport = upgradeTestTransport(func(req *http.Request) *http.Response {
		return upgradeFixtureJSON(t, []githubUpgradeRelease{rc, old})
	})
	if _, err := fetchUpgradeReleaseWithClient(client, nil, "amd64"); err == nil {
		t.Fatal("latest offered an RC or a historical Podman release without the bridge")
	}
}

func TestLatestUpgradePromotesHelper4Candidate(t *testing.T) {
	const armAsset = "dun-linux-arm64"
	candidate := fixtureUpgradeRelease("v1.1.6-helper.4-rc.1", armAsset)
	stable := fixtureUpgradeRelease("v1.1.6-helper.4", armAsset)
	older := fixtureUpgradeRelease("v1.1.6-helper.3", armAsset)
	current := mustUpgradeVersion(t, candidate.TagName)
	client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
		return upgradeFixtureJSON(t, []githubUpgradeRelease{candidate, older, stable})
	})}
	for _, arch := range []string{"amd64", "arm64"} {
		latest, err := fetchUpgradeReleaseWithClient(client, nil, arch)
		if err != nil || latest.Version.tag() != stable.TagName || latest.Version.compare(current) <= 0 || latest.Prerelease || latest.binary.Name != "dun-linux-"+arch {
			t.Fatalf("%s did not select the stable successor of %s: %+v, %v", arch, candidate.TagName, latest, err)
		}
	}
}

func TestUpgradeReleaseSelectsMatchingArchitecture(t *testing.T) {
	const armAsset = "dun-linux-arm64"
	bridge := fixtureUpgradeRelease(upgradeBridgeTag)
	amdOnly := fixtureUpgradeRelease("v1.1.6-helper.4")
	stable := fixtureUpgradeRelease("v1.1.6-helper.3", armAsset)
	rc := fixtureUpgradeRelease("v1.1.6-helper.5-rc.1", armAsset)
	client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
		return upgradeFixtureJSON(t, []githubUpgradeRelease{rc, amdOnly, stable, bridge})
	})}
	for _, tc := range []struct {
		arch, tag, asset string
	}{
		{"amd64", amdOnly.TagName, upgradeAMD64TestAsset},
		{"arm64", stable.TagName, armAsset},
	} {
		release, err := fetchUpgradeReleaseWithClient(client, nil, tc.arch)
		if err != nil || release.Version.tag() != tc.tag || release.binary.Name != tc.asset ||
			release.binary.URL != upgradeDownloadBase+tc.tag+"/"+tc.asset {
			t.Fatalf("%s latest release: %+v, %v", tc.arch, release, err)
		}
	}

	client.Transport = upgradeTestTransport(func(req *http.Request) *http.Response {
		return upgradeFixtureJSON(t, []githubUpgradeRelease{rc, amdOnly, bridge})
	})
	if _, err := fetchUpgradeReleaseWithClient(client, nil, "arm64"); err == nil || !strings.Contains(err.Error(), "arm64") {
		t.Fatalf("ARM64 must not fall back to an amd64 stable release or bridge: %v", err)
	}
	client.Transport = upgradeTestTransport(func(req *http.Request) *http.Response {
		if req.URL.Path == "/repos/"+upgradeRepository+"/releases/tags/"+rc.TagName {
			return upgradeFixtureJSON(t, rc)
		}
		return upgradeFixtureJSON(t, amdOnly)
	})
	rcVersion, _ := parseUpgradeVersion(rc.TagName)
	if release, err := fetchUpgradeReleaseWithClient(client, &rcVersion, "arm64"); err != nil || release.binary.Name != armAsset || !release.Prerelease {
		t.Fatalf("explicit ARM64 candidate: %+v, %v", release, err)
	}
	amdVersion, _ := parseUpgradeVersion(amdOnly.TagName)
	if _, err := fetchUpgradeReleaseWithClient(client, &amdVersion, "arm64"); err == nil || !strings.Contains(err.Error(), "arm64") {
		t.Fatalf("explicit amd64-only release accepted for ARM64: %v", err)
	}
	client.Transport = upgradeTestTransport(func(req *http.Request) *http.Response {
		t.Fatalf("unsupported architecture sent an update request: %s", req.URL)
		return nil
	})
	if _, err := fetchUpgradeReleaseWithClient(client, nil, "riscv64"); err == nil {
		t.Fatal("unsupported architecture accepted")
	}
}

func TestExplicitUpgradeSupportsRCCandidatesAndHistoricalMetadata(t *testing.T) {
	for _, tc := range []struct {
		tag        string
		formerURL  bool
		invertFlag bool
		wantError  bool
	}{
		{tag: "v1.1.5-helper.1-rc.1"},
		{tag: "v1.1.5-helper.1-rc.1", invertFlag: true, wantError: true},
		{tag: "v1.1.5-helper.1", invertFlag: true, wantError: true},
		{tag: "v1.1.5-helper.1", formerURL: true, wantError: true},
		{tag: "v1.1.5-podman.6", formerURL: true},
		{tag: upgradeBridgeTag, formerURL: true},
	} {
		fixture := fixtureUpgradeRelease(tc.tag)
		if tc.invertFlag {
			fixture.Prerelease = !fixture.Prerelease
		}
		if tc.formerURL {
			for i := range fixture.Assets {
				fixture.Assets[i].URL = strings.Replace(fixture.Assets[i].URL, upgradeRepository, formerUpgradeRepository, 1)
			}
		}
		want, _ := parseUpgradeVersion(tc.tag)
		client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
			if req.URL.String() != "https://api.github.com/repos/zerys/dun-helper/releases/tags/"+tc.tag {
				t.Fatalf("unexpected release query: %s", req.URL)
			}
			return upgradeFixtureJSON(t, fixture)
		})}
		got, err := fetchUpgradeReleaseWithClient(client, &want, "amd64")
		if (err != nil) != tc.wantError {
			t.Errorf("unexpected explicit selection result for %+v: %v", tc, err)
		}
		if err == nil {
			for _, asset := range []githubUpgradeAsset{got.binary, got.manifest, got.sums} {
				if asset.URL != "https://github.com/zerys/dun-helper/releases/download/"+tc.tag+"/"+asset.Name {
					t.Errorf("asset would follow a rename redirect: %s", asset.URL)
				}
			}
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
			if _, err := fetchUpgradeReleaseWithClient(client, &want, "amd64"); err == nil {
				t.Fatal("accepted untrusted release assets")
			}
		})
	}
}

func TestUpgradeAssetVerification(t *testing.T) {
	fixture := fixtureUpgradeRelease("v1.1.5-podman.6")
	binary := []byte("synthetic fixture, not executable")
	manifest := []byte(`{"version":"1.1.5-podman.6","format":1,"state_schema":1,"users_schema":1,"nat_schema":1,"api_schema":1}`)
	sums := []byte(sumUpgradeTest(binary) + "  " + upgradeAMD64TestAsset + "\n" + sumUpgradeTest(manifest) + "  " + upgradeManifestAsset + "\n")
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
		{"missing manifest checksum", binary, manifest, []byte(sumUpgradeTest(binary) + "  " + upgradeAMD64TestAsset + "\n"), false, "SHA256SUMS"},
		{"duplicate binary checksum", binary, manifest, append(bytes.Clone(sums), sums...), false, "重复"},
		{"short binary", binary[:len(binary)-1], manifest, sums, false, "大小"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := fixture
			item.Assets = append([]githubUpgradeAsset(nil), fixture.Assets...)
			assets := map[string][]byte{upgradeAMD64TestAsset: tc.binary, upgradeManifestAsset: tc.manifest, upgradeSumsAsset: tc.sums}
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
			selected, err := validateUpgradeRelease(item, "amd64")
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

func TestUpgradeAssetVerificationUsesSelectedArchitectureChecksum(t *testing.T) {
	const armAsset = "dun-linux-arm64"
	fixture := fixtureUpgradeRelease("v1.1.6-helper.3", armAsset)
	amd64 := []byte("amd64 fixture binary")
	arm64 := []byte("arm64 fixture binary")
	m := currentUpgradeManifest("1.1.6-helper.3")
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	common := sumUpgradeTest(amd64) + "  " + upgradeAMD64TestAsset + "\n" + sumUpgradeTest(manifest) + "  " + upgradeManifestAsset + "\n"
	for _, tc := range []struct {
		name        string
		armChecksum string
	}{
		{"both architectures", sumUpgradeTest(arm64) + "  " + armAsset + "\n"},
		{"missing ARM64 checksum", ""},
		{"incorrect ARM64 checksum", sumUpgradeTest(amd64) + "  " + armAsset + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assets := map[string][]byte{armAsset: arm64, upgradeManifestAsset: manifest, upgradeSumsAsset: []byte(common + tc.armChecksum)}
			item := fixture
			item.Assets = append([]githubUpgradeAsset(nil), fixture.Assets...)
			for i := range item.Assets {
				a := &item.Assets[i]
				if data, ok := assets[a.Name]; ok {
					a.Size = int64(len(data))
					a.Digest = "sha256:" + sumUpgradeTest(data)
				}
			}
			selected, err := validateUpgradeRelease(item, "arm64")
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: upgradeTestTransport(func(req *http.Request) *http.Response {
				if data := assets[filepath.Base(req.URL.Path)]; data != nil {
					return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(data)), Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}
				}
				t.Fatalf("unexpected asset request: %s", req.URL)
				return nil
			})}
			var output bytes.Buffer
			got, err := downloadUpgradeReleaseWithClient(client, selected, &output)
			if tc.name == "both architectures" {
				if err != nil || got != m || !bytes.Equal(output.Bytes(), arm64) {
					t.Fatalf("ARM64 download failed: %#v, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "SHA256") {
				t.Fatalf("incorrect ARM64 checksum accepted: %v", err)
			}
		})
	}
}

func TestUpgradeRedirectsCannotLeavePinnedHosts(t *testing.T) {
	start := upgradeDownloadBase + "v1.1.5-podman.6/" + upgradeAMD64TestAsset
	for _, tc := range []struct {
		origin, target string
		wantOK         bool
	}{
		{start, "https://release-assets.githubusercontent.com/github-production-release-asset/file?signature=signed", true},
		{start, "https://objects.githubusercontent.com/github-production-release-asset/file", true},
		{start, "https://github.com/other/dun/releases/download/v1.1.5-podman.6/dun-linux-amd64", false},
		{start, "https://github.com/zerys/dun/releases/download/v1.1.5-podman.6/dun-linux-amd64", false},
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

func TestUpgradeELFRequiresStaticExecutableForTargetArchitecture(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arch    string
		machine elf.Machine
		segment elf.ProgType
		wantOK  bool
	}{
		{"amd64", "amd64", elf.EM_X86_64, elf.PT_LOAD, true},
		{"arm64", "arm64", elf.EM_AARCH64, elf.PT_LOAD, true},
		{"arm64 as amd64", "amd64", elf.EM_AARCH64, elf.PT_LOAD, false},
		{"amd64 as arm64", "arm64", elf.EM_X86_64, elf.PT_LOAD, false},
		{"dynamic interpreter amd64", "amd64", elf.EM_X86_64, elf.PT_INTERP, false},
		{"dynamic interpreter arm64", "arm64", elf.EM_AARCH64, elf.PT_INTERP, false},
		{"invalid entry", "amd64", elf.EM_X86_64, elf.PT_PHDR, false},
		{"unsupported target", "riscv64", elf.EM_RISCV, elf.PT_LOAD, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "candidate")
			if err := os.WriteFile(path, upgradeFixtureELF(tc.machine, tc.segment), 0600); err != nil {
				t.Fatal(err)
			}
			if err := verifyUpgradeELF(path, tc.arch); (err == nil) != tc.wantOK {
				t.Fatalf("ELF verification: %v", err)
			}
		})
	}
}

func fixtureUpgradeRelease(tag string, additionalAssets ...string) githubUpgradeRelease {
	fixture := githubUpgradeRelease{TagName: tag, Prerelease: strings.Contains(tag, "-podman.") || strings.Contains(tag, "-rc.")}
	for _, name := range append([]string{upgradeAMD64TestAsset, upgradeSumsAsset, upgradeManifestAsset}, additionalAssets...) {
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
