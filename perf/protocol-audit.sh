#!/usr/bin/env bash
set -euo pipefail

main() {
if [[ $# != 2 ]]; then
  printf 'Usage: %s /path/to/go /path/to/sing-box-1.14.7-linux-amd64-musl.tar.gz\n' "$0" >&2
  exit 2
fi

go_bin=$(realpath "$1")
sing_archive=$(realpath "$2")
harness=$(cd "$(dirname "$0")" && pwd)
repo=$(git -C "$harness" rev-parse --show-toplevel)
umask 077
scratch=$(mktemp -d /tmp/dun-protocol-audit.XXXXXXXX)
trap 'rm -rf -- "$scratch"' EXIT

baseline=$(git -C "$repo" rev-parse --verify "${DUN_PERF_UPSTREAM:-v1.1.6}^{commit}")
candidate=$(git -C "$repo" rev-parse --verify "${DUN_PERF_HELPER:-HEAD}^{commit}")
candidate_source=${DUN_PERF_VARIANT:-commit}
if [[ $candidate_source != commit && $candidate_source != worktree ]]; then
  printf 'DUN_PERF_VARIANT must be commit or worktree.\n' >&2
  return 2
fi
export GOTOOLCHAIN=local CGO_ENABLED=0 GOWORK=off LC_ALL=C
mkdir "$scratch/runner"
cp -- "$harness/protocol-audit.py" "$harness/protocol-config.go.txt" "$harness/fixture.go.txt" "$scratch/runner/"

snapshot_worktree() {
  local file destination=$1
  git -C "$repo" ls-files -z --cached --others --exclude-standard |
    while IFS= read -r -d '' file; do
      case "$file" in
        */*|*\\*|*_test.go) continue ;;
        *.go|go.mod|go.sum|login.html) ;;
        *) continue ;;
      esac
      if [[ -L $repo/$file ]]; then
        printf 'Refusing worktree source symlink %s.\n' "$file" >&2
        return 1
      fi
      if [[ -f $repo/$file ]]; then
        cp --no-dereference -- "$repo/$file" "$destination/$file"
        if [[ -L $destination/$file || ! -f $destination/$file ]]; then
          printf 'Worktree source changed type while snapshotting %s.\n' "$file" >&2
          return 1
        fi
      fi
    done
}

build() {
  local revision=$1 name=$2
  local build_dir="$scratch/$name"
  mkdir "$build_dir"
  if [[ $name == candidate && $candidate_source == worktree ]]; then
    snapshot_worktree "$build_dir"
    candidate_fingerprint=$(cd "$build_dir" && sha256sum -- *.go go.mod go.sum login.html | sha256sum | cut -d' ' -f1)
  else
    git -C "$repo" -c core.autocrlf=false archive "$revision" | tar -xf - -C "$build_dir"
  fi
  if [[ -L $build_dir/state.go || ! -f $build_dir/state.go ]] || ! grep -Eq '^[[:space:]]*baseDir[[:space:]]*=[[:space:]]*"/etc/dun"[[:space:]]*$' "$build_dir/state.go"; then
    printf 'Unable to verify the dun configuration path for %s.\n' "$revision" >&2
    return 1
  fi
  sed -i "s|= \"/etc/dun\"|= \"$scratch/fixture/1\"|" "$build_dir/state.go"
  if ! grep -Fq -- "= \"$scratch/fixture/1\"" "$build_dir/state.go"; then
    printf 'Unable to isolate the dun configuration path for %s.\n' "$revision" >&2
    return 1
  fi
  cp "$scratch/runner/protocol-config.go.txt" "$build_dir/perf_protocol_config.go"
  if [[ $name == candidate ]]; then
    cp "$scratch/runner/fixture.go.txt" "$build_dir/perf_fixture.go"
  fi
  (cd "$build_dir" && "$go_bin" build -buildvcs=false -trimpath -o "$scratch/$name-dun" .)
}

sing_sha=eeefe94753321ecf679d5f12e5e7c287889304be50a7185b975a55a6e900fc39
printf '%s  %s\n' "$sing_sha" "$sing_archive" | sha256sum --check --status
tar -xOzf "$sing_archive" sing-box-1.14.7-linux-amd64-musl/sing-box > "$scratch/sing-box"
chmod 0755 "$scratch/sing-box"
build "$baseline" baseline
build "$candidate" candidate
"$scratch/candidate-dun" audit-fixtures "$scratch/fixture"
"$scratch/baseline-dun" audit-protocol-config > "$scratch/baseline.json"
"$scratch/candidate-dun" audit-protocol-config > "$scratch/candidate.json"
cmp "$scratch/baseline.json" "$scratch/candidate.json"
"$scratch/sing-box" check -c "$scratch/baseline.json"

printf '# upstream %s\n# helper %s\n' "$baseline" "$candidate"
printf '# candidate source %s\n' "$candidate_source"
if [[ $candidate_source == worktree ]]; then
  printf '# frozen candidate source-list sha256: %s\n' "$candidate_fingerprint"
fi
printf '# default-user configs byte-identical: '
sha256sum "$scratch/baseline.json" | cut -d' ' -f1
if [[ ${DUN_AUDIT_PROTO_PAIR_CONTROL:-0} == 1 ]]; then
  printf '# sing-box archive sha256: %s\n' "$sing_sha"
  printf '# sing-box binary sha256: '
  sha256sum "$scratch/sing-box" | cut -d' ' -f1
fi
if [[ ${DUN_AUDIT_PROTO_ONLY:-} == hy2 ]]; then
  python3 - "$scratch/fixture/1/state.json" <<'PY'
import json
import sys

with open(sys.argv[1]) as state:
    hy2 = json.load(state)["hy2"]
print("# Hysteria2 Gecko packet ranges server %d–%d bytes, client %d–%d bytes" % (
    hy2.get("min_pkt", 0), hy2.get("max_pkt", 0), hy2.get("cmin_pkt", 0), hy2.get("cmax_pkt", 0),
))
PY
fi
"$go_bin" version | sed 's/^/# /; s/^# $/#/'
"$scratch/sing-box" version | sed 's/^/# /; s/^# $/#/'
unshare --net -- bash -euc '
  ip link set lo up
  ip addr add 173.245.48.5/32 dev lo
  ip addr add 192.0.2.10/32 dev lo
  exec python3 "$1" "$2"
' -- "$scratch/runner/protocol-audit.py" "$scratch"
# Stop after the frozen function has run, without reading the script again.
exit
}

main "$@"
