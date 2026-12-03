#!/usr/bin/env bash
set -euo pipefail

repo=zerys/dun-helper
upstream=byJoey/dun
if [[ "${GITHUB_REPOSITORY:-}" != "$repo" || "${GITHUB_REF:-}" != refs/heads/helper ]]; then
    printf 'Run this workflow on the helper branch of %s.\n' "$repo" >&2
    exit 1
fi

summarize() {
    printf '%s\n' "$1" | tee -a "$GITHUB_STEP_SUMMARY"
}

describe_conflicts() {
    printf '@zerys, resolve these conflicts on the pull request branch. This run cannot test a merged commit yet.\n\n```text\n%s\n```' "$1"
}

release=$(gh api "repos/$upstream/releases/latest")
if ! tag=$(jq -er 'select(.draft == false and .prerelease == false) | .tag_name | strings' <<<"$release"); then
    printf 'The upstream latest-release response does not describe a published stable release.\n' >&2
    exit 1
fi
if [[ ! "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    printf 'The latest upstream release does not have a supported stable version tag.\n' >&2
    exit 1
fi

git fetch --no-tags "https://github.com/$upstream.git" "refs/tags/$tag"
upstream_sha=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
summarize "Upstream release [$tag](https://github.com/$upstream/releases/tag/$tag) resolves to $upstream_sha."

# The origin push has no force option. If main moves after the ancestry
# check, Git will also reject an update that is no longer a fast-forward.
if ! git fetch --no-tags origin refs/heads/main; then
    summarize 'Could not read main. Its upstream update needs attention.'
else
    main_sha=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
    if git merge-base --is-ancestor "$upstream_sha" "$main_sha"; then
        summarize 'main already contains the upstream release.'
    elif ! git merge-base --is-ancestor "$main_sha" "$upstream_sha"; then
        summarize 'main has diverged from the upstream release. Review its history before advancing it.'
    elif git push origin "$upstream_sha:refs/heads/main"; then
        summarize 'Fast-forwarded main to the upstream release.'
    else
        summarize 'GitHub rejected the fast-forward of main. Check branch protections and Actions permissions.'
    fi
fi

git fetch --no-tags origin refs/heads/helper
helper_sha=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
if git merge-base --is-ancestor "$upstream_sha" "$helper_sha"; then
    summarize 'helper already contains the upstream release.'
    exit 0
fi

branch=sync/upstream-$tag
branch_ref=refs/heads/$branch
remote_branch=$(git ls-remote --heads origin "$branch_ref")
candidate=
details=
if [[ -n "$remote_branch" ]]; then
    git fetch --no-tags origin "$branch_ref"
    branch_sha=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
    if ! git merge-base --is-ancestor "$upstream_sha" "$branch_sha"; then
        summarize "Existing branch $branch does not contain upstream $tag. Review it before retrying."
        exit 1
    fi
    if git merge-base --is-ancestor "$helper_sha" "$branch_sha"; then
        candidate=$branch_sha
        details='The existing integration branch contains the current helper tip. This run checks its exact commit.'
    elif merge_report=$(git merge-tree --write-tree --name-only --no-messages "$helper_sha" "$branch_sha"); then
        details='The existing integration branch lacks the current helper tip. Regular pull request checks apply when the branch is updated.'
    else
        merge_status=$?
        conflicts=$(sed '1d' <<<"$merge_report")
        if [[ "$merge_status" -ne 1 || -z "$conflicts" ]]; then
            summarize "Could not check the existing integration branch $branch for conflicts."
            exit 1
        fi
        details=$(describe_conflicts "$conflicts")
    fi
else
    git checkout --detach "$helper_sha"
    if git -c user.name='github-actions[bot]' -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
        merge --no-ff --no-edit "$upstream_sha"; then
        branch_sha=$(git rev-parse HEAD)
        candidate=$branch_sha
        details='Git merged the upstream release with the current helper tip. This run checks the exact integration commit.'
    else
        conflicts=$(git diff --name-only --diff-filter=U)
        if [[ -z "$conflicts" ]]; then
            summarize 'The integration merge failed before producing conflicts. Check the Git error above.'
            exit 1
        fi
        git merge --abort
        branch_sha=$upstream_sha
        details=$(describe_conflicts "$conflicts")
    fi

    # An empty lease means the ref must not exist, even if a concurrent
    # push creates it after ls-remote. An existing integration is kept.
    if ! git push --force-with-lease="$branch_ref:" origin "$branch_sha:$branch_ref"; then
        summarize "Could not create $branch. Check for a concurrent update or a GitHub permission restriction."
        exit 1
    fi
fi

summarize "$details"
pr_url=$(gh pr list --repo "$repo" --base helper --head "$branch" --state open --json url --jq '.[0].url // empty')
if [[ -z "$pr_url" ]]; then
    pr_body=$(mktemp)
    trap 'rm -f -- "$pr_body"' EXIT
    cat >"$pr_body" <<EOF
Integrate [upstream $tag](https://github.com/$upstream/releases/tag/$tag) into helper.

$details
EOF
    if ! pr_url=$(gh pr create --repo "$repo" --base helper --head "$branch" \
        --title "Integrate upstream $tag" --body-file "$pr_body"); then
        summarize "Could not create the pull request. Open it from $branch or enable Allow GitHub Actions to create and approve pull requests in Settings → Actions → General."
        exit 1
    fi
fi

summarize "Integration pull request $pr_url"
pr_number=${pr_url##*/}
if [[ ! "$pr_number" =~ ^[1-9][0-9]*$ || "$pr_url" != "https://github.com/$repo/pull/$pr_number" ]]; then
    printf 'GitHub did not return a valid integration pull request URL.\n' >&2
    exit 1
fi
printf 'candidate=%s\npull_request=%s\n' "$candidate" "$pr_number" >>"$GITHUB_OUTPUT"
