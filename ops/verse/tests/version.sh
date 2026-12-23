#!/bin/sh
# Print the gateway VERSION for a commit. Run inside the repository.
#   release: the commit must carry exactly one annotated tag <base>+verse.N.
#   review:  use that tag when present, otherwise <base>+verse.dev.<short SHA>.
# When the upstream baseline changes, update base together with official in
# baseline.sh. Gateway numbering then restarts at verse.1.
set -eu
base=v1.0.0-rc.53
mode=${1:-}
case $mode in
    release|review) ;;
    *) echo "usage: $0 release|review [commit]" >&2; exit 2 ;;
esac
sha=$(git rev-parse --verify --quiet "${2:-HEAD}^{commit}") || {
    echo "unknown commit: ${2:-HEAD}" >&2
    exit 2
}

tag=$(git describe --tags --exact-match --match "$base+verse.*" "$sha" 2>/dev/null) || tag=
case ${tag#"$base+verse."} in
    ''|0*|*[!0-9]*) tag= ;;
esac
if [ -n "$tag" ]; then
    count=$(($(git tag --points-at "$sha" --list "$base+verse.*" | wc -l)))
    if [ "$(git cat-file -t "refs/tags/$tag")" != tag ] || [ "$count" -ne 1 ]; then
        tag=
    fi
fi

if [ -n "$tag" ]; then
    printf '%s\n' "$tag"
    exit 0
fi
if [ "$mode" = release ]; then
    echo "release build requires exactly one annotated tag $base+verse.N on $sha" >&2
    exit 1
fi
printf '%s+verse.dev.%s\n' "$base" "$(git rev-parse --short=12 "$sha")"
