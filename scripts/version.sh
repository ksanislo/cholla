#!/bin/sh
# Prints Cholla's version, worked out from the nearest tag cholla-v*:
#
#   0.9.0                     at the tag cholla-v0.9.0
#   0.9.0-beta.2, 0.9.0-rc.1  at the tag of a beta or a release candidate
#   0.9.0+5.g1a2b3c4          five commits after it
#   0.0.0-dev+1a2b3c4         in a checkout without such a tag
#   0.0.0-dev                 outside of git
#
# and "-dirty" at the end when tracked files are changed. Every way of building asks this
# script. Tags of other forms are Olla's, whose numbers say nothing about Cholla.
set -eu
unset CDPATH
cd "$(dirname "$0")/.."
set --

# The version goes into commands, so that only plain characters may be in it.
export LC_ALL=C
version=
while described=$(git describe --tags --long --dirty --match 'cholla-v[0-9]*' "$@" 2>/dev/null); do
  dirty=
  case $described in *-dirty) dirty=-dirty described=${described%-dirty} ;; esac
  # <tag>-<commits since>-g<commit>, read from the end because a tag may contain "-".
  commit=${described##*-}
  described=${described%-*}
  since=${described##*-}
  tag=${described%-*}
  case ${tag#cholla-v} in
    *[!0-9A-Za-z.-]*) set -- "$@" --exclude "$tag" ;; # not one of ours, look further back
    *) version=${tag#cholla-v}; break ;;
  esac
done

# A release is the same commit as its last candidate, which has a tag too. The release counts.
if [ -n "$version" ]; then
  for other in $(git -c versionsort.suffix=-beta. -c versionsort.suffix=-rc. tag --points-at "$tag^{commit}" --sort=-version:refname --list 'cholla-v[0-9]*'); do
    case ${other#cholla-v} in
      *[!0-9A-Za-z.-]*) ;;
      *) version=${other#cholla-v}; break ;;
    esac
  done
fi

if [ -n "$version" ]; then
  [ "$since" = 0 ] || version=$version+$since.$commit
  echo "$version$dirty"
elif commit=$(git describe --always --dirty --exclude '*' 2>/dev/null); then
  echo "0.0.0-dev+$commit"
else
  echo 0.0.0-dev
fi
