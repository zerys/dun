#!/bin/sh
# Install dun-helper from a tagged release. Upgrades use the installed dun command.
set -eu
umask 077
PATH=/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/bin:/usr/local/sbin
export PATH LC_ALL=C

repo=https://github.com/zerys/dun-helper
bindir=/usr/local/bin
target=$bindir/dun
configdir=/etc/dun
systemdir=/etc/systemd/system
systemcheck=/run/systemd/system
openrcdir=/etc/init.d
tty=/dev/tty
tags='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-helper\.[1-9][0-9]*(-rc\.[1-9][0-9]*)?$'

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

usage() {
    printf '%s\n' '用法：sh install.sh [vX.Y.Z-helper.N[-rc.N]]' \
        '      sh install.sh --migrate [vX.Y.Z-helper.N[-rc.N]]' \
        '省略版本时只使用 zerys/dun-helper 最新正式发布。' \
        '--migrate 迁移 systemd 或 OpenRC 上的上游 dun 1.1.5 或 1.1.6。已使用定制版时请运行 dun upgrade。'
}

migrate=no
if [ "${1:-}" = --migrate ]; then
    migrate=yes
    shift
fi
if [ "$#" -gt 1 ]; then
    usage >&2
    exit 1
fi
case "${1:-}" in
    -h|--help) usage; exit 0 ;;
esac
[ "$(id -u)" = 0 ] || fail '请用 root 运行'
[ "$(uname -s)" = Linux ] || fail '目前只发布 Linux amd64 和 arm64'
case "$(uname -m)" in
    x86_64|amd64) arch=amd64; elf_machine=3e00 ;;
    aarch64|arm64) arch=arm64; elf_machine=b700 ;;
    *) fail '目前只发布 Linux amd64 和 arm64' ;;
esac
asset=dun-linux-$arch
for cmd in curl sha256sum awk grep wc od cmp tr ln stat df mktemp chmod rm rmdir; do
    command -v "$cmd" >/dev/null 2>&1 || fail "缺少系统命令 $cmd，请使用具备所需命令的 Linux 环境"
done
if [ -d "$systemcheck" ] && command -v systemctl >/dev/null 2>&1; then
    manager=systemd
elif command -v rc-service >/dev/null 2>&1 && command -v rc-status >/dev/null 2>&1 && rc-status --runlevel >/dev/null 2>&1; then
    manager=openrc
else
    fail '需要正在运行的 systemd 或 OpenRC'
fi

existing() {
    [ -e "$1" ] || [ -L "$1" ]
}

ensure_fresh_install() {
    if existing "$target" || existing "$configdir" || command -v dun >/dev/null 2>&1; then
        fail '发现已有 dun 二进制或配置，请使用升级或迁移指南'
    fi
    for service in dun dun-sb; do
        if existing "$systemdir/$service.service" || existing "$systemdir/$service.service.d"; then
            fail "发现 $service 的 systemd 配置，请使用升级或迁移指南"
        fi
        if existing "$openrcdir/$service"; then
            fail "发现 $service 的现有服务，请使用升级或迁移指南"
        fi
        if [ "$manager" = systemd ]; then
            load=$(systemctl show --property=LoadState --value "$service.service" 2>/dev/null) || :
            [ "$load" = not-found ] || fail "已有 $service 服务，或无法确认 systemd 服务不存在"
        elif rc-service -e "$service" >/dev/null 2>&1; then
            fail "发现 $service 的 OpenRC 服务，请使用升级或迁移指南"
        fi
    done
}

# Only operate in a root-owned, non-symlink installation directory.
[ -d "$bindir" ] && [ ! -L "$bindir" ] || fail '安装目录不存在或为符号链接'
for dir in "${bindir%/*}" "$bindir"; do
    [ ! -L "$dir" ] || fail '安装目录的父路径为符号链接'
    owner=$(stat -c '%u' "$dir") || fail '无法检查安装目录归属'
    mode=$(stat -c '%a' "$dir") || fail '无法检查安装目录权限'
    [ "$owner" = 0 ] && [ "$((0$mode & 022))" -eq 0 ] || fail '安装目录需由 root 拥有，且其他用户不可写'
done

ensure_migration_source() {
    [ -f "$target" ] && [ ! -L "$target" ] && [ -x "$target" ] || fail '找不到可迁移的现有 dun 二进制'
    [ -d "$configdir" ] && [ ! -L "$configdir" ] || fail '找不到可迁移的 dun 配置目录'
    for config in state.json sing-box.json; do
        [ -f "$configdir/$config" ] && [ ! -L "$configdir/$config" ] || fail "迁移需要本地 $config"
    done
    owner=$(stat -c '%u' "$target") || fail '无法检查现有 dun 二进制归属'
    mode=$(stat -c '%a' "$target") || fail '无法检查现有 dun 二进制权限'
    [ "$owner" = 0 ] && [ "$((0$mode & 07022))" -eq 0 ] || fail '现有 dun 二进制的归属或权限不安全'
    installed=$("$target" version </dev/null 2>/dev/null) || fail '无法确认现有 dun 版本'
    case "$installed" in
        'dun 1.1.5'|'dun 1.1.6') ;;
        *) fail '仅可迁移上游 dun 1.1.5 或 1.1.6，已使用定制版时请运行 dun upgrade' ;;
    esac
}

if [ "$migrate" = yes ]; then
    ensure_migration_source
else
    ensure_fresh_install
fi
if ! ( : <"$tty" ) 2>/dev/null; then
    fail '请在交互式终端运行安装器'
fi

tag=${1:-}
if [ -z "$tag" ]; then
    redirect=$(curl --disable -fsS --proto '=https' --connect-timeout 10 --max-time 30 \
        -o /dev/null -w '%{redirect_url}' "$repo/releases/latest") || fail '未找到正式发布，请稍后重试或指定候选版本'
    case "$redirect" in
        "$repo/releases/tag/"*) tag=${redirect#"$repo/releases/tag/"} ;;
        *) fail '未找到正式发布，请稍后重试或指定候选版本' ;;
    esac
    case "$tag" in
        *-rc.*) fail '候选版需要明确指定版本' ;;
    esac
fi
case "$tag" in
    *[!0-9a-z.-]*) fail '版本须使用 vX.Y.Z-helper.N 或 vX.Y.Z-helper.N-rc.N' ;;
esac
[ "${#tag}" -le 80 ] && printf '%s\n' "$tag" | grep -Eq "$tags" || fail '版本须使用 vX.Y.Z-helper.N 或 vX.Y.Z-helper.N-rc.N'
version=${tag#v}

# Leave free space for the system and keep a hard bound on the streamed binary.
available=$(df -Pk "$bindir" | awk 'END { print $4 }')
case "$available" in
    ''|*[!0-9]*) fail '无法读取安装目录磁盘空间' ;;
esac
[ "$available" -ge 24576 ] || fail '安装目录至少需要 24 MiB 可用空间'
limit=$(( (available - 8192) * 1024 ))
if [ "$limit" -gt 67108864 ]; then
    limit=67108864
fi

staged=$(mktemp -d "$bindir/.dun-helper-install.XXXXXXXXXX") || fail '无法创建临时下载目录'
cleanup() {
    rm -f -- "$staged/$asset" "$staged/SHA256SUMS" "$staged/DUN-COMPAT.json" "$staged/required-sums" "$staged/generated-manifest"
    rmdir -- "$staged" 2>/dev/null || :
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

download() {
    (
        ulimit -f "$(( ($2 + 511) / 512 ))"
        curl --disable -fsSL --proto '=https' --proto-redir '=https' --max-redirs 5 \
            --connect-timeout 10 --max-time 120 --max-filesize "$2" \
            "$repo/releases/download/$tag/$1" -o "$staged/$1"
    ) || fail "下载 $1 失败"
    size=$(wc -c <"$staged/$1")
    [ "$size" -gt 0 ] && [ "$size" -le "$2" ] || fail "$1 文件大小无效"
}

download SHA256SUMS 32768

# Older releases have only the amd64 binary. Verify the selected binary and the shared manifest.
if ! awk -v selected="$asset" '
    NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-f]+$/ { bad = 1; next }
    {
        name = $2
        sub(/^\*/, "", name)
        if (++count[name] != 1 || (name != "dun-linux-amd64" && name != "dun-linux-arm64" && name != "DUN-COMPAT.json" && name != "install.sh")) {
            bad = 1
        } else if (name == selected || name == "DUN-COMPAT.json") {
            print $1 "  " name
        }
    }
    END { if (bad || count[selected] != 1 || count["dun-linux-amd64"] != 1 || count["DUN-COMPAT.json"] != 1 || count["install.sh"] != 1) exit 1 }
' "$staged/SHA256SUMS" >"$staged/required-sums"; then
    fail "SHA256SUMS 文件格式无效或缺少 Linux $arch 所需资产"
fi
download DUN-COMPAT.json 32768
download "$asset" "$limit"
(cd "$staged" && sha256sum -c required-sums) || fail '发行文件 SHA256 校验失败'

binary=$staged/$asset
elf=$(od -An -N 20 -t x1 "$binary" | tr -d '[:space:]')
case "$elf" in
    7f454c46020101*"$elf_machine") [ "${#elf}" = 40 ] || fail "候选二进制架构与 Linux $arch 不符" ;;
    *) fail "候选二进制架构与 Linux $arch 不符" ;;
esac
chmod 0755 "$binary"
reported=$("$binary" version </dev/null 2>/dev/null) || fail '候选二进制无法运行'
[ "$reported" = "dun-helper $version" ] || fail '候选二进制报告的版本与发行标签不符'
"$binary" upgrade manifest </dev/null >"$staged/generated-manifest" 2>/dev/null || fail '候选二进制无法生成兼容性清单'
cmp -s "$staged/generated-manifest" "$staged/DUN-COMPAT.json" || fail '兼容性清单与候选二进制不符'

if [ "$migrate" = yes ]; then
    # The verified candidate owns the migration lock, checks, snapshot and recovery.
    "$binary" upgrade migrate-upstream <"$tty"
    exit 0
fi

ensure_fresh_install
# Publishing through an exclusive hard link prevents clobbering an installation made during the download.
ln -T -- "$binary" "$target" || fail '无法原子安装 dun，现有目标未覆盖'
cleanup
trap - EXIT HUP INT TERM
exec "$target" <"$tty"
