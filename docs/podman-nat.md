# Podman/NAT 下的 Cloudflare WS 回源

上游 dun 的 CF WS 回源监听器按 TCP 对端地址检查 Cloudflare IP 网段。部分容器端口转发会把 TCP 对端改成容器网关，使原版 dun 在返回 HTTP 响应前关闭连接，Cloudflare 可能因此返回 520。通过外部请求与 `ss` 的时间关联确认这一现象后，再考虑启用兼容模式。

普通公网 VPS 及容器可以单独使用本地用户管理和独立 HTTPS 管理接口。需要管理接入时，见 [多用户管理与 HTTPS API](users.md#启用远程管理-api)。

兼容模式默认关闭。启用后，原 CF WS 监听端口改用 HTTPS。Cloudflare IP 网段仍按上游规则放行，其他对端必须同时匹配配置的单个网关 IP、`.ws.host` 和唯一有效的 `X-Dun-Origin-Auth` 密钥。放行的请求进入原有 WS、订阅或伪装站路由前会移除这个请求头。配置缺失或无效时，dun 保留原有 HTTP 监听和 Cloudflare IP 校验，并在提供了无效配置时记录诊断信息。

Cloudflare 使用 Full (strict) 验证回源证书。静态请求头仍是可重放的凭据，能从相同网关发起请求的人在拿到密钥后可冒用它。将密钥和私钥保存在仅管理员可读的位置，发现泄露时及时轮换。

## 部署前检查

本文以使用 systemd 的 Linux amd64 容器和已有 CF WS 节点为例。服务器仅需预编译文件和现有的轻量工具，配置中的主机名、端口和网关以实际观测为准。

```sh
uname -m
df -h /usr/local/bin /root
/usr/local/bin/dun version
systemctl is-active dun.service dun-sb.service
systemctl show -p ExecStart -p User -p FragmentPath -p DropInPaths dun.service
stat -c '%U:%G %a %n' /usr/local/bin/dun
```

如果已有 `jq`，可用 `jq '.ws | {host, port, pub_port, inner}' /etc/dun/state.json` 查看所需字段。`.ws.port` 是容器内 dun 的监听端口，`.ws.pub_port` 是 Cloudflare Origin Rule 指向的外部转发端口，`.ws.inner` 是本地 sing-box 的监听端口。

先在容器内观察 WS 端口，例如 `ss -tan '( sport = :8443 )'`。将示例端口改成 `.ws.port`，同时从容器外对目标域名重复发起 HTTPS 请求，并用请求时间和端口上的连接记录确认实际 TCP 对端。即使得到 520，也可用对应连接判断对端。默认路由网关仅供比对。若 `ss` 显示 `::ffff:` 前缀，可填写其对应的 IPv4 地址。无法确认对端时应先完成观测。

在切换前核对 Cloudflare DNS 已启用代理、Origin Rule 仍指向 `.ws.pub_port`，并用现有客户端验证 Reality、AnyTLS 和订阅。手动配置时也要记录目标主机原有的 SSL Configuration Rule 和请求头规则。保护含有密钥、节点链接或内部地址的记录。

## Cloudflare API Token 怎么配？

在 Cloudflare 的「用户 API 令牌」中创建或调整现有 Token。权限类别选 Zone，区域资源选「包含 → 特定区域」，只选节点使用的域名。

| 安装内容 | 需要的权限 |
| --- | --- |
| Reality、AnyTLS 或 Hy2 | Zone → Read、DNS → Edit，用来选择域名、写 DNS 解析和完成证书的 DNS 验证 |
| CF WS，包括菜单 4 的「三个一起装」 | 基础权限，再加 Origin Rules → Edit、Config Rules → Edit，用来设定回源端口和 WS 子域名的 SSL 配置 |
| CF WS 的 Podman/NAT 回源自动配置 | 保留现有 CF WS 权限，再加 **Transform Rules → Edit**（管理回源认证请求头规则）和 **SSL and Certificates → Edit**（签发及撤销 Origin CA 回源证书） |

已有 CF WS 节点运行 `nat-origin setup` 时，会用 `Zone → Read` 核对区域、用 `Config Rules → Edit` 配置主机级 SSL，并使用表中的两项新增权限。安装节点时使用的 DNS 和 Origin Rules 权限仍可保留。`nat-origin status` 只检查读取权限，写入权限由 `setup` 实际验证。CF WS 需要域名后台「网络」中的 WebSockets 开关处于开启状态，可手动打开。

## 下载、校验和备份

旧 Podman 定制版可用以下步骤安装已发布的桥接版 `v1.1.5-podman.8`，用于接入新仓库。在 root shell 中执行并记下显示的备份目录。已有上游原版节点时，使用原版迁移流程。[仓库迁移与版本选择](upgrade.md#从-podman-版本迁移) · [原版迁移](upgrade.md#从上游原版迁移)

```sh
(
  set -eu
  umask 077
  test "$(uname -m)" = x86_64
  test -f /usr/local/bin/dun
  test ! -L /usr/local/bin/dun
  test ! -L /etc/dun/nat-origin.env
  test ! -L /etc/systemd/system/dun.service.d/90-nat-origin.conf

  tag=v1.1.5-podman.8
  repo=zerys/dun-helper
  release="https://github.com/$repo/releases/download/$tag"
  download_dir=$(mktemp -d /root/dun-podman-download.XXXXXX)
  trap 'rm -f -- "$download_dir/dun-linux-amd64" "$download_dir/SHA256SUMS" "$download_dir/DUN-COMPAT.json"; rmdir -- "$download_dir"' EXIT
  cd "$download_dir"
  curl -fsSL "$release/dun-linux-amd64" -o dun-linux-amd64
  curl -fsSL "$release/SHA256SUMS" -o SHA256SUMS
  curl -fsSL "$release/DUN-COMPAT.json" -o DUN-COMPAT.json
  expected_sums=$(grep -E '  (dun-linux-amd64|DUN-COMPAT[.]json)$' SHA256SUMS)
  test "$(sha256sum dun-linux-amd64 DUN-COMPAT.json)" = "$expected_sums"

  backup=$(mktemp -d /root/dun-pre-podman.XXXXXX)
  cp -p -- /usr/local/bin/dun "$backup/dun"
  cp -p -- /etc/dun/state.json /etc/dun/sing-box.json "$backup/"
  for file in /etc/dun/users.json /etc/dun/user-api.sha256 /etc/dun/user-api-https.json /etc/dun/cf.json /etc/dun/acme-account.key; do
    if [ -f "$file" ]; then
      cp -p -- "$file" "$backup/"
    fi
  done
  for dir in /etc/dun/nat-origin /etc/dun/cert; do
    if [ -d "$dir" ]; then
      cp -pR -- "$dir" "$backup/"
    fi
  done
  if [ -f /etc/dun/nat-origin.env ]; then
    cp -p -- /etc/dun/nat-origin.env "$backup/"
  fi
  dropin=/etc/systemd/system/dun.service.d/90-nat-origin.conf
  if [ -f "$dropin" ]; then
    cp -p -- "$dropin" "$backup/"
  fi
  systemctl cat dun.service > "$backup/dun.service.txt"
  printf '升级前备份目录 %s\n' "$backup"

  staged=$(mktemp /usr/local/bin/.dun-podman.XXXXXX)
  trap 'rm -f -- "$staged" "$download_dir/dun-linux-amd64" "$download_dir/SHA256SUMS" "$download_dir/DUN-COMPAT.json"; rmdir -- "$download_dir"' EXIT
  cp -- dun-linux-amd64 "$staged"
  chown --reference=/usr/local/bin/dun "$staged"
  chmod --reference=/usr/local/bin/dun "$staged"
  test "$("$staged" version)" = "dun ${tag#v}"
  test "$("$staged" upgrade manifest)" = "$(cat DUN-COMPAT.json)"
  printf '已校验版本 %s\n' "$("$staged" version)"
  mv -f -- "$staged" /usr/local/bin/dun
)
```

替换后重启 `dun.service`，让运行中的监听器载入新版本。若提示运行中的进程和已安装的二进制不一致，先完成这次重启再检查。这个过程沿用节点、sing-box 与订阅配置。

```sh
systemctl restart dun.service
/usr/local/bin/dun version
systemctl is-active dun.service dun-sb.service
```

**已启用 NAT 回源时**，保留 `/etc/dun/nat-origin.env`、systemd drop-in 和 `/etc/dun/nat-origin/` 中的证书、密钥与 `automation.json`。重启后直接查看状态及健康检查，继续使用现有 Cloudflare 规则。`.6` 及以上可在主菜单 `19` 进行定制版自升级。 [定制版自升级](upgrade.md) · [用户数据与回滚](users.md#升级与回滚)

## 交互式管理

以 root 身份运行 `dun`，进入主菜单 `22. Cloudflare NAT 回源管理`。入口旁的「已启用」「未启用」或「配置异常」来自本地配置。二级菜单显示 WS 域名、配置的 NAT 网关、证书状态和到期时间，以及当前菜单会话内最近一次健康检查结果。回源 SSL 模式以主动检查结果为准。初次进入时，健康检查和回源模式可能显示尚未确认。

| 选项 | 操作 | 对应命令 |
| --- | --- | --- |
| 1 | 确认监听器实际看到的 TCP 对端后启用 | `dun nat-origin setup --gateway IP` |
| 2 | 检查状态及回源健康 | `dun nat-origin status` |
| 3 | 确认后轮换回源认证密钥 | `dun nat-origin rotate` |
| 4 | 确认后停用并恢复配置 | `dun nat-origin disable` |
| 5 | 返回主菜单 | |

打开菜单只读取本地状态。需要检查 Cloudflare 规则、HTTPS 回源和 WebSocket 时，选择「查看状态及健康检查」。首次启用前先按部署前检查观察实际 TCP 对端。若菜单列出默认路由网关，仅用作比对。启用、轮换和停用期间，WS 连接可能短暂中断。

## 自动配置

在 root shell 先运行只读检查，随后将示例 IP 改为实际观测到的对端。自动化使用 dun 已保存的 Cloudflare 凭据和 WS 配置。空的 `/etc/dun/nat-origin.env` 和现有标准 systemd drop-in 可以直接复用。已启用的手动配置应继续按原流程维护，或先安全停用再切换到自动管理。

包含 OpenRC 适配的版本也可在 Alpine 上运行下列命令。自动化为 `/etc/conf.d/dun` 添加受管理的引导内容，从 `/etc/dun/nat-origin.env` 读取回源所需的环境变量。已有自定义服务脚本配置会触发检查失败，保留原文件。停用时恢复配置前的服务文件。下方手动部署示例使用 systemd。

```sh
/usr/local/bin/dun nat-origin status
/usr/local/bin/dun nat-origin setup --gateway 192.0.2.1
/usr/local/bin/dun nat-origin status
```

`status` 会诊断目标区域、Origin CA 和规则的读取权限。未能直接认定的 `404/10003` 会通过同一区域、同一阶段的版本查询复核。确认缺少规则集时，`status` 会报告，`setup` 会自动初始化。若复核也失败，错误会分别显示入口和版本查询的 HTTP 状态及可安全显示的原因。 [Cloudflare 规则集版本 API](https://developers.cloudflare.com/ruleset-engine/rulesets-api/view/#list-all-versions-of-a-ruleset)

菜单和命令行使用同一组权限。请按 API 提示核对现有 Token 的区域范围及缺失权限。 [权限表](#cloudflare-api-token-怎么配)

`setup` 备份本地文件和涉及的 Cloudflare 规则，生成独立密钥及证书所需的私钥和 CSR，并在需要时为当前 WS 主机申请 Origin CA 证书。它只重启 `dun.service`，先验证本地 HTTPS 和证书，再设置并回读主机级 Full (strict)，然后启用会覆盖客户端同名头的认证规则。完成前会经 Cloudflare 测试 HTTPS 和 WebSocket `101`。Origin Rule、代理 DNS 和全区 SSL 设置沿用原有配置。切换期间 WS 连接可能短暂中断。

对同一个 TCP 对端重复执行 `setup` 会复核现有部署。自动签发的 Origin CA 证书有效期为 365 天，由管理员安排更新。密钥轮换只更换认证请求头的密钥，证书仍按菜单显示的到期时间管理。

实机上的 `.3` 已验证认证规则、TLS 和 WebSocket `101`。完整验收还要用原客户端验证节点认证和实际流量，检查浏览器访问情况，并复测订阅、Reality、AnyTLS 和两个服务的状态。Origin CA 签发实测曾返回 `HTTP 401 / 1016`，重试成功，原因未确认。若再次出现，按输出核对已保存的 Token、目标区域和 `SSL and Certificates → Edit`。

### 自动轮换和回滚

```sh
/usr/local/bin/dun nat-origin rotate
```

轮换从暂时关闭认证头开始，更新本地密钥和重启服务后，再确认严格回源并启用新的认证头。切换期间经过 NAT 的 WS 请求可能暂时被拒绝。轮换失败会尝试恢复原密钥。如果原密钥已确认泄露，先用 `disable` 停用，再用 `setup` 生成新密钥。

```sh
/usr/local/bin/dun nat-origin disable
```

`disable` 先关闭本次管理的认证头，恢复目标主机有关的规则及本地文件，再重启 dun。一开始就有的空环境文件和标准 drop-in 会按原样恢复。若故障使恢复无法完成，`/etc/dun/nat-origin/automation.json` 会保留，可以在解决报错后再次执行 `disable`。中断的轮换也可用 `rotate` 恢复。事务备份可能含有私密内容，保留其 `0600` 权限，避免直接展示或分享。降级到上游版本前，先完成 `disable`，再用下载时备份的二进制替换。

启用兼容模式时，定制版会拦截已知会改写回源规则的操作，包括重新应用 WS 端口、移除或安装 WS、迁移 Cloudflare 区域。需要调整时，先停用 NAT 回源，完成调整并重新确认实际 TCP 对端后再启用。升级兼容的定制版时可保持 NAT 回源启用。`dun update` 更新的是 sing-box。 [定制版自升级](upgrade.md)

## 手动配置

无法使用自动化时，可按下面的步骤在 Cloudflare 控制台和容器里配置。使用现有的 DNS、WS 端口和节点。

### 准备回源证书和 Cloudflare 规则

1. 为 `.ws.host` 签发 Cloudflare Origin CA 证书，或使用 Cloudflare 信任的公有 CA 证书。证书的 SAN 必须覆盖该主机名，PEM 证书文件应包含所需的中间证书。Cloudflare Origin CA 证书适用于经 Cloudflare 代理的 DNS 记录，DNS-only 访问者的浏览器通常不信任该 CA。现有 Reality/AnyTLS 证书的域名及路径可能不同。为 WS 使用单独的文件并保护好私钥。 [Cloudflare Origin CA](https://developers.cloudflare.com/ssl/origin-configuration/origin-ca/)
2. 在可信设备上用密码学安全随机源生成 32 字节随机值并以 64 个小写十六进制字符保存。可使用可信设备已有的 `openssl rand -hex 32`。通过受保护的编辑器或密码管理器处理密钥，避免出现在命令参数、共享终端输出、日志或 GitHub。
3. 在 Cloudflare 为目标 WS 主机名准备 Request Header Transform Rule，暂时禁用。匹配式示例为 `(http.host eq "ws.example.com" and ssl)`。`ssl` 将凭据限制在经 HTTPS 抵达 Cloudflare 的请求，避免访客以 HTTP 访问时把凭据发往明文回源。使用 **Set static** 设置 `X-Dun-Origin-Auth`，值为上一步的密钥。确认规则顺序使最终值覆盖客户端提供的同名请求头，并应用于 WebSocket 初始 Upgrade 请求。 [Cloudflare 请求头转换规则](https://developers.cloudflare.com/rules/transform/request-header-modification/) · [Cloudflare `ssl` 字段](https://developers.cloudflare.com/ruleset-engine/rules-language/fields/reference/ssl/)
4. 为同一主机准备 Cloudflare Configuration Rule，将 SSL 模式设置为 **Full (strict)**。上游安装 WS 时会为该主机创建 Flexible 规则，应更新原规则或确认新规则生效的优先级。核对现有 Origin Rule 仍指向 `.ws.pub_port`，原始 WS 主机名用于回源 HTTP Host 和 TLS 证书验证。 [Cloudflare Full (strict)](https://developers.cloudflare.com/ssl/origin-configuration/ssl-modes/full-strict/) · [Cloudflare Origin Rules](https://developers.cloudflare.com/rules/origin-rules/)

在维护窗口重启 dun 并先启用该主机的 Full (strict) 规则。确认该主机的有效回源模式和 TLS 证书后，再启用包含密钥的请求头规则。切换期间 CF WS 连接可能短暂中断。

### 配置 systemd 后重启

将 PEM 证书和私钥安全地放到 `/etc/dun/nat-origin/`，将目录权限设为 `0700`，文件权限设为 `0600`。上游 `dun.service` 默认以 root 运行，自定义运行用户时需让该用户可读取证书和私钥。确认这些路径未被其他服务占用。

```sh
install -d -m 0700 /etc/dun/nat-origin
install -d -m 0755 /etc/systemd/system/dun.service.d
if [ ! -e /etc/dun/nat-origin.env ]; then
  (umask 077; set -C; : > /etc/dun/nat-origin.env)
fi
```

仅在首次配置时创建环境文件，随后用本机受控编辑器填入四个值。示例中的网关地址和密钥占位符都需要替换。

```ini
DUN_NAT_GATEWAY=192.0.2.1
DUN_ORIGIN_TOKEN=<64个小写十六进制字符>
DUN_ORIGIN_TLS_CERT=/etc/dun/nat-origin/cert.pem
DUN_ORIGIN_TLS_KEY=/etc/dun/nat-origin/key.pem
```

在 `/etc/systemd/system/dun.service.d/90-nat-origin.conf` 写入以下内容。

```ini
[Service]
EnvironmentFile=/etc/dun/nat-origin.env
```

确认 Cloudflare 两项规则已经准备好，然后重启 dun。按前述顺序启用该主机的规则。部署期间无需重建节点或重启 `dun-sb.service`。

```sh
systemctl daemon-reload
systemctl restart dun.service
systemctl is-active dun.service dun-sb.service
journalctl -u dun.service -n 30 --no-pager
```

### 验证回源和节点

1. 先从容器内验证回源端口的 TLS 证书。将下例的主机名和 `.ws.port` 改为实际值。使用 Cloudflare Origin CA 时，增加 `-CAfile /path/to/cloudflare-origin-ca-root.pem`，CA 文件从 Cloudflare 官方文档取得。期望证书校验成功。 [Cloudflare Origin CA 根证书](https://developers.cloudflare.com/ssl/origin-configuration/origin-ca/#cloudflare-origin-ca-root-certificate)

   ```sh
   ws_host=ws.example.com
   ws_port=8443
   openssl s_client -connect "127.0.0.1:$ws_port" -servername "$ws_host" \
     -verify_hostname "$ws_host" -verify_return_error -brief </dev/null
   ```

   可在已具备 `openssl` 的可信环境测试实际转发端口。TLS 证书验证用于确认监听器和证书可用。TLS 握手完成后，来自 localhost 的 HTTPS 请求仍须通过回源来源校验。
2. 从外网用 HTTPS 访问目标域名，核对实际请求抵达回源且 520 消失。`/` 的预期响应取决于伪装站配置。520 仍在时依次核对请求头规则、实际对端地址、有效的 SSL 模式和证书、原有 Origin Rule 端口及代理 DNS。
3. 在专用客户端或 WebSocket 测试工具上访问 `wss://` 的真实主机名和 `.ws.path`，核对 Upgrade 返回 HTTP `101`。也可在可信终端把下例 URL 改为客户端使用的 HTTPS 握手地址，按该地址使用边缘端口。收到 `101` 后等待超时符合该测试的预期。然后用原有节点做一次完整的连接和流量测试，以验证 dun 到 sing-box 的链路。若仅 WS 握手失败，继续核对路径、Upgrade 请求和本地 `.ws.inner` 的监听。

   ```sh
   curl --http1.1 --silent --max-time 8 --dump-header - --output /dev/null \
     -H 'Connection: Upgrade' -H 'Upgrade: websocket' \
     -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
     'https://ws.example.com/replace-with-existing-ws-path'
   ```

4. 在授权的测试环境中，用指定网关来源直接向 HTTPS 回源发送缺失、错误或重复密钥的请求，预期请求被拒绝。核对非 Cloudflare 且非指定网关的请求无法凭 `CF-Connecting-IP` 或 `X-Forwarded-For` 获得访问。可用可控后端确认授权请求中已移除 `X-Dun-Origin-Auth`。
5. 复测现有订阅、Reality 和 AnyTLS。确认两个服务均为 `active`，用 `df -h` 和 `free -h` 核对磁盘与内存。分享问题日志前移除凭据、节点路径、UUID 和订阅链接。

### 手动回滚与密钥轮换

若部署失败，先关闭本次添加的 Cloudflare 请求头规则，然后将该主机的回源 SSL 恢复到部署前记录的模式。若调整过 Origin Rule，将其恢复到原值。将 `backup` 改为下载步骤记录的目录，恢复原二进制、移走本次新增的 drop-in 和环境文件，然后重新加载配置并重启 dun。原版防护恢复后，原有 NAT 520 可能重新出现。

```sh
(
  set -eu
  umask 077
  backup=/root/dun-pre-podman.REPLACE_ME
  test -f "$backup/dun"
  staged=$(mktemp /usr/local/bin/.dun-rollback.XXXXXX)
  trap 'rm -f -- "$staged"' EXIT
  cp -p -- "$backup/dun" "$staged"
  mv -f -- "$staged" /usr/local/bin/dun
  dropin=/etc/systemd/system/dun.service.d/90-nat-origin.conf
  if [ -f "$backup/90-nat-origin.conf" ]; then
    cp -p -- "$backup/90-nat-origin.conf" "$dropin"
  elif [ -f "$dropin" ]; then
    mv -- "$dropin" "$backup/90-nat-origin.conf.disabled"
  fi
  if [ -f "$backup/nat-origin.env" ]; then
    cp -p -- "$backup/nat-origin.env" /etc/dun/nat-origin.env
  elif [ -f /etc/dun/nat-origin.env ]; then
    mv -- /etc/dun/nat-origin.env "$backup/nat-origin.env.disabled"
  fi
  systemctl daemon-reload
  systemctl restart dun.service
  /usr/local/bin/dun version
  systemctl is-active dun.service dun-sb.service
)
```

复测原有协议及订阅。备份目录含私密配置，保留一个可用回滚版本并适时清理废弃密钥。轮换时生成新密钥，在同一维护窗口更新 `nat-origin.env` 和 Cloudflare 静态请求头，重启 `dun.service` 后复测 HTTPS 回源和 WS。切换期间两端密钥短暂不一致会拒绝 NAT 请求。该 WS 证书独立于 dun 自己的证书续期，替换证书和私钥后也需重启 `dun.service`。

手动配置由操作者维护。调整上游 WS 规则前，先关闭包含密钥的请求头规则，停用本地兼容模式，并等 Full (strict) 恢复生效后再启用认证头。
