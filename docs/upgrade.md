# dun-helper 升级、迁移与回滚

`v1.1.6-helper.2-rc.1` 的迁移、自升级和回滚适用于 Linux amd64 的 systemd 及 OpenRC。旧候选版 `v1.1.6-helper.1-rc.1` 的内置迁移和自升级仅适用于 systemd。仓库由 `zerys/dun` 迁至 `zerys/dun-helper`，维护分支为 `helper`，部署继续使用 `dun` 和 `/etc/dun`。[Alpine 使用说明](#alpine-openrc) · [上游项目](https://github.com/byJoey/dun)

## 从 Podman 版本迁移

`v1.1.5-podman.8` 是仓库迁移的桥接版。旧版自升级器固定使用改名前的仓库地址。仍运行 `.7` 或更早 Podman 版本的系统请从 `zerys/dun-helper` 的 `.8` 发布页下载 `dun-linux-amd64`、`SHA256SUMS` 和 `DUN-COMPAT.json`，按手工步骤校验并替换二进制。[桥接版发行页](https://github.com/zerys/dun-helper/releases/tag/v1.1.5-podman.8) · [手工安装桥接版](podman-nat.md#下载校验和备份)

桥接版的版本输出为 `dun 1.1.5-podman.8`。确认两个服务均为 `active`，已启用 NAT 回源时执行 `dun nat-origin status` 核对运行状态。此后即可使用 `dun upgrade`，继续使用原有用户、API Token、证书与 Cloudflare 规则。

## 从上游原版迁移

迁移入口适用于由 systemd 或 OpenRC 管理的 Linux amd64 上游官方 `1.1.5` 或 `1.1.6` 安装。迁移会校验候选版资产和本机上游二进制，备份原版及本地配置，然后原子替换 dun 二进制并重启 dun 服务。继续使用现有 sing-box、端口和域名、证书、节点凭据及订阅。先确认原有节点和订阅可用，待候选版发布后，在 root 终端按服务管理器选择对应的命令。下例用于 Debian 等 systemd 系统。[OpenRC 迁移命令](#alpine-openrc)

```bash
dun version
systemctl is-active dun.service dun-sb.service
bash <(curl -fsSL https://github.com/zerys/dun-helper/releases/download/v1.1.6-helper.2-rc.1/install.sh) --migrate v1.1.6-helper.2-rc.1
dun version
systemctl is-active dun.service dun-sb.service
dun upgrade verify-data
dun user status
dun upgrade list
```

Netcup 测试机迁移前应显示 `dun 1.1.6`，迁移成功后应显示 `dun-helper 1.1.6-helper.2-rc.1`。两次检查的服务输出都应为两行 `active`，迁移后的数据检查应输出 `dun upgrade data OK`。`dun user status` 应能识别受保护的默认账号。用原客户端复查节点和订阅，确认无需重新导入。`dun upgrade list` 会列出已保留的原版回滚备份。[原版回滚条件](#失败与回滚)

## 候选版与正式版

桥接版起的自升级器从 `zerys/dun-helper` 获取发行版。`dun upgrade latest` 优先选择已发布的正式版，正式版发布前仅列出 systemd 桥接版。候选版 `v1.1.6-helper.2-rc.1` 发布后，使用明确的版本标签试用。

```sh
dun upgrade install v1.1.6-helper.2-rc.1
```

正式版需先完成候选版验收，再由维护者发布。当前发行页只列桥接版或候选版时，请按发行说明选择测试版本。正式版发布后，支持自升级的版本可用 `dun upgrade latest` 更新，新系统可使用正式版安装脚本。[发行列表](https://github.com/zerys/dun-helper/releases) · [安装脚本](../README.md#安装和迁移)

## 候选版验收

候选版构建发布后，按下表验证 Debian/NAT 和 Alpine OpenRC。记录入口、版本、服务和客户端结果，分享记录时隐藏凭据、订阅 URL 和私钥。遇到失败时保留备份和故障输出，按对应流程回滚或修复。通过实机验收后再发布正式版。

| 路径 | 通过条件 |
| --- | --- |
| Debian 新机 | 按 README 明确指定候选版新装。配置节点后两个服务运行，客户端可正常使用节点。本地用户管理可用，NAT 回源和远程 API 初始停用 |
| Debian/NAT 定制版升级 | 从桥接版 `.8` 或 `v1.1.6-helper.1-rc.1` 运行下列命令。两个服务均为 `active`，保留的节点、订阅、用户和到期时间有效，已部署的 NAT 回源通过状态检查，既有管理 API 可用原 Token 完成只读请求 |
| Netcup 原版 `1.1.6` | 按[原版迁移步骤](#从上游原版迁移)迁移。确认原有客户端的节点和订阅继续可用，默认账号正常，且在迁移后尚未加入增强版管理数据时验证原版备份回滚。两个版本均须通过服务状态及客户端检查 |
| Alpine OpenRC | 按[Alpine 使用说明](#alpine-openrc)验证新装、原版迁移及兼容回滚。确认两个服务已启动、加入开机运行级别，原有节点和订阅有效。已有旧候选版的测试机可走引导升级。启用 NAT 回源的测试机复查回源 HTTPS 和 WebSocket，已启用的独立管理 API 用原 Token 完成只读请求 |

Debian/NAT 定制版升级命令如下。只有已启用 NAT 回源或管理 API 的部署才执行对应状态检查。

```sh
dun version
systemctl is-active dun.service dun-sb.service
dun upgrade install v1.1.6-helper.2-rc.1
dun version
systemctl is-active dun.service dun-sb.service
dun upgrade verify-data
dun user status
dun upgrade list
```

```sh
dun nat-origin status
dun api status
```

## 检查与安装

以 root 身份运行 `dun`，选择 `19`，也可直接运行 `dun upgrade` 进入同一个菜单。新版优先读取正式发行版。准备试用候选版时，通过 `install VERSION` 明确指定标签。

| 命令 | 操作 |
| --- | --- |
| `dun upgrade check` | 查看已安装版本及可用正式版，正式版发布前显示桥接版 |
| `dun upgrade latest` | 确认后更新到最新正式版，正式版发布前只提供桥接版 |
| `dun upgrade install VERSION` | 确认后安装指定发布标签，将 `VERSION` 换成实际标签 |
| `dun upgrade list` | 查看本地可用的回滚备份 |
| `dun upgrade rollback [BACKUP-ID]` | 确认后回滚到最近或指定的本地备份 |
| `dun upgrade help` | 查看帮助 |

检查更新只查询版本。安装和回滚均需在终端确认。远程 HTTPS 用户管理 API 没有升级入口。`dun update` 和主菜单 `14` 继续用于更新 sing-box。

## 检查、备份与数据兼容

升级前检查系统架构和可用磁盘空间，从同一个发布版本下载预编译二进制、`SHA256SUMS` 和 `DUN-COMPAT.json`。校验通过后，dun 备份当前二进制及本地配置，原子替换二进制，然后通过 systemd 或 OpenRC 重启 dun 服务。升级后核对主进程已载入新二进制、两个服务仍在运行，且新二进制可读取已有用户及回源配置。设置了独立 HTTPS 管理监听器时，也会验证本地 HTTPS 接入。已启用 NAT 回源时，会核验本地 TLS 和公网 WebSocket 握手。由 dun 管理的回源另外核对 Cloudflare Full (strict) 和认证请求头。已有用户、节点、订阅、有效期、管理凭据、证书及 Cloudflare 规则继续使用。

自升级只安装声明支持当前数据格式的定制版。遇到不兼容的格式时会停止，历史版本没有兼容性声明时也不会自动安装。需要转换数据格式的版本须先按对应发行说明处理。

本地备份保存在 `/etc/dun/upgrade-backups`，包含原二进制及配置快照，包括存在的用户库、管理 API 配置及 NAT 文件。备份中可能含有节点凭据和私钥，应仅由 root 访问。正常情况下最多保留两份成功备份，操作期间会暂时保留本次回滚所需的额外备份。

## 失败与回滚

升级后的检查失败时，dun 会核对数据是否变化，再尝试恢复刚备份的二进制并重启 dun 服务。如果更新被中断，可在核对提示后用 `dun upgrade rollback` 恢复。遇到配置差异或回滚失败时，保留受保护的备份，用 `systemctl status dun.service` 或 `rc-service dun status` 检查服务状态，查看日志并查明差异。分享日志时移除凭据、节点路径和订阅链接。

手工发起回滚时，可先用 `dun upgrade list` 查找备份 ID。定制版回滚保留当前用户和配置，避免用历史快照覆盖后续修改，也避免让已撤销的凭据重新生效。若备份的二进制不支持当前数据，回滚会被拒绝。存在独立 HTTPS 配置时，`.7` 会阻止回退至 `.6` 或更早版本。回退至 `.4` 或更早版本前还需按用户指南处理新增用户和远程 API。[旧版回滚要求](users.md#升级与回滚)

从 `.7` 升到桥接版 `.8` 后，如尚未安装 helper 系列且有可用的 `.7` 备份，可从菜单或命令行回滚。如果当前运行 helper 版本，或保留的升级备份中已有 helper 版本，手工回滚须选择 `.8` 或更新版本。`.7` 和更早版本的更新器无法读取含有 helper 版本标签的升级备份记录。

通过迁移入口保存的上游原版备份也可回滚。回滚要求现有配置与迁移快照一致，且未创建增强版用户、API 或 NAT 文件。保留原版迁移备份期间，回滚目标也必须能读取该备份格式。Netcup 测试机可在改动配置前完成回滚验证。将 `BACKUP-ID` 换成 `dun upgrade list` 显示的原版备份 ID，回滚后复测原客户端的节点及订阅。[管理数据与更早版本的兼容要求](users.md#升级与回滚)

```sh
dun upgrade list
dun upgrade rollback BACKUP-ID
dun version
systemctl is-active dun.service dun-sb.service
```

## Alpine OpenRC

在 Linux amd64 Alpine 的 root 终端运行下列命令。安装器需要 `curl` 和系统信任库，精简系统可用 `apk add --no-cache curl ca-certificates` 补齐。等候选版资产发布后，先下载脚本，再按场景选择新装或原版迁移命令。

```sh
tag=v1.1.6-helper.2-rc.1
curl -fsSLo install.sh "https://github.com/zerys/dun-helper/releases/download/$tag/install.sh"
```

新机执行下列命令。进入菜单后，配置一个节点再检查两个服务。

```sh
sh install.sh "$tag"
```

已运行官方原版 `1.1.5` 或 `1.1.6` 时，先确认服务及原客户端连接正常，再执行迁移。迁移后核对原有节点、订阅和默认账号。

```sh
dun version
rc-service dun status
rc-service dun-sb status
sh install.sh --migrate "$tag"
dun user status
dun upgrade list
```

已安装 `v1.1.6-helper.1-rc.1` 的 Alpine 需要用经过校验的新候选版启动原有升级流程。新候选版会再次校验待安装资产、为现有版本备份并在确认后原子替换。以下命令使用临时目录，首次验收请保留升级结果和备份 ID。

```sh
(
  set -eu
  umask 077
  tag=v1.1.6-helper.2-rc.1
  release="https://github.com/zerys/dun-helper/releases/download/$tag"
  download_dir=$(mktemp -d /usr/local/bin/.dun-helper-bootstrap.XXXXXXXX)
  trap 'rm -f -- "$download_dir/dun-linux-amd64" "$download_dir/SHA256SUMS" "$download_dir/DUN-COMPAT.json"; rmdir -- "$download_dir"' EXIT
  cd "$download_dir"
  for asset in dun-linux-amd64 SHA256SUMS DUN-COMPAT.json; do
    curl -fsSLo "$asset" "$release/$asset"
  done
  for asset in dun-linux-amd64 DUN-COMPAT.json; do
    expected=$(awk -v file="$asset" '$2 == file { print $1 }' SHA256SUMS)
    actual=$(sha256sum "$asset")
    test "$expected" = "${actual%% *}"
  done
  chmod 0755 ./dun-linux-amd64
  test "$(./dun-linux-amd64 version)" = "dun-helper ${tag#v}"
  test "$(./dun-linux-amd64 upgrade manifest)" = "$(cat DUN-COMPAT.json)"
  ./dun-linux-amd64 upgrade install "$tag"
)
```

OpenRC 使用 `dun` 和 `dun-sb` 服务。可用以下命令检查运行状态与开机自启。升级只重启 `dun`，备份沿用 `/etc/dun/upgrade-backups` 并包含现有的服务脚本和 `/etc/conf.d/` 中对应的服务配置。

```sh
dun version
rc-service dun status
rc-service dun-sb status
rc-update show default
dun upgrade verify-data
```

验收迁移回滚时，在增加增强版配置前，从 `dun upgrade list` 选出原版备份 ID，执行 `dun upgrade rollback BACKUP-ID`，再检查版本、两个服务及原客户端。已运行新候选版的系统此后可用同一组 `dun upgrade` 命令安装更新。

用户管理、有效期、订阅和 HTTPS API 在两种服务管理器下使用相同命令。NAT 自动配置使用 `/etc/conf.d/dun` 读取受保护的回源环境文件。已有自定义 OpenRC 配置时，自动配置会停止并提示。已启用 NAT 的测试机在升级后运行 `dun nat-origin status`，并用原客户端复测 WebSocket 节点。[NAT 自动配置](podman-nat.md#自动配置)

## 上游同步

`Prepare an upstream release integration` 工作流每天检查 byJoey/dun 的正式 Release，也可在 `helper` 分支通过 Actions 手动运行。它只快进 `main`，并为尚未合入 `helper` 的上游版本创建或复用 `sync/upstream-vX.Y.Z` PR。发现冲突时需要维护者在 PR 分支解决。可合并候选会执行 Debian 和 Alpine 检查、Go 竞态及依赖漏洞检查，并将结果写入 PR 对应的提交状态。

使用仓库的 Actions Token 自动创建 PR 需要在 **Settings → Actions → General → Workflow permissions** 启用 **Allow GitHub Actions to create and approve pull requests**。分支规则还需允许该工作流向 `main` 快进及创建 `sync/upstream-*` 分支。维护者审核 PR 后，选用 **Create a merge commit** 手动合并，以保留上游提交历史，再删除已合入的临时同步分支。候选版标签及正式发布由维护者按验收结果单独决定。
