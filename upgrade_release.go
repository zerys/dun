package main

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	upgradeRepository       = "zerys/dun-helper"
	formerUpgradeRepository = "zerys/dun"
	upgradeBridgeTag        = "v1.1.5-podman.8"
	upgradeReleaseAPI       = "https://api.github.com/repos/" + upgradeRepository + "/releases"
	upgradeDownloadBase     = "https://github.com/" + upgradeRepository + "/releases/download/"
	upgradeSumsAsset        = "SHA256SUMS"
	upgradeManifestAsset    = "DUN-COMPAT.json"
	maxUpgradeBinarySize    = 64 << 20
	maxUpgradeSmallAsset    = 32 << 10
	maxUpgradeReleaseJSON   = 2 << 20
)

type upgradeVersion struct {
	major, minor, patch, revision int
	helper                        bool
	candidate                     int
	upstream                      bool
}

func parseUpgradeVersion(raw string) (upgradeVersion, error) {
	invalid := errors.New("版本须使用 vX.Y.Z-helper.N、vX.Y.Z-helper.N-rc.N 或原有 vX.Y.Z-podman.N 格式")
	core, suffix, ok := strings.Cut(strings.TrimPrefix(raw, "v"), "-")
	edition, suffix, editionOK := strings.Cut(suffix, ".")
	revision, candidate, candidateOK := strings.Cut(suffix, "-rc.")
	parts := strings.Split(core, ".")
	helper := edition == "helper"
	if !ok || !editionOK || len(parts) != 3 || (!helper && (edition != "podman" || candidateOK)) {
		return upgradeVersion{}, invalid
	}
	fields := append(parts, revision)
	if candidateOK {
		fields = append(fields, candidate)
	}
	var numbers [5]int
	for i, part := range fields {
		value, err := strconv.ParseUint(part, 10, 31)
		if err != nil || strconv.FormatUint(value, 10) != part {
			return upgradeVersion{}, invalid
		}
		numbers[i] = int(value)
	}
	if numbers[3] == 0 || (candidateOK && numbers[4] == 0) {
		return upgradeVersion{}, invalid
	}
	return upgradeVersion{major: numbers[0], minor: numbers[1], patch: numbers[2], revision: numbers[3], helper: helper, candidate: numbers[4]}, nil
}

func (v upgradeVersion) String() string {
	if v.upstream {
		return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	}
	if !v.helper {
		return fmt.Sprintf("%d.%d.%d-podman.%d", v.major, v.minor, v.patch, v.revision)
	}
	version := fmt.Sprintf("%d.%d.%d-helper.%d", v.major, v.minor, v.patch, v.revision)
	if v.candidate != 0 {
		version += "-rc." + strconv.Itoa(v.candidate)
	}
	return version
}

func (v upgradeVersion) tag() string { return "v" + v.String() }

func (v upgradeVersion) compare(other upgradeVersion) int {
	a := [3]int{v.major, v.minor, v.patch}
	b := [3]int{other.major, other.minor, other.patch}
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	if v.upstream != other.upstream {
		if v.upstream {
			return -1
		}
		return 1
	}
	if v.helper != other.helper {
		if v.helper {
			return 1
		}
		return -1
	}
	if v.revision != other.revision {
		if v.revision < other.revision {
			return -1
		}
		return 1
	}
	switch {
	case v.candidate == other.candidate:
		return 0
	case v.candidate == 0 || (other.candidate != 0 && v.candidate > other.candidate):
		return 1
	default:
		return -1
	}
}

type upgradeManifest struct {
	Version     string `json:"version"`
	Format      int    `json:"format"`
	StateSchema int    `json:"state_schema"`
	UserSchema  int    `json:"users_schema"`
	NATSchema   int    `json:"nat_schema"`
	APISchema   int    `json:"api_schema"`
}

type upgradeRelease struct {
	Version                upgradeVersion
	Prerelease             bool
	BinarySize             int64
	binary, sums, manifest githubUpgradeAsset
}

type githubUpgradeRelease struct {
	TagName    string               `json:"tag_name"`
	Draft      bool                 `json:"draft"`
	Prerelease bool                 `json:"prerelease"`
	Assets     []githubUpgradeAsset `json:"assets"`
}

type githubUpgradeAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	State  string `json:"state"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

func upgradeELFMachine(arch string) elf.Machine {
	switch arch {
	case "amd64":
		return elf.EM_X86_64
	case "arm64":
		return elf.EM_AARCH64
	default:
		return elf.EM_NONE
	}
}

func newUpgradeHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 5 || !trustedUpgradeRedirect(req.URL, via[0].URL) {
				return errors.New("GitHub 更新请求返回无效的重定向")
			}
			return nil
		},
	}
}

func trustedUpgradeRedirect(target, origin *url.URL) bool {
	if target.Scheme != "https" || target.User != nil || target.Opaque != "" || target.Fragment != "" || (target.Port() != "" && target.Port() != "443") {
		return false
	}
	if origin.Hostname() == "api.github.com" {
		return target.Hostname() == "api.github.com" && target.Path == origin.Path && target.RawQuery == origin.RawQuery
	}
	if origin.Hostname() != "github.com" || !strings.HasPrefix(origin.Path, "/"+upgradeRepository+"/releases/download/") {
		return false
	}
	switch target.Hostname() {
	case "github.com":
		return target.Path == origin.Path && target.RawQuery == origin.RawQuery
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com":
		return true
	}
	return false
}

func fetchUpgradeRelease(requested *upgradeVersion) (upgradeRelease, error) {
	return fetchUpgradeReleaseWithClient(newUpgradeHTTPClient(), requested, runtime.GOARCH)
}

func fetchUpgradeReleaseWithClient(client *http.Client, requested *upgradeVersion, arch string) (upgradeRelease, error) {
	if upgradeELFMachine(arch) == elf.EM_NONE {
		return upgradeRelease{}, errors.New("定制发布目前仅支持 Linux amd64 和 arm64")
	}
	if requested != nil {
		var item githubUpgradeRelease
		_, err := readUpgradeJSON(client, upgradeReleaseAPI+"/tags/"+requested.tag(), &item)
		if err != nil {
			return upgradeRelease{}, err
		}
		selected, err := validateUpgradeRelease(item, arch)
		if err != nil {
			return upgradeRelease{}, err
		}
		if selected.Version != *requested {
			return upgradeRelease{}, errors.New("GitHub 返回的发行版标签与指定版本不符")
		}
		return selected, nil
	}

	const pageSize, maxPages = 30, 20
	var stable, bridge upgradeRelease
	seen := make(map[upgradeVersion]bool)
	for page := 1; page <= maxPages; page++ {
		endpoint := fmt.Sprintf("%s?per_page=%d&page=%d", upgradeReleaseAPI, pageSize, page)
		var items []githubUpgradeRelease
		link, err := readUpgradeJSON(client, endpoint, &items)
		if err != nil {
			return upgradeRelease{}, err
		}
		if items == nil || len(items) > pageSize {
			return upgradeRelease{}, errors.New("GitHub 发布列表格式不正确")
		}
		for _, item := range items {
			candidate, err := validateUpgradeRelease(item, arch)
			if err != nil || seen[candidate.Version] {
				continue
			}
			seen[candidate.Version] = true
			switch {
			case candidate.Version.helper && !candidate.Prerelease && candidate.Version.compare(stable.Version) > 0:
				stable = candidate
			case arch == "amd64" && candidate.Version.tag() == upgradeBridgeTag:
				bridge = candidate
			}
		}
		if !strings.Contains(link, `rel="next"`) && len(items) < pageSize {
			if stable.BinarySize > 0 {
				return stable, nil
			}
			if bridge.BinarySize > 0 {
				return bridge, nil
			}
			if arch == "amd64" {
				return upgradeRelease{}, errors.New("未找到包含兼容清单和 Linux amd64 资产的正式发行版或迁移版本")
			}
			return upgradeRelease{}, fmt.Errorf("未找到包含兼容清单和 Linux %s 资产的正式发行版", arch)
		}
	}
	return upgradeRelease{}, errors.New("GitHub 发布列表页数超出查询上限，请明确指定版本")
}

func validateUpgradeRelease(item githubUpgradeRelease, arch string) (upgradeRelease, error) {
	v, err := parseUpgradeVersion(item.TagName)
	if err != nil || v.tag() != item.TagName || item.Draft {
		return upgradeRelease{}, errors.New("该标签不是已发布的 dun-helper 或历史 Podman 版本")
	}
	if v.helper && item.Prerelease != (v.candidate > 0) {
		return upgradeRelease{}, errors.New("发行标签与 GitHub 的预发行标记不一致")
	}
	result := upgradeRelease{Version: v, Prerelease: item.Prerelease}
	binaryAsset := "dun-linux-" + arch
	for _, asset := range item.Assets {
		var dest *githubUpgradeAsset
		var maxSize int64 = maxUpgradeSmallAsset
		switch asset.Name {
		case binaryAsset:
			dest, maxSize = &result.binary, maxUpgradeBinarySize
		case upgradeManifestAsset:
			dest = &result.manifest
		case upgradeSumsAsset:
			dest = &result.sums
		default:
			continue
		}
		canonical := upgradeDownloadBase + v.tag() + "/" + asset.Name
		// Historical releases may still expose their pre-rename metadata URL.
		// Always download directly from the canonical repository instead.
		former := "https://github.com/" + formerUpgradeRepository + "/releases/download/" + v.tag() + "/" + asset.Name
		if dest.Name != "" || asset.State != "uploaded" || asset.Size <= 0 || asset.Size > maxSize ||
			(asset.URL != canonical && (v.helper || asset.URL != former)) {
			return upgradeRelease{}, errors.New("发行版包含无效或重复的更新资产")
		}
		asset.URL = canonical
		if asset.Digest != "" {
			if !strings.HasPrefix(asset.Digest, "sha256:") || !validUpgradeSHA256(strings.TrimPrefix(asset.Digest, "sha256:")) {
				return upgradeRelease{}, errors.New("发行版包含无效的 GitHub SHA256 摘要")
			}
		}
		*dest = asset
	}
	if result.binary.Name == "" || result.sums.Name == "" || result.manifest.Name == "" {
		return upgradeRelease{}, fmt.Errorf("发行版缺少 Linux %s 二进制、SHA256SUMS 或 DUN-COMPAT.json", arch)
	}
	result.BinarySize = result.binary.Size
	return result, nil
}

func readUpgradeJSON(client *http.Client, endpoint string, result any) (string, error) {
	resp, err := getUpgradeResponse(client, endpoint, "application/vnd.github+json")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUpgradeReleaseJSON+1))
	if err != nil || len(data) > maxUpgradeReleaseJSON || json.Unmarshal(data, result) != nil {
		return "", errors.New("GitHub 发布信息无效或超出大小上限")
	}
	return strings.Join(resp.Header.Values("Link"), ","), nil
}

func getUpgradeResponse(client *http.Client, endpoint, accept string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("无法建立 GitHub 更新请求")
	}
	req.Header.Set("User-Agent", "dun-helper-updater")
	req.Header.Set("Accept", accept)
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法连接 GitHub 或验证更新下载地址")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GitHub 更新请求返回 HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

func validUpgradeSHA256(hash string) bool {
	if len(hash) != sha256.Size*2 || strings.ToLower(hash) != hash {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func parseUpgradeChecksums(text, binaryAsset string) (map[string]string, error) {
	sums := make(map[string]string)
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		if len(line) < 67 || !validUpgradeSHA256(line[:64]) || line[64] != ' ' || (line[65] != ' ' && line[65] != '*') {
			return nil, errors.New("SHA256SUMS 行格式无效")
		}
		name := line[66:]
		if name == "." || name == ".." || strings.ContainsAny(name, "\\/\t\r ") || sums[name] != "" {
			return nil, errors.New("SHA256SUMS 包含无效或重复的文件名")
		}
		sums[name] = line[:64]
	}
	if sums[binaryAsset] == "" || sums[upgradeManifestAsset] == "" {
		return nil, errors.New("SHA256SUMS 缺少二进制或兼容清单的校验值")
	}
	return sums, nil
}

func downloadUpgradeRelease(release upgradeRelease, output io.Writer) (upgradeManifest, error) {
	return downloadUpgradeReleaseWithClient(newUpgradeHTTPClient(), release, output)
}

func downloadUpgradeReleaseWithClient(client *http.Client, release upgradeRelease, output io.Writer) (upgradeManifest, error) {
	var sumsBuf, manifestBuf bytes.Buffer
	if err := copyUpgradeAsset(client, release.sums, "", &sumsBuf); err != nil {
		return upgradeManifest{}, err
	}
	sums, err := parseUpgradeChecksums(sumsBuf.String(), release.binary.Name)
	if err != nil {
		return upgradeManifest{}, err
	}
	if err := copyUpgradeAsset(client, release.manifest, sums[upgradeManifestAsset], &manifestBuf); err != nil {
		return upgradeManifest{}, err
	}
	var manifest upgradeManifest
	decoder := json.NewDecoder(&manifestBuf)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || decoder.Decode(new(any)) != io.EOF || manifest.Version != release.Version.String() {
		return upgradeManifest{}, errors.New("发行版兼容清单格式无效或版本不匹配")
	}
	if err := copyUpgradeAsset(client, release.binary, sums[release.binary.Name], output); err != nil {
		return upgradeManifest{}, err
	}
	return manifest, nil
}

func copyUpgradeAsset(client *http.Client, asset githubUpgradeAsset, expected string, output io.Writer) error {
	resp, err := getUpgradeResponse(client, asset.URL, "application/octet-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.ContentLength >= 0 && resp.ContentLength != asset.Size {
		return fmt.Errorf("%s 的下载大小与 GitHub 发布记录不符", asset.Name)
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(output, hash), io.LimitReader(resp.Body, asset.Size+1))
	if err != nil || n != asset.Size {
		return fmt.Errorf("%s 的下载大小不符或写入失败", asset.Name)
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if (expected != "" && expected != actual) || (asset.Digest != "" && asset.Digest != "sha256:"+actual) {
		return fmt.Errorf("%s 的 SHA256 校验失败", asset.Name)
	}
	return nil
}

func verifyUpgradeELF(filename, arch string) error {
	machine := upgradeELFMachine(arch)
	if machine == elf.EM_NONE {
		return errors.New("定制发布目前仅支持 Linux amd64 和 arm64")
	}
	f, err := elf.Open(filename)
	if err != nil {
		return errors.New("候选二进制不是有效的 Linux ELF 文件")
	}
	defer f.Close()
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != machine ||
		(f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) || (f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) {
		return fmt.Errorf("候选二进制与 Linux %s 架构不匹配", arch)
	}
	entry := false
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return errors.New("候选二进制需要动态加载器")
		}
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && f.Entry >= p.Vaddr && f.Entry-p.Vaddr < p.Filesz {
			entry = true
		}
	}
	libraries, err := f.ImportedLibraries()
	if !entry || err != nil || len(libraries) != 0 {
		return errors.New("候选二进制入口无效或需要动态库")
	}
	return nil
}
