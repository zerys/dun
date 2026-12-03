# 多用户管理与 HTTPS API

在 root 终端运行 `dun`，进入 `23. 用户管理`。这里可查看账号、添加用户、切换启用状态、删除用户、调整有效期和协议、获取节点及订阅，以及管理远程 API。主菜单 `22` 仍用于 NAT 回源管理。

新增用户使用现有的 Reality、CF WS、AnyTLS 或 Hysteria2 入站。每个用户独立使用 UUID 或认证密码，有订阅站点时也会获得独立订阅 URL。监听地址、端口、域名、证书、Reality 服务端密钥、Cloudflare 规则及同一 Hysteria2 监听器的混淆参数由现有节点共用。`dun` 是受保护的原有账号，也可用 `default` 指定。该账号继续使用原有节点凭据和订阅地址。用户管理与 NAT 回源是独立功能，普通 VPS 或容器可直接在终端管理用户。

## 命令行管理

以下示例以 `alice` 为操作对象。可以用用户名或由 `status` 显示的用户 ID 定位账号。

```sh
dun user status
dun user status alice
dun user add
dun user add --protocols reality,ws --expires 30 alice
dun user set-protocols alice anytls,hy2
dun user set-expire alice +30
dun user disable alice
dun user enable alice
dun user links alice
dun user delete alice
```

`add` 省略名称时自动命名，省略协议时授权创建当时已安装的全部协议。新增协议后，可按需更新已有账号的授权列表。协议名称为 `reality`、`ws`、`anytls`、`hy2`，也可用 `all` 选择当前已安装的全部协议。最多可新增 256 个账号。用户名支持英文字母、数字、连字符和下划线，须以字母或数字开头，最多 48 字符，比较时忽略大小写。

`links` 仅供 root 终端或通过管理 API 认证的管理员调用。它输出节点链接及可用的 v2rayN 和 Mihomo/Clash 订阅，请通过私密渠道交给对应用户。订阅 URL 本身是访问凭据。订阅沿用原有优选 IP 和格式。WS 安装时使用 Cloudflare WS 域名，否则使用 Reality 的 HTTPS 站点。只有 AnyTLS 或 Hysteria2 时可获取节点链接，订阅需要已有的 WS 或 Reality 站点。禁用、到期或删除后的订阅返回 HTTP 404。

当操作改变入站认证配置时，dun 校验新配置并重启 sing-box。短暂重启会断开该 sing-box 进程正在处理的代理连接。配置成功应用后，被禁用、删除或到期用户的旧凭据将无法重新认证。若人工操作报告应用失败，请按错误信息核查运行状态和回滚结果。

### 有效期

到期时间按 UTC 保存。单独指定 `YYYY-MM-DD` 代表当天 `00:00:00Z` 到期，也可填带时区的 RFC3339 时间。

| 值 | 生效方式 |
| --- | --- |
| `permanent` 或 `0` | 永久有效 |
| `30` | 自当前 UTC 时间起 30 天 |
| `+30` | 未过期时从原到期点延长 30 天，已过期时从当前 UTC 时间重新计算 |
| `-10` | 从原到期点扣减 10 天，扣到过去即到期 |

永久账号需要先设定到期时间，再用 `+N` 或 `-N` 调整。续期允许自然到期且未被手动禁用的账号恢复使用。手动禁用的账号仍需 `enable`，而过期账号也必须先取得新的有效期。订阅从到期时刻起拒绝访问。dun 启动即检查到期账号，运行中每 30 秒巡检一次，代理凭据在下一次成功应用时撤销。两个服务独立启动，冷启动时 sing-box 可能先载入上次保存的配置。保持 `dun.service` 运行以执行撤销。若配置正忙会稍后重试。若到期撤销应用失败，dun 会尝试停止 sing-box，避免过期凭据继续生效，并记录故障等待恢复。

## 启用远程管理 API

API 默认停用。普通 Debian KVM、LXC 和 Podman 可用 dun 自带的管理 HTTPS 监听器。已有可信 HTTPS 站点可通过 HTTPS 转发到本机管理监听器。仅安装 Reality、AnyTLS 或 Hysteria2 时同样适用。这两种接入方式用你提供的证书，管理流量独立于节点入站及 Cloudflare 配置。Cloudflare 相关权限仅适用于原有节点安装和 NAT HTTPS 接入。已有 Cloudflare NAT HTTPS 接入也可继续使用。

各接入共用独立的管理 Token，dun 只保存 SHA256 摘要。启用或轮换时终端会显示一次新 Token，请存入密码管理器。轮换后旧 Token 失效。将 Token 放入 `Authorization: Bearer <API_TOKEN>` 请求头。它具有完整用户管理权限，仅由管理员保管。

### 独立 HTTPS 监听器

以 root 身份建立 `/etc/dun/user-api-https.json`，权限设为 `0600`。以下示例把监听绑定在回环地址，适合已有 HTTPS 站点或本地验证。直接供管理客户端连接时，把 `listen` 改为指定的可达 IP 及空闲 TCP 端口，并按需放行防火墙和云安全组。可显式绑定 `0.0.0.0:9443` 或 `[::]:9443`。

```json
{
  "listen": "127.0.0.1:9443",
  "host": "api.example.org",
  "cert_file": "/etc/dun/management-tls/fullchain.pem",
  "key_file": "/etc/dun/management-tls/privkey.pem"
}
```

| 字段 | 用法 |
| --- | --- |
| `listen` | 数字 IP 加端口。IPv6 地址使用方括号，例如 `[::1]:9443` |
| `host` | 管理客户端访问的 FQDN 或数字 IP，须包含在证书 SAN 内。配置中的 IPv6 地址不加方括号 |
| `cert_file`、`key_file` | 已签发证书链和匹配私钥的绝对 PEM 路径。私钥可设为 `0600`，或设为 `0640` 并仅授权受信任的组读取 |
| `ca_file` | 私有 CA 签发时填写 CA 证书的绝对 PEM 路径。dun 用它验证信任链，远程客户端也须信任该 CA。省略时使用系统信任库 |

确认配置和证书由 root 管理，再重启 dun 以读取独立 HTTPS 配置。运行 `dun api enable` 时，dun 启动 TLS 监听并验证本地接入。已有管理 Token 时，重启后用 `dun api status` 核对接入，无需轮换。

```sh
chmod 0600 /etc/dun/user-api-https.json
systemctl restart dun.service
```

OpenRC 环境使用 `rc-service dun restart`。更新证书或私钥后重启 dun 以载入新文件。直接接入的示例地址为 `https://api.example.org:9443/api/v1/users`。

### 复用现有 HTTPS 站点

如果已有反向代理，可以保留 `127.0.0.1:9443`，在现有 HTTPS 虚拟主机中仅转发 `/api/v1/users`，并保留请求方法、请求体及 `Authorization`。代理连接回环地址时也使用 HTTPS，发送与 dun 配置 `host` 匹配的 Host 和 TLS SNI，并开启证书验证。下面以现有 Nginx 站点为例，将 CA 路径改为能验证 dun 监听器证书的系统或私有 CA 信任包。

```nginx
location = /api/v1/users {
    proxy_pass https://127.0.0.1:9443;
    proxy_ssl_server_name on;
    proxy_ssl_name api.example.org;
    proxy_ssl_verify on;
    proxy_ssl_trusted_certificate /etc/ssl/certs/ca-certificates.crt;
    proxy_set_header Host api.example.org;
    proxy_set_header Authorization $http_authorization;
    proxy_cache off;
}
```

公网管理客户端访问现有 HTTPS 站点的 `https://api.example.org/api/v1/users`。代理只在 HTTPS 虚拟主机中开放该路径，且日志应避开认证头和请求体。

### 保留 Cloudflare NAT HTTPS 接入

已有 CF WS 和 NAT 回源的服务器可沿用原域名、Full (strict) 规则及管理 Token。原有 Cloudflare 来源或 NAT 回源认证、Host 检查和 TLS 检查继续生效。缺少独立监听配置时，`dun api enable` 和 `dun api status` 按原方式核对 NAT HTTPS 及 Full (strict)。配置独立监听器后，这两个命令检查独立 HTTPS 接入，已有 NAT HTTPS 接入仍可并行使用。两种接入共用同一个启用状态及管理 Token。[Cloudflare NAT 部署](podman-nat.md)

### 管理命令

```sh
dun api enable
dun api status
dun api rotate
dun api disable
dun api help
```

`enable` 用于启用管理 API，`rotate` 用于更换管理 Token。`disable` 立即撤销管理 Token，并通知 dun 关闭独立 HTTPS 监听。启用、轮换和停用期间，dun 和 sing-box 继续运行。首次添加或改动独立 HTTPS 配置后，需重启 dun 读取配置。

### 请求与重试

向管理 HTTPS 入口发送 `POST /api/v1/users`，请求体为单个 JSON 对象，`Content-Type` 为 `application/json`。使用这个精确路径，避免附带查询参数。`user` 接受用户名或用户 ID。

| `action` | 字段 | 返回 |
| --- | --- | --- |
| `status` | 可选 `user` | 用户列表 `users` 或单个 `user`，包含状态、协议、到期时间和是否受保护 |
| `add` | 可选 `name`（兼容 `user`）、`expires` 或 `days`、`protocols` | 新用户的非敏感信息 |
| `disable` | `user` | 禁用后的用户信息 |
| `enable` | `user` | 恢复后的用户信息 |
| `delete` | `user` | 删除的用户信息 |
| `set_expire` | `user`，以及 `expires` 或 `days` | 更新后的用户信息 |
| `set_protocols` | `user`、`protocols` 数组 | 更新后的用户信息 |
| `links` | `user` | `links` 内含 `links`、可用的 `v2ray_subscription` 和 `clash_subscription`，响应含凭据 |
| `help` | 无 | `valid_actions`、各字段说明及重试说明 |

`days` 使用整数，`30` 设置自现在起 30 天，`-10` 从原到期点扣减，`0` 设为永久。JSON 数字没有 `+30` 写法，延长有效期用 `"expires":"+30"`。`protocols` 例如 `["reality","ws"]`。`set_protocols` 可用 `[]` 撤去所有协议授权。

写操作必须提供唯一的 `request_id`，也可用 `Idempotency-Key` 请求头，两者同时提供时须一致。ID 长度为 1–64 字符，可用英文字母、数字、点、连字符和下划线。客户端超时后服务器仍可能完成操作，应当用原 ID 和相同请求重试，特别是 `add` 和相对有效期操作。同一个 ID 对应同一操作，服务端保留最多 256 条、有效期 24 小时的处理记录。记录未过期且已满时，新写请求暂时被拒绝。

以下 Bash 示例从标准输入传入管理 Token，避免它出现在命令参数中。将 `api_url` 替换为实际 HTTPS 管理地址。使用私有 CA 时给 `curl` 指定对应的 `--cacert` 文件。

```bash
IFS= read -r -s -p '管理 API Token: ' DUN_USER_API_TOKEN
printf '\n'
api_url=https://api.example.org:9443/api/v1/users
dun_api() {
  printf 'header = "Authorization: Bearer %s"\n' "$DUN_USER_API_TOKEN" |
    curl --config - --silent --show-error --max-time 15 \
      -H 'Content-Type: application/json' --data-binary "$1" \
      "$api_url"
}
dun_api '{"action":"help"}'
dun_api '{"action":"status"}'
dun_api '{"action":"add","name":"alice","protocols":["reality","ws"],"days":30,"request_id":"example-add-alice-001"}'
dun_api '{"action":"set_expire","user":"alice","expires":"+30","request_id":"example-extend-alice-001"}'
unset DUN_USER_API_TOKEN
```

只在可信终端执行 `{"action":"links","user":"alice"}`。接口响应带 `Cache-Control: private, no-store`。如果已有自定义 Cloudflare 或中间代理缓存规则，请确保这些规则对 `/api/v1/*` 及 `/subscriptions/*` 尊重 `Cache-Control`。

成功响应包含 `"ok":true`。新增返回 `201`，其余成功操作返回 `200`。失败时响应含 `"ok":false` 及 `error`。合法 Token 下，省略或填写未知 `action` 会得到 `400` 和完整帮助。

| HTTP | 常见原因 |
| --- | --- |
| `400` / `415` | JSON、字段、请求 ID 或内容类型错误 |
| `401` | 管理 Token 缺失或不匹配 |
| `403` | 尝试改动受保护的默认账号，或读取已停用或到期用户的链接 |
| `404` / `405` | 用户不存在、管理入口当前不可用或请求方法错误 |
| `409` | 用户名或请求 ID 冲突，或已达新增用户数量上限 |
| `413` | 请求体超过 8 KiB |
| `429` | 并发或频率达到限制 |
| `503` | 配置正忙、写入无法应用或需要检查服务器状态 |

## 升级与回滚

现有 Podman 版本先按指南迁移到桥接版，再更新到已经发布的 dun-helper 版本。已有用户、默认账号、独立 HTTPS、管理 Token 和 NAT 回源继续沿用现有配置。上游原版迁移后，原节点账号成为受保护的默认账号。兼容升级与回滚可通过主菜单 `19` 管理。[Podman 仓库迁移](upgrade.md#从-podman-版本迁移) · [原版迁移](upgrade.md#从上游原版迁移)

新增用户保存在 `/etc/dun/users.json`，API 摘要在 `/etc/dun/user-api.sha256`，独立 HTTPS 配置在 `/etc/dun/user-api-https.json`，用户配置事务使用 `/etc/dun/users-transaction.json`。把用户库和相关备份视为敏感文件，以 `0600` 保存，保留配置恢复需要的数据。不要把生成的 `sing-box.json` 当成用户库编辑。应用失败时，dun 尝试恢复上一份配置，若未完成请保留事务文件并检查服务状态。

存在独立 HTTPS 配置时，`.7` 会阻止回退至 `.6` 或更早版本。要回滚，请先移除独立 HTTPS 配置并重启 dun，核对本地管理或原有 Cloudflare NAT HTTPS 可用，再执行回滚。原有管理 Token 可供 Cloudflare NAT HTTPS 入口继续使用。

手工退回 `.4` 或更早版本前，在当前定制版中停用远程管理 API，逐个删除新增用户，检查 sing-box 已应用撤销，再运行 `dun user check-downgrade`。确认通过后，才换回原版二进制并重启 `dun.service`。直接删除 `users.json` 或替换旧二进制可能让仍在 sing-box 运行配置中的凭据继续生效。保留需要的私密备份，重新启用旧用户数据时先核查已撤销账号。
