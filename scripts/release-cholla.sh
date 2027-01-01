#!/usr/bin/env bash
# Builds a release of Cholla into dist/: make release-cholla V=0.9.1
#
# V is X.Y.Z-beta.N while more is to come, X.Y.Z-rc.N when it should be ready, and X.Y.Z only for
# a commit that has been a release candidate, so that what is released is what was tried. All of them
# share the entry of X.Y.Z in CHANGELOG.md.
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
number='(0|[1-9][0-9]*)'
[[ $version =~ ^$number\.$number\.$number(-(beta|rc)\.[1-9][0-9]*)?$ ]] ||
  fail "give the version as MAJOR.MINOR.PATCH, with -beta.N or -rc.N before the release, for example: make release-cholla V=0.9.1-beta.1"
base=${version%%-*} kind=release
case $version in *-beta.*) kind=beta ;; *-rc.*) kind=rc ;; esac
tag=cholla-v$version
clean() { [[ -z $(git status --porcelain) ]]; }

clean || fail "the working tree has changes, commit or remove them first"
if git rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
  fail "the tag $tag exists already"
fi
commit=$(git rev-parse HEAD)
sorted() { git -c versionsort.suffix=-beta. -c versionsort.suffix=-rc. tag --sort=version:refname --list "$@" | grep -xE "cholla-v${base//./\\.}(-(beta|rc)\.[0-9]+)?" || true; }
candidates=$(sorted "cholla-v$base-rc.*")
if [[ $kind == release ]]; then
  ready=$(sorted --points-at "$commit" "cholla-v$base-rc.*" | tail -1)
  [[ -n $ready ]] || fail "$commit has not been a release candidate. Tag it cholla-v$base-rc.N first and try that one"
  [[ $ready == "$(tail -1 <<<"$candidates")" ]] || fail "$(tail -1 <<<"$candidates") is a later candidate than $ready, which this commit is"
else
  # Somebody who has the later one would be sent back.
  last=$(sorted "cholla-v$base" "cholla-v$base-*" | tail -1)
  later() { # whether $1 comes after this version: a release, then candidates, then betas
    case $1 in
      '') return 1 ;;
      *-beta.*) [[ $kind == beta ]] && ((${1##*.} > ${version##*.})) ;;
      *-rc.*) [[ $kind == beta ]] || ((${1##*.} > ${version##*.})) ;;
    esac
  }
  ! later "$last" || fail "$last exists already and comes after $version"
fi
# section [COMMIT]: the text between the heading of X.Y.Z and the next one.
section() { git show "${1:-$commit}:CHANGELOG.md" | awk -v version="$base" '/^## /{ on = ($2 == version); next } on'; }
notes=$(section | sed '/./,$!d')
[[ $notes == *[![:space:]]* ]] || fail "CHANGELOG.md has no entry under \"## $base\""
if [[ $kind != beta ]] && grep -qiE "^## ${base//./\\.}( .*)?unreleased" CHANGELOG.md; then
  # It could not be changed for the release, which is the same commit.
  fail "CHANGELOG.md still says that $base is unreleased. Give it a date before the candidate"
fi
if [[ $kind == rc && -n $candidates ]]; then
  new=$(comm -13 <(section "$(tail -1 <<<"$candidates")" | grep '^- ' | sort) <(grep '^- ' <<<"$notes" | sort))
  [[ -z $new ]] || printf 'WARNING: new in the changelog since %s. Something that is added belongs into a beta:\n%s\n' "$(tail -1 <<<"$candidates")" "$new" >&2
fi
# On GitHub's page of a release, links into the repository only work as whole addresses.
notes=$(sed "s|](docs/|](https://github.com/ksanislo/cholla/blob/$tag/docs/|g" <<<"$notes")
case $kind in
  beta) notes=$'This is a beta: more is to come before '"$base"$'.\n\n'"$notes" ;;
  rc) notes=$'This is a release candidate: it becomes '"$base"$' if nothing is found.\n\n'"$notes" ;;
esac

make=${MAKE:-make}
echo "Checking $commit before it becomes $version..."
"$make" ready
"$make" ci-web
# The gate formats and aligns, and what is released has to be what was committed.
clean || fail "the checks changed files, look at them with git diff and commit them first"
[[ $(git rev-parse HEAD) == "$commit" ]] || fail "somebody committed during the checks, start again"

# Archives carry no user's name, and the same commit has the same times in them.
built=$(TZ=UTC0 git log -1 --format=%cd --date=format-local:%Y-%m-%dT%H:%M:%SZ)
if grep -q GNU < <(tar --version 2>/dev/null); then
  owner=(--owner=0 --group=0 --numeric-owner --sort=name "--mtime=$built")
else
  owner=(--uid 0 --gid 0 --uname "" --gname "")
fi
if command -v sha256sum >/dev/null; then sum=(sha256sum); else sum=(shasum -a 256); fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p dist
# Named one by one, since cholla-0.9.1-* would also match the files of 0.9.1-rc.1.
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

# GitHub calls the newest full release the latest, which is what the installer gets.
mark=--latest
[[ $kind == release ]] || mark=--prerelease
cat <<END

Built in dist/:
$(cd dist && ls -1 "${archives[@]}" deploy.sh "$checksums" "$notes_file")

Nothing has been tagged or published. To do that:

  git tag -a $tag -m "Cholla $version" $commit
  git push origin $tag
  gh release create $tag --verify-tag $mark --title "Cholla $version" --notes-file dist/$notes_file ${archives[*]/#/dist/} dist/deploy.sh dist/$checksums
END
