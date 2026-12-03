#!/usr/bin/env bash
set -euo pipefail

# Bash reads script files incrementally. Run the entire script from an immutable
# string so editing this file cannot change what runs after a long measurement.
if [[ ${DUN_PERF_LAUNCH_SNAPSHOT:-0} != 1 ]]; then
    export DUN_PERF_LAUNCH_SNAPSHOT=1
    exec bash -c "$(<"$0")" "$0" "$@"
fi

main() {
if [[ $# -ne 2 ]]; then
    printf 'Usage: %s /absolute/path/to/sing-box /absolute/path/to/results\n' "$0" >&2
    exit 2
fi
if [[ $(id -u) != 0 ]]; then
    printf 'Run on an isolated Linux test machine as root to create mount, PID and network namespaces.\n' >&2
    exit 2
fi
export LC_ALL=C TZ=UTC GOWORK=off
export DUN_PERF_FIXTURE_TIME="${DUN_PERF_FIXTURE_TIME:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
repo=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
perf="$repo/perf"
singbox=$(realpath "$1")
out=$(realpath -m "$2")
go_bin=$(command -v go)
upstream=$(git -C "$repo" rev-parse --verify "${DUN_PERF_UPSTREAM:-v1.1.6}^{commit}")
helper=$(git -C "$repo" rev-parse --verify "${DUN_PERF_HELPER:-HEAD}^{commit}")
variant=${DUN_PERF_VARIANT:-baseline}
if [[ "$variant" != baseline && "$variant" != worktree ]]; then
    printf 'DUN_PERF_VARIANT must be baseline or worktree.\n' >&2
    exit 2
fi
load=${DUN_PERF_LOAD:-mixed}
workers=${DUN_PERF_WORKERS:-16}
pause_ms=${DUN_PERF_PAUSE_MS:-10}
if [[ "$load" == subscription && -z ${DUN_PERF_PAUSE_MS+x} ]]; then
    pause_ms=0
fi
if [[ "$load" != mixed && "$load" != subscription ]]; then
    printf 'DUN_PERF_LOAD must be mixed or subscription.\n' >&2
    exit 2
fi
if [[ ! "$workers" =~ ^([1-9]|[12][0-9]|3[012])$ || ! "$pause_ms" =~ ^(0|[1-9][0-9]{0,3})$ ]]; then
    printf 'DUN_PERF_WORKERS must be 1–32 and DUN_PERF_PAUSE_MS must be 0–9999.\n' >&2
    exit 2
fi
server_cpu=${DUN_PERF_SERVER_CPU:-0}
client_cpu=${DUN_PERF_CLIENT_CPU:-1}
idle_seconds=${DUN_PERF_IDLE_SECONDS:-36}
soak_seconds=${DUN_PERF_SOAK_SECONDS:-600}
if [[ ${DUN_PERF_IDLE_ONLY:-0} == 1 ]]; then
    if [[ ${DUN_PERF_SOAK_ONLY:-0} == 1 || ${DUN_PERF_DISK_ONLY:-0} == 1 ]]; then
        printf 'DUN_PERF_IDLE_ONLY cannot be combined with DUN_PERF_SOAK_ONLY or DUN_PERF_DISK_ONLY.\n' >&2
        exit 2
    fi
    soak_seconds=0
fi
umask 077
work=$(mktemp -d /var/tmp/dun-perf.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$out" "$work/bin" "$work/upstream" "$work/helper" "$work/volume" "$work/runner"
cp "$perf/measure.py" "$perf/telemetry.go.txt" "$perf/fixture.go.txt" "$work/runner/"

snapshot_worktree() {
    local file
    git -C "$repo" ls-files -z --cached --others --exclude-standard |
        while IFS= read -r -d '' file; do
            case "$file" in
                */*|*_test.go) continue ;;
                *.go|go.mod|go.sum|login.html) ;;
                *) continue ;;
            esac
            if [[ -L "$repo/$file" ]]; then
                printf 'Refusing worktree source symlink %s\n' "$file" >&2
                return 1
            fi
            if [[ -f "$repo/$file" ]]; then
                cp -- "$repo/$file" "$work/helper/$file"
            fi
        done
}

for revision in upstream helper; do
    if [[ "$revision" == helper && "$variant" == worktree ]]; then
        snapshot_worktree
    else
        git -C "$repo" -c core.autocrlf=false archive "${!revision}" | tar -xf - -C "$work/$revision"
    fi
    (
        cd "$work/$revision"
        if [[ "$revision" == helper ]]; then
            for file in *.go go.mod go.sum login.html; do
                [[ "$file" == *_test.go ]] || sha256sum -- "$file"
            done > "$out/helper-source.sha256"
        fi
        CGO_ENABLED=0 "$go_bin" build -trimpath -ldflags '-s -w' -o "$work/bin/$revision-plain" .
        cp "$work/runner/telemetry.go.txt" perf_telemetry.go
        CGO_ENABLED=0 "$go_bin" build -trimpath -ldflags '-s -w' -o "$work/bin/$revision" .
    )
done
mkdir "$work/fixture"
git -C "$repo" -c core.autocrlf=false archive "$helper" | tar -xf - -C "$work/fixture"
(
    cd "$work/fixture"
    cp "$work/runner/fixture.go.txt" perf_fixture.go
    CGO_ENABLED=0 "$go_bin" build -trimpath -ldflags '-s -w' -o "$work/bin/fixture" .
)
cp "$singbox" "$work/bin/sing-box"
{
    printf 'upstream=%s\nhelper=%s\nvariant=%s\nworktree_head=%s\n' "$upstream" "$helper" "$variant" "$(git -C "$repo" rev-parse HEAD)"
    "$go_bin" version
    "$singbox" version
    uname -srmo
    sed -n '/^model name/{p;q;}' /proc/cpuinfo
    lscpu -e=CPU,CORE,SOCKET
    printf 'server_cpu=%s\nclient_cpu=%s\nidle_seconds=%s\nsoak_seconds=%s\n' "$server_cpu" "$client_cpu" "$idle_seconds" "$soak_seconds"
    printf 'load=%s\nworkers=%s\npause_ms=%s\n' "$load" "$workers" "$pause_ms"
    printf 'fixture_time=%s\n' "$DUN_PERF_FIXTURE_TIME"
    stat -c '%n %s' "$work/bin/upstream-plain" "$work/bin/helper-plain" "$work/bin/sing-box" | sed "s|$work/bin/||"
} > "$out/environment.txt"

# The image is private to the namespace and contains only generated data.
truncate -s 1G "$work/disk.ext4"
mkfs.ext4 -q -F -m 0 "$work/disk.ext4"
scope=()
if [[ ${DUN_PERF_CGROUP:-1} == 1 ]]; then
    scope=(systemd-run --scope --quiet -p MemoryMax=128M -p MemorySwapMax=128M -p "AllowedCPUs=$server_cpu,$client_cpu")
fi
"${scope[@]}" unshare --mount --pid --fork --kill-child --mount-proc --net --propagation private bash -c '
    set -euo pipefail
    work=$1
    out=$2
    shift 2
    ip link set lo up
    mount -t tmpfs -o mode=0755 tmpfs /run
    mount -t tmpfs -o mode=0755 tmpfs /etc
    mkdir /etc/dun
    mount -o loop "$work/disk.ext4" "$work/volume"
    mkdir -m 0700 "$work/volume/bin"
    mount --bind "$work/volume" /etc/dun
    cp "$work/bin/upstream" "$work/bin/helper" "$work/bin/sing-box" /etc/dun/bin/
    cd "$work"
    "$work/bin/fixture" audit-fixtures "$work/configs"
    du -b "$work/configs/100/users.json" "$work/configs/100/sing-box.json" | sed "s|$work/configs/100/||" >> "$out/environment.txt"
    if [[ ${DUN_PERF_SOAK_ONLY:-0} != 1 && ${DUN_PERF_IDLE_ONLY:-0} != 1 ]]; then
        mkdir -m 0700 /etc/dun/audit-data /etc/dun/upgrade
        cp -a "$work/configs/100/." /etc/dun/audit-data/
        "$work/bin/fixture" audit-disk /etc/dun/upgrade "$work/bin/helper-plain" > "$out/disk.jsonl"
    fi
    if [[ ${DUN_PERF_DISK_ONLY:-0} != 1 ]]; then
        exec python3 "$work/runner/measure.py" "$work" "$out" "$@"
    fi
' bash "$work" "$out" "$server_cpu" "$client_cpu" "$idle_seconds" "$soak_seconds" "$load" "$workers" "$pause_ms"
}

main "$@"
