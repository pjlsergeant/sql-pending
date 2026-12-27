#!/bin/bash
# Build the release archives for a tag into dist/. The release workflow runs
# it; to try it, tag a clean checkout and run it there. Needs GNU tar
# and sha256sum.
#   scripts/build-release.sh v0.1.0
set -euo pipefail
tag=${1:?usage: build-release.sh TAG}
cd "$(dirname "$0")/.."

rm -rf dist
mkdir dist
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
when=$(git log -1 --format=%ct)

for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  export GOOS=${target%/*} GOARCH=${target#*/} CGO_ENABLED=0
  name=sql-pending_${tag#v}_${GOOS}_${GOARCH}
  dir=$work/$name
  mkdir "$dir"
  go build -trimpath -o "$dir/sql-pending" ./cmd/sql-pending

  # Go stamps the version from the tag. Anything else means the checkout
  # isn't the tagged commit, or isn't clean.
  got=$(go version -m "$dir/sql-pending" | awk '$1 == "mod" { print $3 }')
  if [ "$got" != "$tag" ]; then
    echo "build-release.sh: built version $got, expected $tag" >&2
    exit 1
  fi

  git archive HEAD README.md CONTRIBUTING.md LICENSE SPEC.md docs examples | tar -x -C "$dir"
  find "$dir/examples" -name '*_test.go' -delete

  # The licences of everything compiled in ask for their text to come along.
  {
    printf '=== %s ===\n\n' "$(go env GOVERSION)"
    cat "$(go env GOROOT)/LICENSE"
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/sql-pending |
      sort -u | while read -r path version src; do
        found=
        for f in "$src"/LICENSE* "$src"/COPYING* "$src"/NOTICE*; do
          [ -f "$f" ] || continue
          printf '\n=== %s %s ===\n\n' "$path" "$version"
          cat "$f"
          found=1
        done
        [ -n "$found" ] || { echo "build-release.sh: no licence found for $path" >&2; exit 1; }
      done
  } > "$dir/THIRD-PARTY-LICENSES"

  tar -C "$work" --sort=name --mtime="@$when" --owner=0 --group=0 --numeric-owner \
    -cf - "$name" | gzip -n > "dist/$name.tar.gz"
  echo "built dist/$name.tar.gz"
done

cd dist
sha256sum -- *.tar.gz > checksums.txt
