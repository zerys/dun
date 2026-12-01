# 定制版 dun 自升级和回滚

适用于已安装 `v1.1.5-podman.6` 或更新定制版的 Linux amd64、systemd 环境。从 `.5` 或更早版本首次安装增强版时，按发布指南手工校验并替换二进制，再重启 `dun.service`。[首次安装步骤](podman-nat.md#下载校验和备份)

## 检查与安装

以 root 身份运行 `dun`，选择 `19`，也可直接运行 `dun upgrade` 进入同一个菜单。升级源固定为 `zerys/dun` 的 GitHub Releases，包括带 **Pre-release** 标记的定制版。最新版本按 `v主版本.次版本.修订版本-podman.编号` 的数值顺序选择。 [GitHub Releases](https://github.com/zerys/dun/releases)

| 命令 | 操作 |
| --- | --- |
| `dun upgrade check` | 查看已安装版本和最新定制版 |
| `dun upgrade latest` | 确认后更新到最新定制版 |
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
