#!/usr/bin/env bash
# Builds a release of Cholla into dist/: make release-cholla V=0.9.1
#
# It checks that the tree is clean, that CHANGELOG.md has an entry and that the tag is new,
# runs the gate, and builds an archive for each platform with a file of checksums. It never
# tags, pushes or publishes. The commands for that are printed at the end.
set -euo pipefail
unset CDPATH
cd "$(dirname "$0")/.."

platforms=(linux/amd64 linux/arm64 darwin/arm64)

fail() { echo "release-cholla: $*" >&2; exit 1; }

version=${1:-}
[[ $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.]+)?$ ]] ||
  fail "give the version as MAJOR.MINOR.PATCH, for example: make release-cholla V=0.9.1"
tag=cholla-v$version
git check-ref-format "refs/tags/$tag" || fail "$tag cannot be the name of a tag"

clean() { [[ -z $(git status --porcelain) ]]; }

clean || fail "the working tree has changes, commit or remove them first"
if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
  fail "the tag $tag exists already"
fi
# The text between this version's heading and the next one.
notes=$(awk -v version="$version" '/^## /{ on = ($2 == version); next } on' CHANGELOG.md)
[[ $notes == *[![:space:]]* ]] || fail "CHANGELOG.md has no entry under \"## $version\""

commit=$(git rev-parse HEAD)
make=${MAKE:-make}
echo "Checking $commit before it becomes $version..."
"$make" ready
"$make" ci-web
# The gate formats and aligns, and what is released has to be what was committed.
clean || fail "the checks changed files, look at them with git diff and commit them first"
[[ $(git rev-parse HEAD) == "$commit" ]] || fail "somebody committed during the checks, start again"

# Archives carry no user's name, and the same commit has the same times in them.
built=$(TZ=UTC0 git log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ)
if tar --version 2>/dev/null | grep -q GNU; then
  owner=(--owner=0 --group=0 --numeric-owner --sort=name "--mtime=$built")
else
  owner=(--uid 0 --gid 0 --uname "" --gname "")
fi
if command -v sha256sum >/dev/null; then sum=(sha256sum); else sum=(shasum -a 256); fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p dist
# Named one by one, since cholla-0.9.1-* would also match the files of 0.9.1-rc1.
archives=()
for platform in "${platforms[@]}"; do archives+=("cholla-$version-${platform/\//-}.tar.gz"); done
checksums=cholla-$version-checksums.txt notes_file=cholla-$version-notes.md
(cd dist && rm -f "${archives[@]}" "$checksums" "$notes_file")
for platform in "${platforms[@]}"; do
  os=${platform%/*} arch=${platform#*/}
  name=cholla-$version-$os-$arch
  echo "Building $name..."
  mkdir "$work/$name"
  # From git rather than the folder, where config/ may hold somebody's own settings.
  git archive "$commit" LICENSE CHANGELOG.md readme.md config.yaml config | tar -x -C "$work/$name"
  git archive "$commit:packaging" deploy.sh cholla.service | tar -x -C "$work/$name"
  "$make" build-platform GOOS="$os" GOARCH="$arch" OUT="$work/$name/cholla" VERSION="$version" DATE="$built" USER=release
  tar -C "$work" "${owner[@]}" -czf "dist/$name.tar.gz" "$name"
done
# The installer also lies beside the archives, where the command in the readme finds it.
git show "$commit:packaging/deploy.sh" > dist/deploy.sh
(cd dist && "${sum[@]}" "${archives[@]}" deploy.sh > "$checksums")
printf '%s\n' "$notes" | sed '/./,$!d' > "dist/$notes_file"

cat <<END

Built in dist/:
$(cd dist && ls -1 "${archives[@]}" deploy.sh "$checksums" "$notes_file")

Nothing has been tagged or published. To do that:

  git tag -a $tag -m "Cholla $version" $commit
  git push origin $tag
  gh release create $tag --verify-tag --title "Cholla $version" --notes-file dist/$notes_file ${archives[*]/#/dist/} dist/deploy.sh dist/$checksums
END
