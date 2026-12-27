#!/bin/sh
# Prints the version to release from HEAD, or nothing. It looks at every pull request
# merged since the last tag, so one whose release failed is included in the next.
# Needs gh, GH_TOKEN and GITHUB_REPOSITORY, as in GitHub Actions.
set -eu
cd "$(dirname "$0")/.."
releases() { git tag --sort=-v:refname "$@" | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true; }

# Re-running an old workflow must not publish old code as a new version.
[ -z "$(releases --contains HEAD)" ] || exit 0

last=$(releases --merged HEAD | head -n 1)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Written to files rather than piped, so that a failing API call stops the script.
git rev-list --first-parent "${last:+$last..}HEAD" >"$work/commits"
while IFS= read -r sha; do
	gh api "repos/$GITHUB_REPOSITORY/commits/$sha/pulls" \
		--jq '.[] | select(.merged_at) | "\(.number)\t\([.labels[].name] | join(","))"' >>"$work/pulls"
done <"$work/commits"
[ -s "$work/pulls" ] || exit 0
sort -u "$work/pulls" | cut -f 2 >"$work/labels"
./scripts/next-version.sh "$last" <"$work/labels"
