#!/bin/sh
# usage: next-version.sh [last-tag] < labels
#
# Reads one line per merged pull request, holding its comma-separated labels, and
# prints the next version. Prints nothing when there is nothing to release.
#   release:major, release:minor   bump that part
#   release:skip                   does not cause a release
#   anything else                  patch
set -eu
last=${1:-}
bump=none
while IFS= read -r labels || [ -n "$labels" ]; do
	case ",$labels," in
	*,release:major,*) bump=major ;;
	*,release:minor,*) [ "$bump" = major ] || bump=minor ;;
	*,release:skip,*) ;;
	*) [ "$bump" != none ] || bump="patch" ;;
	esac
done
[ "$bump" != none ] || exit 0
[ -n "$last" ] || { echo v0.1.0; exit 0; }

IFS=. read -r major minor patch <<EOF
${last#v}
EOF
case $bump in
major) echo "v$((major + 1)).0.0" ;;
minor) echo "v$major.$((minor + 1)).0" ;;
patch) echo "v$major.$minor.$((patch + 1))" ;;
esac
