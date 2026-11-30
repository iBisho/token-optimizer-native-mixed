#!/usr/bin/env bash
# Opens one issue listing the upstream commits that landed since the last
# issue this script opened (or since BASELINE, the last commit the fork has
# reviewed). Run by .github/workflows/upstream-watch.yml with GH_TOKEN set.
#
# Env: UPSTREAM (owner/repo), BRANCH, LABEL, BASELINE (full SHA),
#      GITHUB_REPOSITORY (this repo, set by Actions).
set -euo pipefail

repo="$GITHUB_REPOSITORY"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

gh label create "$LABEL" -R "$repo" --color 0e8a16 \
    --description "New upstream commits to review for porting" >/dev/null 2>&1 || true

# The newest issue with the label records the upstream head it covered.
last_body="$(gh issue list -R "$repo" -l "$LABEL" -s all -L 1 --json body --jq '.[0].body // ""')"
last="$(printf '%s' "$last_body" | grep -oE 'upstream-head: [0-9a-f]{40}' | head -n1 | cut -d' ' -f2 || true)"
last="${last:-$BASELINE}"

head="$(gh api "repos/$UPSTREAM/commits/$BRANCH" --jq .sha)"
if [ "$head" = "$last" ]; then
    echo "No new upstream commits (head $head)."
    exit 0
fi

note=""
if ! gh api "repos/$UPSTREAM/compare/$last...$head" >"$work/compare.json" 2>/dev/null; then
    # The recorded commit is gone (force push or rewritten history): list the newest ones.
    note="The last reviewed commit ($last) is no longer reachable upstream; showing the 30 newest commits."
    gh api "repos/$UPSTREAM/commits?sha=$BRANCH&per_page=30" --jq '{commits: reverse, ahead_by: length, status: "unknown"}' \
        >"$work/compare.json"
fi

count="$(jq '.commits | length' "$work/compare.json")"
ahead="$(jq '.ahead_by' "$work/compare.json")"
if [ "$count" -eq 0 ]; then
    echo "Upstream head moved but no commits are ahead of $last."
    exit 0
fi
if [ "$ahead" -gt "$count" ]; then
    note="${note:+$note }GitHub returned the first $count of $ahead commits; see the compare link for the rest."
fi

versions="$(jq -r '[.commits[].commit.message | split("\n")[0]
    | capture("bump version to (?<v>[0-9][0-9.]*)")? | .v] | join(", ")' "$work/compare.json")"
title="Upstream: $ahead new commit$([ "$ahead" -eq 1 ] || echo s) ($(date -u +%F))${versions:+, versions $versions}"

{
    echo "New commits on [$UPSTREAM@$BRANCH](https://github.com/$UPSTREAM/commits/$BRANCH) since \`${last:0:12}\`."
    echo "Compare: https://github.com/$UPSTREAM/compare/$last...$head"
    if [ -n "$note" ]; then
        printf '\n> %s\n' "$note"
    fi
    echo
    jq -r '.commits[] | [.sha, (.commit.committer.date | .[0:10]), (.commit.author.name // "?"),
        (.commit.message | split("\n")[0])] | @tsv' "$work/compare.json" |
    while IFS=$'\t' read -r sha date author subject; do
        printf -- '- [`%s`](https://github.com/%s/commit/%s) %s, %s: %s\n' "${sha:0:8}" "$UPSTREAM" "$sha" "$date" "$author" "$subject"
        files="$(gh api "repos/$UPSTREAM/commits/$sha" --jq '[.files[].filename] | length as $n
            | (.[0:12] | map("`" + . + "`") | join(", ")) + (if $n > 12 then ", and \($n - 12) more" else "" end)' 2>/dev/null || true)"
        if [ -n "$files" ]; then
            printf '  - files: %s\n' "$files"
        fi
    done
    echo
    echo "Triage each commit as PORT, PORT-ADAPT or SKIP (non-Claude platforms, version bumps), then close this issue."
    echo
    echo "<!-- upstream-head: $head -->"
} >"$work/body.md"

# Issue bodies are capped at 65,536 characters.
if [ "$(wc -c <"$work/body.md")" -gt 60000 ]; then
    head -c 58000 "$work/body.md" >"$work/cut.md"
    printf '\n\n(List cut to fit the issue size limit; see the compare link.)\n\n<!-- upstream-head: %s -->\n' "$head" >>"$work/cut.md"
    mv "$work/cut.md" "$work/body.md"
fi

gh issue create -R "$repo" -t "$title" -l "$LABEL" -F "$work/body.md"
