#!/bin/sh
set -eu

tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
repo=https://github.com/zerys/dun-helper
MOCK_REAL_LN=$(command -v ln)
MOCK_NATIVE_ARCH=$(uname -m)
export MOCK_REAL_LN MOCK_NATIVE_ARCH
case "$MOCK_NATIVE_ARCH" in
    x86_64|amd64) native=amd64; other=arm64 ;;
    aarch64|arm64) native=arm64; other=amd64 ;;
    *) printf 'Unsupported test architecture: %s\n' "$MOCK_NATIVE_ARCH" >&2; exit 1 ;;
esac
asset=dun-linux-$native
mkdir "$tmp/mock" "$tmp/assets"

cat >"$tmp/mock/id" <<'EOF'
#!/bin/sh
printf '%s\n' 0
EOF
cat >"$tmp/mock/uname" <<'EOF'
#!/bin/sh
if [ "$1" = -s ]; then printf '%s\n' Linux; else printf '%s\n' "${MOCK_ARCH:-$MOCK_NATIVE_ARCH}"; fi
EOF
cat >"$tmp/mock/systemctl" <<'EOF'
#!/bin/sh
printf '%s\n' "${MOCK_STATE:-not-found}"
EOF
cat >"$tmp/mock/rc-status" <<'EOF'
#!/bin/sh
[ "$1" = --runlevel ] && [ "${MOCK_OPENRC:-}" = 1 ]
EOF
cat >"$tmp/mock/rc-service" <<'EOF'
#!/bin/sh
[ "$1" = -e ] && [ "$2" = "${MOCK_RC_SERVICE:-}" ]
EOF
cat >"$tmp/mock/stat" <<'EOF'
#!/bin/sh
if [ "$2" = '%u' ]; then printf '%s\n' 0; else printf '%s\n' 755; fi
EOF
cat >"$tmp/mock/df" <<'EOF'
#!/bin/sh
printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\nfixture 262144 0 %s 0%% /\n' "${MOCK_AVAILABLE:-262144}"
EOF
cat >"$tmp/mock/curl" <<'EOF'
#!/bin/sh
out=
url=
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) out=$2; shift ;;
        https://github.com/zerys/dun-helper/*) url=$1 ;;
    esac
    shift
done
case "$url" in
    */releases/latest) printf '%s' "${MOCK_REDIRECT:-}" ;;
    */releases/download/v1.1.5-helper.1-rc.1/*) cp "$MOCK_ASSETS/${url##*/}" "$out" ;;
    *) exit 1 ;;
esac
EOF
cat >"$tmp/mock/ln" <<'EOF'
#!/bin/sh
if [ "${MOCK_RACE:-}" = 1 ]; then
    for destination in "$@"; do :; done
    printf '%s\n' 'existing-dun' >"$destination"
fi
exec "$MOCK_REAL_LN" "$@"
EOF
chmod +x "$tmp/mock/"*

cat >"$tmp/fixture.go" <<'EOF'
package main

import (
	"fmt"
	"os"
)

func main() {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "version":
		fmt.Println("dun-helper 1.1.5-helper.1-rc.1")
	case len(os.Args) > 2 && os.Args[1] == "upgrade" && os.Args[2] == "manifest":
		fmt.Println(`{"version":"1.1.5-helper.1-rc.1","format":1}`)
	case len(os.Args) == 3 && os.Args[1] == "upgrade" && os.Args[2] == "migrate-upstream":
		if os.Getenv("MOCK_MIGRATION_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "migration rejected by verified candidate")
			os.Exit(1)
		}
		if err := os.WriteFile(os.Getenv("MOCK_MIGRATED"), []byte("candidate handled the migration\n"), 0600); err != nil {
			os.Exit(1)
		}
	default:
		if err := os.WriteFile(os.Getenv("MOCK_LAUNCHED"), []byte("menu opened\n"), 0600); err != nil {
			os.Exit(1)
		}
	}
}
EOF
for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$tmp/assets/dun-linux-$arch" "$tmp/fixture.go"
done
"$tmp/assets/$asset" upgrade manifest >"$tmp/assets/DUN-COMPAT.json"
cp install.sh "$tmp/assets/install.sh"

save_checksums() {
    (cd "$1" && sha256sum dun-linux-amd64 dun-linux-arm64 DUN-COMPAT.json install.sh >SHA256SUMS)
}
save_checksums "$tmp/assets"

new_case() {
    testdir=$tmp/$1
    mkdir -p "$testdir/bin" "$testdir/systemd" "$testdir/openrc"
    : >"$testdir/tty"
    export MOCK_ASSETS="$tmp/assets" MOCK_LAUNCHED="$testdir/launched" MOCK_MIGRATED="$testdir/migrated"
    unset MOCK_STATE MOCK_ARCH MOCK_REDIRECT MOCK_AVAILABLE MOCK_RACE MOCK_OPENRC MOCK_RC_SERVICE MOCK_MIGRATION_FAIL
    sed \
        -e "s|^PATH=.*|PATH=$tmp/mock:/usr/bin:/bin|" \
        -e "s|^bindir=.*|bindir=$testdir/bin|" \
        -e "s|^configdir=.*|configdir=$testdir/config|" \
        -e "s|^systemdir=.*|systemdir=$testdir/systemd|" \
        -e "s|^systemcheck=.*|systemcheck=$testdir/systemd|" \
        -e "s|^openrcdir=.*|openrcdir=$testdir/openrc|" \
        -e "s|^tty=.*|tty=$testdir/tty|" \
        install.sh >"$testdir/install.sh"
}

reject() {
    expected=$1
    shift
    if sh "$testdir/install.sh" "$@" >"$testdir/stdout" 2>"$testdir/stderr"; then
        printf 'Unexpected install success: %s\n' "$testdir" >&2
        exit 1
    fi
    if ! grep -F "$expected" "$testdir/stderr" >/dev/null; then
        cat "$testdir/stderr" >&2
        exit 1
    fi
    [ ! -e "$MOCK_LAUNCHED" ]
    [ ! -e "$MOCK_MIGRATED" ]
}

migration_source() {
    mkdir "$testdir/config"
    printf '%s\n' 'existing state' >"$testdir/config/state.json"
    printf '%s\n' 'existing sing-box config' >"$testdir/config/sing-box.json"
    printf '#!/bin/sh\nprintf "%%s\\n" "%s"\n' "$1" >"$testdir/bin/dun"
    chmod 0755 "$testdir/bin/dun"
}

tag=v1.1.5-helper.1-rc.1
new_case no-stable
reject '未找到正式发布'
[ ! -e "$testdir/bin/dun" ]

new_case explicit-rc-required
export MOCK_REDIRECT="$repo/releases/tag/$tag"
reject '候选版需要明确指定版本'

new_case old-tag
export MOCK_REDIRECT="$repo/releases/tag/v1.1.5-podman.8"
reject '版本须使用'
reject '版本须使用' v1.1.5-podman.8

new_case wrong-arch
export MOCK_ARCH=riscv64
reject '目前只发布 Linux amd64 和 arm64' "$tag"

new_case wrong-elf-machine
cp -r "$tmp/assets" "$testdir/wrong-machine"
export MOCK_ASSETS="$testdir/wrong-machine"
cp "$MOCK_ASSETS/dun-linux-$other" "$MOCK_ASSETS/$asset"
save_checksums "$MOCK_ASSETS"
reject "候选二进制架构与 Linux $native 不符" "$tag"
[ ! -e "$testdir/bin/dun" ]

new_case missing-architecture-checksum
cp -r "$tmp/assets" "$testdir/missing"
export MOCK_ASSETS="$testdir/missing"
awk -v selected="$asset" '$2 != selected' "$tmp/assets/SHA256SUMS" >"$MOCK_ASSETS/SHA256SUMS"
reject "缺少 Linux $native 所需资产" "$tag"

new_case duplicate-architecture-checksum
cp -r "$tmp/assets" "$testdir/duplicate"
export MOCK_ASSETS="$testdir/duplicate"
awk -v other="dun-linux-$other" '$2 == other { print }' "$tmp/assets/SHA256SUMS" >>"$MOCK_ASSETS/SHA256SUMS"
reject 'SHA256SUMS 文件格式无效' "$tag"

new_case unexpected-checksum-name
cp -r "$tmp/assets" "$testdir/unexpected"
export MOCK_ASSETS="$testdir/unexpected"
awk 'NR == 1 { print $1 "  ../unexpected" }' "$tmp/assets/SHA256SUMS" >>"$MOCK_ASSETS/SHA256SUMS"
reject 'SHA256SUMS 文件格式无效' "$tag"

new_case historical-amd64-only
cp -r "$tmp/assets" "$testdir/historical"
export MOCK_ASSETS="$testdir/historical"
rm "$MOCK_ASSETS/dun-linux-arm64"
(cd "$MOCK_ASSETS" && sha256sum dun-linux-amd64 DUN-COMPAT.json install.sh >SHA256SUMS)
export MOCK_ARCH=arm64
reject '缺少 Linux arm64 所需资产' "$tag"
if [ "$native" = amd64 ]; then
    export MOCK_ARCH=amd64
    sh "$testdir/install.sh" "$tag"
    cmp "$testdir/bin/dun" "$MOCK_ASSETS/$asset"
    [ "$(cat "$MOCK_LAUNCHED")" = 'menu opened' ]
fi

new_case low-space
export MOCK_AVAILABLE=24575
reject '至少需要 24 MiB' "$tag"

new_case preexisting-binary
printf '%s\n' 'preserve this' >"$testdir/bin/dun"
reject '发现已有 dun' "$tag"
[ "$(cat "$testdir/bin/dun")" = 'preserve this' ]

new_case preexisting-config
ln -s "$testdir/does-not-exist" "$testdir/config"
reject '发现已有 dun' "$tag"

new_case preexisting-service
export MOCK_STATE=loaded
reject '已有 dun 服务' "$tag"

new_case preexisting-openrc-service
rmdir "$testdir/systemd"
export MOCK_OPENRC=1 MOCK_RC_SERVICE=dun-sb
reject '发现 dun-sb 的 OpenRC 服务' "$tag"

new_case changed-hash
cp -r "$tmp/assets" "$testdir/corrupt"
export MOCK_ASSETS="$testdir/corrupt"
printf '%s\n' '{} ' >"$MOCK_ASSETS/DUN-COMPAT.json"
reject 'SHA256 校验失败' "$tag"
[ ! -e "$testdir/bin/dun" ]

new_case incompatible-manifest
cp -r "$tmp/assets" "$testdir/incompatible"
export MOCK_ASSETS="$testdir/incompatible"
printf '%s\n' '{}' >"$MOCK_ASSETS/DUN-COMPAT.json"
save_checksums "$MOCK_ASSETS"
reject '兼容性清单与候选二进制不符' "$tag"
[ ! -e "$testdir/bin/dun" ]

new_case atomic-race
export MOCK_RACE=1
reject '无法原子安装' "$tag"
[ "$(cat "$testdir/bin/dun")" = 'existing-dun' ]

new_case success
cp -r "$tmp/assets" "$testdir/native-only"
export MOCK_ASSETS="$testdir/native-only"
rm "$MOCK_ASSETS/dun-linux-$other"
export MOCK_ARCH=$native
sh "$testdir/install.sh" "$tag"
cmp "$testdir/bin/dun" "$MOCK_ASSETS/$asset"
[ "$(cat "$MOCK_LAUNCHED")" = 'menu opened' ]

new_case success-openrc
rmdir "$testdir/systemd"
export MOCK_OPENRC=1
sh "$testdir/install.sh" "$tag"
cmp "$testdir/bin/dun" "$MOCK_ASSETS/$asset"
[ "$(cat "$MOCK_LAUNCHED")" = 'menu opened' ]

new_case migrate-no-edition
reject '找不到可迁移的现有 dun' --migrate "$tag"

new_case migrate-wrong-edition
migration_source 'dun 1.1.5-podman.8'
reject '仅可迁移上游 dun 1.1.5 或 1.1.6' --migrate "$tag"

new_case migrate-no-manager
migration_source 'dun 1.1.5'
rmdir "$testdir/systemd"
reject '需要正在运行的 systemd 或 OpenRC' --migrate "$tag"

new_case migrate-openrc
migration_source 'dun 1.1.5'
rmdir "$testdir/systemd"
export MOCK_OPENRC=1
sh "$testdir/install.sh" --migrate "$tag"
[ "$(cat "$MOCK_MIGRATED")" = 'candidate handled the migration' ]
[ ! -e "$MOCK_LAUNCHED" ]
[ "$("$testdir/bin/dun" version)" = 'dun 1.1.5' ]
[ "$(cat "$testdir/config/sing-box.json")" = 'existing sing-box config' ]

new_case migrate-bad-hash
migration_source 'dun 1.1.6'
cp -r "$tmp/assets" "$testdir/corrupt"
export MOCK_ASSETS="$testdir/corrupt"
printf '%s\n' '{}' >"$MOCK_ASSETS/DUN-COMPAT.json"
reject 'SHA256 校验失败' --migrate "$tag"
[ "$("$testdir/bin/dun" version)" = 'dun 1.1.6' ]

new_case migrate-hook-failure
migration_source 'dun 1.1.5'
export MOCK_MIGRATION_FAIL=1
reject 'migration rejected by verified candidate' --migrate "$tag"
[ "$("$testdir/bin/dun" version)" = 'dun 1.1.5' ]
[ "$(cat "$testdir/config/state.json")" = 'existing state' ]

new_case migrate-success
migration_source 'dun 1.1.6'
sh "$testdir/install.sh" --migrate "$tag"
[ "$(cat "$MOCK_MIGRATED")" = 'candidate handled the migration' ]
[ ! -e "$MOCK_LAUNCHED" ]
[ "$("$testdir/bin/dun" version)" = 'dun 1.1.6' ]
[ "$(cat "$testdir/config/sing-box.json")" = 'existing sing-box config' ]
