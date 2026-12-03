#!/usr/bin/env bash
set -euo pipefail

script=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.github/workflows/sync-upstream.sh
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT

export GIT_CONFIG_GLOBAL="$tmp/gitconfig"
export GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME='Sync test' GIT_AUTHOR_EMAIL='sync@example.test'
export GIT_COMMITTER_NAME=$GIT_AUTHOR_NAME GIT_COMMITTER_EMAIL=$GIT_AUTHOR_EMAIL
export GITHUB_REPOSITORY=zerys/dun-helper GITHUB_REF=refs/heads/helper
export PR_URL=https://github.com/zerys/dun-helper/pull/42
mkdir "$tmp/mock"
export PATH="$tmp/mock:$PATH"

cat >"$tmp/mock/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
    'api repos/byJoey/dun/releases/latest')
        cat "$MOCK_RELEASE"
        ;;
    'pr list')
        [[ "$*" == *'--repo zerys/dun-helper --base helper --head sync/upstream-v1.2.3 --state open'* ]]
        if [[ -f "$MOCK_PR_BODY" ]]; then
            printf '%s\n' "$PR_URL"
        fi
        ;;
    'pr create')
        [[ "$*" == *'--repo zerys/dun-helper --base helper --head sync/upstream-v1.2.3'* ]]
        [[ ! -f "$MOCK_PR_BODY" && "${*: -2:1}" == --body-file ]]
        [[ "${MOCK_REJECT_CREATE:-}" != 1 ]]
        cp "${@: -1}" "$MOCK_PR_BODY"
        printf '%s\n' "$PR_URL"
        ;;
    *)
        printf 'Unexpected gh command: %s\n' "$*" >&2
        exit 1
        ;;
esac
EOF
chmod +x "$tmp/mock/gh"

commit_file() {
    local file=$1 content=$2
    printf '%s\n' "$content" >"$seed/$file"
    git -C "$seed" add "$file"
    git -C "$seed" commit -qm "$content"
}

setup_case() {
    case_dir=$tmp/$1
    case_kind=$2
    seed=$case_dir/seed
    origin=$case_dir/origin.git
    upstream=$case_dir/upstream.git
    checkout=$case_dir/checkout
    mkdir "$case_dir"
    git init -q --bare --initial-branch=main "$origin"
    git init -q --bare --initial-branch=main "$upstream"
    git init -q --initial-branch=main "$seed"
    git -C "$seed" remote add origin "$origin"
    git -C "$seed" remote add upstream "$upstream"
    commit_file shared.txt base
    base=$(git -C "$seed" rev-parse HEAD)

    git -C "$seed" switch -qc helper
    if [[ "$case_kind" == conflict ]]; then
        commit_file shared.txt helper
    else
        commit_file helper.txt helper
    fi
    helper=$(git -C "$seed" rev-parse HEAD)
    git -C "$seed" push -q origin helper

    git -C "$seed" switch -q main
    if [[ "$case_kind" == divergent ]]; then
        commit_file mirror.txt local-main
    fi
    original_main=$(git -C "$seed" rev-parse HEAD)
    git -C "$seed" push -q origin main

    git -C "$seed" switch -q --detach "$base"
    commit_file shared.txt upstream
    release_sha=$(git -C "$seed" rev-parse HEAD)
    git -C "$seed" tag -am release v1.2.3
    commit_file unreleased.txt unreleased
    git -C "$seed" push -q upstream HEAD:refs/heads/main refs/tags/v1.2.3
    git clone -q --branch helper "$origin" "$checkout"
    upstream_path=$(git -C "$upstream" rev-parse --absolute-git-dir)
    git -C "$checkout" config "url.$upstream_path.insteadOf" https://github.com/byJoey/dun.git
    export GITHUB_OUTPUT="$case_dir/output" GITHUB_STEP_SUMMARY="$case_dir/summary"
    export MOCK_RELEASE="$case_dir/release" MOCK_PR_BODY="$case_dir/pr"
    printf '%s\n' '{"tag_name":"v1.2.3","draft":false,"prerelease":false}' >"$MOCK_RELEASE"
}

sync() {
    : >"$GITHUB_OUTPUT"
    : >"$GITHUB_STEP_SUMMARY"
    (cd "$checkout" && bash "$script") >"$case_dir/log" 2>&1
}

sync_ok() {
    if ! sync; then
        cat "$case_dir/log" >&2
        exit 1
    fi
}

remote_rev() {
    git -C "$origin" rev-parse --verify "refs/heads/$1"
}

branch=sync/upstream-v1.2.3
setup_case clean clean
sync_ok
candidate=$(remote_rev "$branch")
[[ "$(remote_rev main)" == "$release_sha" ]]
[[ "$(remote_rev helper)" == "$helper" ]]
[[ "$(git -C "$origin" log -1 --format=%P "$candidate")" == "$helper $release_sha" ]]
grep -Fx "candidate=$candidate" "$GITHUB_OUTPUT"
grep -Fx 'pull_request=42' "$GITHUB_OUTPUT"
grep -F 'Fast-forwarded main' "$GITHUB_STEP_SUMMARY"
grep -F "Integration pull request $PR_URL" "$GITHUB_STEP_SUMMARY"

# A later run keeps an existing integration branch and its pull request.
git -C "$seed" fetch -q origin "$branch"
git -C "$seed" switch -q --detach FETCH_HEAD
commit_file resolution.txt maintainer
resolution=$(git -C "$seed" rev-parse HEAD)
git -C "$seed" push -q origin "HEAD:refs/heads/$branch"
sync_ok
[[ "$(remote_rev "$branch")" == "$resolution" ]]
grep -Fx "candidate=$resolution" "$GITHUB_OUTPUT"

git -C "$seed" push -q origin HEAD:refs/heads/helper
sync_ok
[[ ! -s "$GITHUB_OUTPUT" ]]
grep -F 'helper already contains' "$GITHUB_STEP_SUMMARY"

setup_case conflict conflict
sync_ok
[[ "$(remote_rev main)" == "$release_sha" ]]
[[ "$(remote_rev helper)" == "$helper" ]]
[[ "$(remote_rev "$branch")" == "$release_sha" ]]
grep -Fx 'candidate=' "$GITHUB_OUTPUT"
grep -Fx 'shared.txt' "$MOCK_PR_BODY"
grep -F '@zerys' "$MOCK_PR_BODY"
grep -F 'cannot test a merged commit yet' "$GITHUB_STEP_SUMMARY"

setup_case conflict-retry conflict
if MOCK_REJECT_CREATE=1 sync; then
    printf 'Unexpected success with pull request creation disabled\n' >&2
    exit 1
fi
[[ "$(remote_rev "$branch")" == "$release_sha" && ! -e "$MOCK_PR_BODY" ]]
grep -F 'Allow GitHub Actions to create' "$GITHUB_STEP_SUMMARY"
sync_ok
grep -Fx 'shared.txt' "$MOCK_PR_BODY"
grep -F '@zerys' "$MOCK_PR_BODY"

setup_case divergent divergent
sync_ok
[[ "$(remote_rev main)" == "$original_main" ]]
candidate=$(remote_rev "$branch")
grep -Fx "candidate=$candidate" "$GITHUB_OUTPUT"
grep -F 'main has diverged' "$GITHUB_STEP_SUMMARY"

setup_case protected clean
cat >"$origin/hooks/update" <<'EOF'
#!/bin/sh
[ "$1" != refs/heads/main ]
EOF
chmod +x "$origin/hooks/update"
sync_ok
[[ "$(remote_rev main)" == "$original_main" ]]
candidate=$(remote_rev "$branch")
grep -Fx "candidate=$candidate" "$GITHUB_OUTPUT"
grep -F 'GitHub rejected the fast-forward of main' "$GITHUB_STEP_SUMMARY"

setup_case invalid invalid
for rejected in \
    '{"tag_name":"v1.2.3","draft":true,"prerelease":false}' \
    '{"tag_name":"v1.2.3","draft":false,"prerelease":true}' \
    '{"tag_name":"v1.2.3-rc.1","draft":false,"prerelease":false}'; do
    printf '%s\n' "$rejected" >"$MOCK_RELEASE"
    if sync; then
        printf 'Unexpected success with an invalid upstream release\n' >&2
        exit 1
    fi
    [[ "$(remote_rev main)" == "$original_main" && ! -e "$MOCK_PR_BODY" ]]
done
