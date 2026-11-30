# 多用户管理与 HTTPS API

在 root 终端运行 `dun`，进入 `23. 用户管理`。这里可查看账号、添加用户、切换启用状态、删除用户、调整有效期和协议、获取节点及订阅，以及管理远程 API。主菜单 `22` 仍用于 NAT 回源管理。

新增用户使用现有的 Reality、CF WS、AnyTLS 或 Hysteria2 入站。每个用户独立使用 UUID 或认证密码，并获得独立订阅 URL。监听地址、端口、域名、证书、Reality 服务端密钥、Cloudflare 规则及同一 Hysteria2 监听器的混淆参数由现有节点共用。`dun` 是受保护的原有账号，也可用 `default` 指定。该账号继续使用原有节点凭据和订阅地址。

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

API 默认停用。启用需已运行的 Cloudflare NAT HTTPS WS 回源，并复核该主机的 Full (strict) 规则。远程请求继续经过已有的 Cloudflare 来源或 NAT 回源认证，并核对目标主机和 TLS。API 使用独立的管理 Token，持久保存 SHA256 摘要。

```sh
dun api enable
dun api status
dun api rotate
dun api disable
dun api help
```

启用或轮换时，终端会显示一次新 Token，请立即存入密码管理器。轮换后旧 Token 失效。将 Token 放入 `Authorization: Bearer <API_TOKEN>` 请求头。它具有完整用户管理权限，订阅用户无需知道它。也不要将 Cloudflare Token、NAT 回源密钥或节点凭据用于此接口。

### 请求与重试

向 WS 主机发送 `POST /api/v1/users`，请求体为单个 JSON 对象，`Content-Type` 为 `application/json`。使用这个精确路径，避免附带查询参数。`user` 接受用户名或用户 ID。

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

以下 Bash 示例从标准输入传入管理 Token，避免它出现在命令参数中。将 `ws.example.org` 替换为实际 WS 主机。

```bash
IFS= read -r -s -p '管理 API Token: ' DUN_USER_API_TOKEN
printf '\n'
api_host=ws.example.org
dun_api() {
  printf 'header = "Authorization: Bearer %s"\n' "$DUN_USER_API_TOKEN" |
    curl --config - --silent --show-error --max-time 15 \
      -H 'Content-Type: application/json' --data-binary "$1" \
      "https://$api_host/api/v1/users"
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

首次安装 `.6` 时按发布指南校验并替换二进制，再重启 `dun.service`。已有用户、默认账号和 NAT 回源继续沿用现有配置。`.6` 及以上可通过主菜单 `19` 进行兼容的定制版更新和回滚。 [首次升级步骤](podman-nat.md#下载校验和备份) · [定制版自升级](upgrade.md)

新增用户保存在 `/etc/dun/users.json`，API 摘要在 `/etc/dun/user-api.sha256`，配置事务使用 `/etc/dun/users-transaction.json`。把用户库和相关备份视为敏感文件，以 `0600` 保存，保留配置恢复需要的数据。不要把生成的 `sing-box.json` 当成用户库编辑。应用失败时，dun 尝试恢复上一份配置，若未完成请保留事务文件并检查服务状态。

手工退回 `.4` 或更早版本前，在当前定制版中停用远程管理 API，逐个删除新增用户，检查 sing-box 已应用撤销，再运行 `dun user check-downgrade`。确认通过后，才换回原版二进制并重启 `dun.service`。直接删除 `users.json` 或替换旧二进制可能让仍在 sing-box 运行配置中的凭据继续生效。保留需要的私密备份，重新启用旧用户数据时先核查已撤销账号。
