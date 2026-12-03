# dun-helper 升级、迁移与回滚

自升级适用于 Linux amd64、systemd 环境。仓库由 `zerys/dun` 迁移到 `zerys/dun-helper`，维护分支改为 `helper`。已安装的命令、服务和配置路径继续使用 `dun`、`dun.service`、`dun-sb.service` 和 `/etc/dun`。[上游项目](https://github.com/byJoey/dun)

## 从 Podman 版本迁移

`v1.1.5-podman.8` 是仓库迁移的桥接版。旧版自升级器固定使用改名前的仓库地址。仍运行 `.7` 或更早 Podman 版本的系统请从 `zerys/dun-helper` 的 `.8` 发布页下载 `dun-linux-amd64`、`SHA256SUMS` 和 `DUN-COMPAT.json`，按手工步骤校验并替换二进制。[桥接版发行页](https://github.com/zerys/dun-helper/releases/tag/v1.1.5-podman.8) · [手工安装桥接版](podman-nat.md#下载校验和备份)

桥接版的版本输出为 `dun 1.1.5-podman.8`。确认两个服务均为 `active`，已启用 NAT 回源时执行 `dun nat-origin status` 核对运行状态。此后即可使用 `dun upgrade`，继续使用原有用户、API Token、证书与 Cloudflare 规则。

## 从上游原版迁移

迁移入口适用于由 systemd 管理的 Linux amd64 上游官方 `1.1.5` 或 `1.1.6` 安装。先确认原有节点和订阅可用，再在 root 终端运行。迁移会校验候选版资产和本机上游二进制，备份原版及本地配置，然后原子替换 dun 二进制并重启 `dun.service`。继续使用现有 sing-box、已配置的端口和域名、证书、节点凭据及订阅。候选版发布并提供安装器后，就可以明确指定标签试迁移。

```bash
dun version
systemctl is-active dun.service dun-sb.service
bash <(curl -fsSL https://github.com/zerys/dun-helper/releases/download/v1.1.6-helper.1-rc.1/install.sh) --migrate v1.1.6-helper.1-rc.1
dun version
systemctl is-active dun.service dun-sb.service
dun upgrade verify-data
dun user status
dun upgrade list
```

Netcup 测试机迁移前应显示 `dun 1.1.6`，迁移成功后应显示 `dun-helper 1.1.6-helper.1-rc.1`。两次检查的服务输出都应为两行 `active`，迁移后的数据检查应输出 `dun upgrade data OK`。`dun user status` 应能识别已有的受保护默认账号。用原客户端复查节点与订阅，确认无需重新导入。`dun upgrade list` 会列出已保留的原版回滚备份。[原版回滚条件](#失败与回滚)

## 候选版与正式版

仓库切换后，桥接版起的自升级器从 `zerys/dun-helper` 获取发行版。`dun upgrade latest` 优先选择已发布正式版，新版正式标签使用 `vX.Y.Z-helper.N`。正式版发布前，自动选择仍只提供桥接版。候选版 `v1.1.6-helper.1-rc.1` 供明确选择的环境测试，发布后可指定安装。

```sh
dun upgrade install v1.1.6-helper.1-rc.1
```

首个正式版计划使用 `v1.1.6-helper.1`，需先完成候选版验收。当前发行页只列桥接版或候选版时，请按其发布说明继续运行桥接版或明确选择测试版本。正式版发布后，已安装桥接版的系统可用 `dun upgrade latest` 更新，新系统可使用正式版安装脚本。[发行列表](https://github.com/zerys/dun-helper/releases) · [安装脚本](../README.md#安装和迁移)

## 候选版验收

候选版构建发布后，分别验证以下三条路径。逐项记录入口、版本、服务和客户端结果，分享记录时隐藏凭据、订阅 URL 和私钥。任一项失败时，保留相关备份和故障输出，按对应流程回滚或修复。完成三条路径后再发布正式版。

| 路径 | 通过条件 |
| --- | --- |
| 新 Linux amd64 测试机 | 按 README 明确指定候选版执行新装，确认菜单返回、配置一个节点后两个服务运行、客户端能使用节点。本地用户管理可用，NAT 回源与远程 API 初始停用 |
| 生产桥接版 `.8` | 运行下列升级命令。两个服务均为 `active`，保留的节点、订阅、用户、到期时间有效，已部署的 NAT 回源通过状态检查，既有管理 API 仍能用原 Token 完成只读请求 |
| Netcup 原版 `1.1.6` | 按[原版迁移步骤](#从上游原版迁移)迁移。确认原有客户端的节点和订阅继续可用，默认账号正常，且在迁移后尚未加入增强版管理数据时验证原版备份回滚。两个版本均须通过服务状态及客户端检查 |

生产桥接版的命令如下。只有已启用 NAT 回源或管理 API 的部署才执行对应状态检查。

```sh
dun version
systemctl is-active dun.service dun-sb.service
dun upgrade install v1.1.6-helper.1-rc.1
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

升级前检查系统架构和可用磁盘空间，从同一个发布版本下载预编译二进制、`SHA256SUMS` 和 `DUN-COMPAT.json`。校验通过后，dun 备份当前二进制与本地配置，将新二进制在同一个文件系统内原子替换，然后重启 `dun.service`。升级后核对主进程已载入新二进制、两个服务仍在运行，且新二进制可以读取已有用户及回源配置。设置了独立 HTTPS 管理监听器时，也会验证本地 HTTPS 接入。已启用 NAT 回源时，会核验本地 TLS 和公网 WebSocket 握手。由 dun 管理的回源另外核对 Cloudflare Full (strict) 和认证请求头。已有用户、节点、订阅、有效期、管理凭据、证书及 Cloudflare 规则继续使用。

自升级只安装声明支持当前数据格式的定制版。遇到不兼容的格式时会停止，历史版本没有兼容性声明时也不会自动安装。需要转换数据格式的版本须先按对应发行说明处理。

本地备份保存在 `/etc/dun/upgrade-backups`，包含原二进制及配置快照，包括存在的用户库、管理 API 配置及 NAT 文件。备份中可能含有节点凭据和私钥，应仅由 root 访问。正常情况下最多保留两份成功备份，操作期间会暂时保留本次回滚所需的额外备份。

## 失败与回滚

升级后的检查失败时，dun 会核对数据是否变化，再尝试恢复刚备份的二进制并重启 `dun.service`。如果更新被中断，可在核对提示后用 `dun upgrade rollback` 恢复。若检测到数据漂移或报告回滚失败，保留受保护的备份，检查 `systemctl status dun.service` 和服务日志，并先查明差异。分享日志时移除凭据、节点路径和订阅链接。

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

`v1.1.6-helper.1-rc.1` 的原版迁移和自升级仅适用于 systemd。使用包含 OpenRC 适配的发行版后，Linux amd64 上的官方原版 `1.1.5` 和 `1.1.6` 也可执行 `install.sh --migrate TAG`，已安装增强版可用同一组 `dun upgrade` 命令。Alpine 默认 shell 可用 `curl -fsSLo install.sh URL` 下载目标版本的安装脚本，然后用 `sh install.sh` 执行。迁移时附加 `--migrate TAG`。

OpenRC 使用 `dun` 和 `dun-sb` 服务。可用以下命令检查运行状态与开机自启。升级只重启 `dun`，备份沿用 `/etc/dun/upgrade-backups` 并包含现有的服务脚本和 `/etc/conf.d/` 中对应的服务配置。

```sh
rc-service dun status
rc-service dun-sb status
rc-update show default
dun upgrade verify-data
```

用户管理、有效期、订阅和 HTTPS API 在两种服务管理器下使用相同命令。NAT 自动配置使用 `/etc/conf.d/dun` 读取受保护的回源环境文件，手写的 OpenRC 服务配置保留原样。[NAT 自动配置](podman-nat.md#自动配置)

## 上游同步

`Prepare an upstream release integration` 工作流每天检查 byJoey/dun 的正式 Release，也可在 `helper` 分支通过 Actions 手动运行。它只快进 `main`，并为尚未合入 `helper` 的上游版本创建或复用 `sync/upstream-vX.Y.Z` PR。发现冲突时需要维护者在 PR 分支解决。可合并候选会执行 Debian 和 Alpine 检查、Go 竞态及依赖漏洞检查，并将结果写入 PR 对应的提交状态。

使用仓库的 Actions Token 自动创建 PR 需要在 **Settings → Actions → General → Workflow permissions** 启用 **Allow GitHub Actions to create and approve pull requests**。分支规则还需允许该工作流向 `main` 快进及创建 `sync/upstream-*` 分支。工作流只创建和更新检查结果，PR 合并和正式发布仍由维护者执行。
