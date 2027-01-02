#!/usr/bin/env bash
# Installs Cholla as a systemd service on Linux, and changes it without putting it at risk.
#
# A new machine:  curl -fsSL https://github.com/ksanislo/cholla/releases/latest/download/deploy.sh | sudo bash -s -- install
#
# There are three folders and no others, each with a complete release: program, settings, keys.
#   DIR-staging   the next one. It is set up and tested here, and is absent otherwise
#   DIR           the live one. Nothing edits it
#   DIR-old       the one before, for the way back
#
#   sudo DIR/deploy.sh stage [VERSION | --pre | --settings] [--replace]
#        downloads the latest release, or that one, or the newest beta or candidate, and takes the
#        live settings along. --settings changes only them: it copies the live release.
#        Then edit DIR-staging/settings. --replace throws away what is in staging.
#   sudo DIR/deploy.sh test [--live URL | --nothing-live]
#        runs it beside the live one and compares them. No host is made to load a model for it, so
#        one has to have one loaded. --nothing-live is for when there is nothing to compare with
#   sudo DIR/deploy.sh activate [--take-over UNIT...]
#        mv DIR DIR-old; mv DIR-staging DIR; restart. It goes back by itself if the new one does not
#        work, and only after that is what was in DIR-old before gone. --take-over replaces services
#        that are not from this tool.
#   sudo DIR/deploy.sh revert
#        mv DIR DIR-staging; mv DIR-old DIR; restart
#   sudo DIR/deploy.sh release-old [CODE]
#        shows what is in DIR-old if that is not from this tool. Only with the code that it gives
#        may the next activation delete it
#   sudo DIR/deploy.sh status
#   sudo DIR/deploy.sh install     stage, test and activate in one go. On a new machine: install
#   sudo DIR/deploy.sh uninstall   leaves the live settings, the keys and the history
#
# DIR is /opt/cholla unless --dir says otherwise, which is only needed the first time.
# The history of requests is in /var/lib/cholla. What was done is in /var/log/cholla-deploy.log.
set -euo pipefail
unset CDPATH
umask 022
export LC_ALL=C

site=https://github.com/ksanislo/cholla api=https://api.github.com/repos/ksanislo/cholla
units=/etc/systemd/system
unit=$units/cholla.service
at_boot=cholla-deploy-boot.service  # is there only while something is open
mark="# Written by Cholla's deploy.sh"
log=/var/log/cholla-deploy.log
lock=/run/cholla-deploy.lock          # not in /run/lock, where anybody could hold it
keep=/var/lib/cholla-deploy         # this script for the next boot, and downloads. Root's only
changing=/run/cholla-deploy.changing # is there while something is open
told=/run/cholla/changing           # the same for the service, which tells linked gateways about it
copy=/run/cholla-deploy.sh          # the folder this script is in moves while it works
command=/usr/local/bin/cholla
proof=15                            # seconds for the new one to become healthy, and again to answer
peer_patience=12                    # seconds for a linked gateway to be well
port_patience=30                    # seconds if something else has its port
patience=60                         # seconds to answer if it is only the hosts that are busy
watched=5                           # seconds that it has to stay up after that
tested_for=$((4 * 3600))            # hosts and keys change, so a test is not good for ever
# What this tool notes in the folders.
notes=(release program.sums staged unfinished tested activated activating reverting deploy-released)

say() { echo "cholla: $*"; }
fail() { note_failure "$*"; echo "cholla: $*" >&2; exit 1; }
note_failure() { [[ -z ${action:-} || $action == status ]] || record "FAILED: $*"; }
record() { { printf '%s  %s  %s  %s\n' "$(date +%FT%T%z)" "${who:-root}" "$action" "$*" >>"$log"; } 2>/dev/null || true; } # no room for it is no reason to stop
field() { sed -n "s/^$2=//p" "$1/release" 2>/dev/null; }
name_of() { [[ ! -d $1 ]] && echo nothing || { local v; v=$(field "$1" version); echo "${v:-something not from this tool}"; }; }
ours() { [[ -f $unit ]] && grep -qF "$mark" "$unit"; }
property() { systemctl show cholla -p "$1" --value; }
# The wall clock may be set at any time, which must not end a wait or keep it from ending.
now() { local up; read -r up _ </proc/uptime; echo "${up%.*}"; }
boot_id() { cat /proc/sys/kernel/random/boot_id; }
# While nothing listens on a port, a connection to it can get that very port as its own, meets itself
# and keeps the port from who wants to listen there. So questions come from below the kernel's range.
from_below=(--local-port 20000-32000)
answers_at() { [[ -n $1 ]] && curl -s "${from_below[@]}" -m 3 -o /dev/null "$1/internal/health"; }
# port_note ADDRESS: the kernel gives ports in its range to outgoing connections, and as long as one
# has the gateway's, nothing can listen there.
port_note() {
  local port=${1##*:} low high part reserved
  port=${port%%/*}
  [[ $port =~ ^[0-9]+$ ]] || return 0
  read -r low high </proc/sys/net/ipv4/ip_local_port_range || return 0
  ((port >= low && port <= high)) || return 0
  reserved=$(cat /proc/sys/net/ipv4/ip_local_reserved_ports 2>/dev/null || true)
  for part in ${reserved//,/ }; do ((port < ${part%-*} || port > ${part#*-})) || return 0; done
  say "NOTE: the kernel may give port $port to an outgoing connection of any program, and then the gateway cannot start until that ends. This line in /etc/sysctl.d/90-cholla.conf, and then \"sysctl --system\", reserves it: net.ipv4.ip_local_reserved_ports = ${reserved:+$reserved,}$port"
}
# port_taken: the last start of the service failed because of that.
port_taken() {
  local run
  run=$(property InvocationID)
  [[ -n $run ]] && grep -q 'address already in use' < <(journalctl "_SYSTEMD_INVOCATION_ID=$run" -n 50 --no-pager -o cat 2>/dev/null)
}
# holder ADDRESS: the process that listens there, if that is on this machine. systemd keeps the socket
# for the service, and does not count. Nothing is said about one that cannot be seen from here.
holder() {
  local host=${1#*://} port ip a b c d at inode pid
  host=${host%%/*} port=${host##*:} host=${host%:*}
  [[ $port =~ ^[0-9]+$ ]] || return 0
  ip=$(getent ahostsv4 "$host" | awk '{ print $1; exit }')
  IFS=. read -r a b c d <<<"$ip"
  [[ -n $d ]] || return 0
  [[ $a == 127 ]] || awk -v ip="$ip" '$1 == "|--" { at = $2 } /host LOCAL/ && at == ip { found = 1 } END { exit !found }' /proc/net/fib_trie || return 0
  printf -v port %04X "$port"
  printf -v ip %02X%02X%02X%02X "$d" "$c" "$b" "$a"
  while read -r at inode; do
    # That address, or all of them, also in the form of version 6.
    [[ $at == "$ip" || $at == 0000000000000000FFFF0000$ip || $at =~ ^0+$ ]] || continue
    while IFS= read -r pid; do
      pid=${pid#/proc/} pid=${pid%%/*}
      if [[ $pid != 1 ]]; then echo "$pid"; return; fi
    done < <(find /proc/[0-9]*/fd -lname "socket:\[$inode\]" 2>/dev/null || true)
  done < <(cat /proc/net/tcp /proc/net/tcp6 2>/dev/null | awk -v port=":$port" '$4 == "0A" && substr($2, length($2) - 4) == port { print substr($2, 1, length($2) - 5), $10 }')
}
# service_of PID: the name of its service, if it belongs to one of the machine and not of a user.
service_of() {
  local name
  name=$(sed -nE 's|^[0-9]+:[^:]*:/([^/]+\.slice/)*([^/]+)\.service(/.*)?$|\2|p' "/proc/$1/cgroup" 2>/dev/null | sed -n 1p) || true
  [[ $name == user@* ]] || printf '%s' "$name"
}
# no_room KILOBYTES FOLDER...: why the disks are full or almost, or nothing. It changes nothing and
# says nothing itself, so that status may ask it too. What goes away for it may be counted in $freed.
no_room() {
  local need=$1 at free files all
  shift
  for at; do
    while [[ ! -d $at ]]; do at=$(dirname "$at"); done
    read -r free files all < <(df -k --output=avail,iavail,itotal "$at" | tail -1) || continue
    if ((free + ${freed:-0} < need)); then
      echo "the disk of $at is full, or almost: $((free / 1024)) MB are free, and $(((need + 1023) / 1024)) MB are needed"
      return
    fi
    [[ ! $all =~ ^[1-9][0-9]*$ ]] || ((files >= 100)) || { echo "the disk of $at has no room for more files"; return; }
  done
}

# need_room KILOBYTES FOLDER...: a full disk has to be found before anything is changed.
need_room() {
  local why
  why=$(no_room "$@") || true
  [[ -z $why ]] || fail "$why. Nothing was changed"
}
in_container() { systemd-detect-virt --container --quiet; }

# Only for this tool's own tests: releases from a server on this machine, and only inside a
# container. They are marked, and no other machine activates one.
if [[ -n ${CHOLLA_TEST_RELEASES:-} ]]; then
  [[ $CHOLLA_TEST_RELEASES =~ ^http://127\.0\.0\.1:[0-9]+$ ]] && in_container || { echo "CHOLLA_TEST_RELEASES is only for tests in a container" >&2; exit 1; }
  site=$CHOLLA_TEST_RELEASES api=$CHOLLA_TEST_RELEASES/api
fi

kind_of() {
  case $1 in
    *-beta.*) echo "beta, more is to come" ;;
    *-rc.*) echo "release candidate" ;;
    *) echo release ;;
  esac
}

# fingerprint FOLDER: of every name and every content in it, but not of this tool's own notes.
# A link could lead to something that is not in the folder, so that there must be none.
fingerprint() (
  cd "$1" || exit 1
  odd=$(find . \( -path ./replaced -o -path ./older \) -prune -o ! -type f ! -type d -print -quit)
  [[ -z $odd ]] || { echo "cholla: $1/$odd is neither a file nor a folder" >&2; exit 1; }
  {
    find . \( -path ./replaced -o -path ./older \) -prune -o -type d -print0 | sort -z
    find . \( -path ./replaced -o -path ./older \) -prune -o -type f ! -path ./tested ! -path ./activated ! -path ./activating \
      ! -path ./reverting ! -path ./unfinished ! -path ./deploy-released -print0 | sort -z | xargs -0 sha256sum --
  } | sha256sum | cut -d' ' -f1
)

# one_disk: a rename is only one step within a file system, and a mount in the way makes it fail.
one_disk() {
  local folder place
  place=$(stat -c %d "$(dirname "$dir")")
  for folder in "$dir" "$dir-staging" "$dir-old"; do
    [[ ! -L $folder ]] || fail "$folder is a link, it has to be a folder"
    [[ ! -e $folder || $(stat -c %d "$folder") == "$place" ]] || fail "$folder is on another disk than $(dirname "$dir")"
    ! awk -v at="$folder" '$5 == at || index($5, at "/") == 1 { found = 1 } END { exit !found }' /proc/self/mountinfo ||
      fail "something is mounted at or in $folder, so that it cannot be renamed"
  done
}

# program FOLDER ARGUMENTS...: runs its cholla as the service would, without the sandbox.
# limit is for how many seconds at most.
program() (
  cd "$1" || exit 1
  for name in $(compgen -e OLLA_); do unset "$name"; done
  # By the environment and not as arguments, which everybody on the machine can read.
  # Those that change how root's own commands run are left out.
  while IFS= read -r pair; do
    [[ ! $pair =~ ^[A-Za-z_][A-Za-z0-9_]*= || $pair =~ ^(PATH|IFS|ENV|SHELLOPTS|LD_[^=]*|BASH[^=]*)= ]] || export "${pair?}"
  done < <(environment "$1")
  shift
  exec ${limit:+timeout -k 2 "$limit"} runuser -u cholla -- "${binary:-./cholla}" -c settings/cholla.yaml "$@"
)

# environment FOLDER: the variables that the service gets, one in a line.
environment() {
  local line file
  while IFS= read -r line; do
    case $line in
      Environment=*) words "${line#*=}" ;;
      EnvironmentFile=*)
        file=${line#*=}
        [[ ! -r ${file#-} ]] || sed -nE "s/^[[:space:]]*([A-Za-z_][A-Za-z0-9_]*)=([\"']?)(.*)\2[[:space:]]*$/\1=\3/p" "${file#-}"
        ;;
    esac
  done < <(unit_of "$1" "$1")
}

# words TEXT: split at spaces that are not in quotes, as systemd does.
words() {
  local char word='' quote='' i
  for ((i = 0; i < ${#1}; i++)); do
    char=${1:i:1}
    if [[ -n $quote ]]; then
      if [[ $char == "$quote" ]]; then quote=; else word+=$char; fi
    elif [[ $char == [\"\'] ]]; then quote=$char
    elif [[ $char == [[:space:]] ]]; then [[ -z $word ]] || printf '%s\n' "$word"; word=
    else word+=$char; fi
  done
  [[ -z $word ]] || printf '%s\n' "$word"
}

valid() {
  local report
  report=$(program "$1" --validate-config 2>&1) && return 0
  grep -E '^\[(FAIL|WARN)|^  ' <<<"$report" >&2 || echo "$report" >&2
  ! grep -q '^\[FAIL' <<<"$report" && grep -q '^\[WARN' <<<"$report" # the service starts with warnings
}

# absolute_paths FOLDER PATTERN: the lines of the files in FOLDER that match PATTERN outside a
# comment, each as FILE:LINE: TEXT. A '#' begins a comment where a line or a space begins it, and
# what follows it is not looked at. Taking too much for a comment can only let a value pass that
# should have been refused, never refuse a note that only says where a file used to be.
absolute_paths() {
  find "$1" -type f -exec awk -v pat="$2" '{ sub(/(^|[[:space:]])#.*/, "") } $0 ~ pat { printf "%s:%d: %s\n", FILENAME, FNR, $0 }' {} +
}

# rights FOLDER [EDITOR]: everything belongs to root and is read-only for all others. Keys and
# settings are for the service only. In staging, EDITOR owns the settings until the activation.
rights() {
  local folder=$1 editor=${2:-root} part
  chown -hR root:cholla "$folder"
  chmod -R u=rwX,go=rX "$folder"
  chmod 0755 "$folder/cholla" "$folder/deploy.sh"
  for part in settings keys; do chmod -R u=rwX,g=rX,o= "$folder/$part"; done
  chown -hR "$editor:cholla" "$folder/settings"
  find "$folder/settings" -type d -exec chmod g+s {} + # so that new files can be read by the service
}

complete() { [[ -d $1 && -f $1/release && -f $1/staged && -x $1/cholla && -f $1/settings/cholla.yaml ]]; }
genuine() { (cd "$1" && sha256sum -c --status --strict program.sums); }

# ---- stage

get() { curl -fsSL --proto "=${site%%:*}" --retry 3 --connect-timeout 20 "$@"; }

find_version() {
  case $want in
    latest)
      version=$(get -I -o /dev/null -w '%{url_effective}' "$site/releases/latest") || fail "cannot ask $site for the latest release"
      [[ $version == */cholla-v* ]] || fail "$site has no release"
      version=${version##*/cholla-v}
      ;;
    newest)
      # ~ sorts before the end of the text, which puts 1.0.0~beta.2 before 1.0.0~rc.1 before 1.0.0.
      version=$(get "$api/releases?per_page=100" | grep -o '"tag_name": *"cholla-v[^"]*"' | sed 's/.*cholla-v//;s/"$//' |
        grep -xE '[0-9]+\.[0-9]+\.[0-9]+(-(beta|rc)\.[0-9]+)?' | tr - '~' | sort -V | tail -1 | tr '~' -) || fail "cannot ask $api for its releases"
      ;;
    *) version=${want#cholla-}; version=${version#v} ;;
  esac
  [[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-(beta|rc)\.[0-9]+)?$ ]] ||
    fail "'$version' is not X.Y.Z, X.Y.Z-rc.N or X.Y.Z-beta.N. Only what is released on GitHub can be staged"
}

download() {
  local to=$keep/download arch name sum
  case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "there is no release for $(uname -m)" ;;
  esac
  name=cholla-$version-linux-$arch
  rm -rf "${to:?}"
  install -d -m 0700 "$keep" "$to"
  say "downloading $version"
  get -o "$to/archive" "$site/releases/download/cholla-v$version/$name.tar.gz" || fail "cannot download $name.tar.gz"
  get -o "$to/sums" "$site/releases/download/cholla-v$version/cholla-$version-checksums.txt" || fail "cannot download the checksums of $version"
  sum=$(awk -v name="$name.tar.gz" '$2 == name || $2 == "*" name { print $1 }' "$to/sums")
  [[ $sum =~ ^[0-9a-f]{64}$ ]] || fail "$name.tar.gz has no published checksum"
  echo "$sum  $to/archive" | sha256sum -c --status || fail "the checksum of $name.tar.gz is not the published one"
  tar -xzf "$to/archive" -C "$to" --no-same-owner --no-same-permissions || fail "cannot unpack $name.tar.gz in $to. Is the disk full?"
  [[ -x $to/$name/cholla && -f $to/$name/deploy.sh && -f $to/$name/cholla.service ]] || fail "$version is from before this tool, which cannot deploy it"
  rm "$to/archive" "$to/sums"
  (cd "$to/$name" && find . -type f -print0 | sort -z | xargs -0 sha256sum --) >"$to/program.sums"
  mv -T "$to/$name" "$to/release"
  checksum=$sum
}

# unpack moves what download has got into staging.
unpack() {
  find "$keep/download/release" -mindepth 1 -maxdepth 1 -exec mv -t "$dir-staging" {} +
  mv "$keep/download/program.sums" "$dir-staging/"
  rm -rf "${keep:?}/download"
  {
    echo "version=$version"
    echo "commit=$(runuser -u cholla -- "$dir-staging/cholla" --version 2>&1 | sed $'s/\x1b\\[[0-9;]*m//g' | grep -oiE 'commit[: ]+[0-9a-f]{7,40}' | grep -oE '[0-9a-f]{7,40}$' | sed -n 1p)"
    echo "checksum=$checksum"
    echo "from=$site"
  } >"$dir-staging/release"
}

stage() {
  local part settled= base names checksum sources need freed=0
  one_disk
  # Before anything is written, so that a full disk leaves nothing half done. What is to be copied
  # is looked at again below, once its size is known.
  need_room 10240 "$(dirname "$dir")" "$keep"
  if [[ -e $dir-staging ]]; then
    [[ -n $replace ]] || fail "$dir-staging holds $(name_of "$dir-staging") already. Go on with it, or throw it away with --replace"
    names=$(foreign "$dir-staging" | sed -n 1,4p | xargs)
    [[ -z $names || -e $dir-staging/unfinished ]] || fail "$dir-staging has files that this tool has not put there: $names. Take them away first"
  fi
  id -u cholla >/dev/null 2>&1 ||
    useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin cholla
  # Everything is got and checked before anything that was staged is thrown away.
  trap 'rm -rf "${keep:?}/download"' EXIT
  if [[ -n $only_settings ]]; then
    complete "$dir" || fail "there is no live release to copy"
    genuine "$dir" || fail "the program in $dir is not the one that was released. Stage the version again: stage $(field "$dir" version)"
  else
    find_version
    download
  fi
  mkdir -p "$(dirname "$dir")"
  sources=("$dir/settings" "$dir/keys")
  if [[ -n $only_settings ]]; then sources=("$dir")
  elif [[ $(stat -c %d "$keep") != $(stat -c %d "$(dirname "$dir")") ]]; then sources+=("$keep/download/release"); fi
  need=$({ du -skc "${sources[@]}" 2>/dev/null || true; } | tail -1 | cut -f1)
  [[ ! -d $dir-staging ]] || freed=$(du -sk "$dir-staging" | cut -f1)
  need_room $((need + 10240)) "$(dirname "$dir")"
  rm -rf "${dir:?}-staging"
  trap 'rm -rf "${dir:?}-staging" "${keep:?}/download"' EXIT # until it is complete
  mkdir "$dir-staging"
  touch "$dir-staging/unfinished"
  if [[ -n $only_settings ]]; then
    cp -R "$dir/." "$dir-staging/"
    for part in "${notes[@]}"; do [[ $part == release || $part == program.sums || $part == unfinished ]] || rm -f "${dir:?}-staging/$part"; done
    rm -rf "${dir:?}-staging"/{replaced,older,before-cholla}
    version=$(field "$dir" version)
  else
    unpack
    for part in settings keys; do
      if [[ -d $dir/$part ]]; then cp -R "$dir/$part" "$dir-staging/"; settled=1; else mkdir "$dir-staging/$part"; fi
    done
    if [[ ! -e $dir-staging/settings/cholla.yaml ]]; then
      cp "$dir-staging/config.yaml" "$dir-staging/settings/cholla.yaml"
      settled=
    fi
  fi
  if complete "$dir"; then
    base=$(print_or_odd "$dir")
    if [[ $base == odd ]]; then
      say "NOTE: $dir has links in it or cannot be read. The settings and keys are taken as they are now"
    elif [[ $base != "$(cat "$dir/activated" 2>/dev/null)" ]]; then
      say "NOTE: somebody has edited $dir after it was activated. The settings and keys are taken as they are now"
    fi
  else
    base=none
  fi
  rights "$dir-staging" "$who"
  if command -v restorecon >/dev/null; then restorecon -RF "$dir-staging" || true; fi
  echo "$base" >"$dir-staging/staged" # last, because it says that staging is complete
  rm "${dir:?}-staging/unfinished"
  trap - EXIT
  record "$version, $(kind_of "$version")"
  say "$version is in $dir-staging, $(kind_of "$version"), with $([[ -n $settled || -n $only_settings ]] && echo "the live settings" || echo "the default settings"). Edit $dir-staging/settings if needed, then: sudo $me test"
  port_note "$(program "$dir-staging" --trial address 2>/dev/null || true)"
  if [[ -d $dir-old && -n $(not_ours "$dir-old") ]] && ! released "$dir-old"; then
    say "NOTE: $dir-old is not deleted before you allow it, see: sudo $me release-old"
  fi
}

# ---- test

stop_staged() {
  systemctl stop cholla-staging 2>/dev/null || true
  rm -f /run/systemd/system/cholla-staging.service
  systemctl daemon-reload
  systemctl reset-failed cholla-staging 2>/dev/null || true
  rm -rf /var/lib/cholla-staging /run/cholla-staging /run/cholla-deploy.logs
}

free_port() {
  local port
  for port in $(seq 40200 40299); do (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null || { echo "$port"; return; }; done
  fail "no free port between 40200 and 40299"
}

test_staged() {
  local print port staged address against faults=0 logs=/run/cholla-deploy.logs began streams=() took run place apart= behind=cholla odd=
  complete "$dir-staging" || fail "$dir-staging holds nothing complete. Begin with: stage"
  genuine "$dir-staging" || fail "the program in $dir-staging is not the one that was released"
  one_disk
  need_room 10240 "$dir-staging" /var/lib
  rm -f "$dir-staging/tested"
  print=$(fingerprint "$dir-staging") || fail "$dir-staging cannot be tested"
  rights "$dir-staging" "$who"
  odd=$(absolute_paths "$dir-staging/settings" "(^|[^A-Za-z0-9._/-])$dir(-staging|-old)?/")
  [[ -z $odd ]] || {
    echo "$odd" >&2
    fail "paths in the settings have to be relative to the release, such as keys/name.key, or it would read the files of another one"
  }
  # They would work for the staged service too, and there they mean something nobody meant.
  odd=$(unit_lines "$dir-staging")
  [[ -z $odd ]] || {
    echo "$odd" >&2
    fail "settings/service.conf has [Unit] lines, which would work for the staged service as well. Put them in a drop-in of the live one, /etc/systemd/system/cholla.service.d/, and nothing was changed"
  }
  valid "$dir-staging" || fail "$version does not accept its settings, see above"
  port_note "$(program "$dir-staging" --trial address)"
  if [[ -z $live_at ]]; then
    if is_up; then address=$(of_live --trial address); else address=$(program "$dir-staging" --trial address); fi
    if answers_at "$address"; then live_at=$address; fi
  fi
  if [[ -n $nothing_live ]]; then
    [[ -z $live_at ]] || fail "there is a live one at $live_at, so it is compared with that. Leave --nothing-live out"
    against=nothing
  else
    [[ -n $live_at ]] || fail "nothing to compare: no live one answers at $address. If it is somewhere else, give --live URL. If there is really none, or it is down, say --nothing-live"
    against=$live_at
  fi

  trap stop_staged EXIT
  stop_staged
  # Whatever the settings or service.conf say, the staged one gets places of its own, and where the
  # live one keeps its history it sees an empty folder: two of them would spoil each other's files.
  install -d -o cholla -g cholla -m 0750 /var/lib/cholla-staging /var/lib/cholla-staging/apart
  for place in /var/lib/cholla "$(program "$dir-staging" --trial history)"; do
    [[ -z $place || $place == "$dir-staging"/* || ! -d $place ]] || apart+="BindPaths=/var/lib/cholla-staging/apart:$place"$'\n'"ReadWritePaths=$place"$'\n'
  done
  port=$(free_port) staged=http://127.0.0.1:$port
  # The same service, apart from its place, and without the parts that are about going live.
  {
    unit_of "$dir-staging" "$dir-staging" | grep -vE '^(ExecStartPre|FileDescriptorStoreMax|Restart|RuntimeDirectoryPreserve)=' |
      sed 's/^\(StateDirectory\|RuntimeDirectory\)=cholla$/\1=cholla-staging/'
    printf '\n[Service]\nReadWritePaths=\nBindPaths=\nReadOnlyPaths=-/run/cholla\n%s' "$apart"
    # OLLA_TRIAL keeps every request away that could make a host load a model.
    printf 'Restart=no\nEnvironment=OLLA_SERVER_HOST=127.0.0.1 OLLA_SERVER_PORT=%s OLLA_TRIAL=true\n' "$port"
  } >/run/systemd/system/cholla-staging.service
  systemctl daemon-reload
  say "testing $version at $staged${live_at:+ against $live_at}"
  systemctl start cholla-staging || { journalctl -u cholla-staging -n 15 --no-pager -o cat >&2; fail "$version does not start"; }
  run=$(systemctl show cholla-staging -p InvocationID --value)
  began=$(now)
  until curl -fs -m 2 -o /dev/null "$staged/internal/health"; do
    systemctl is-active --quiet cholla-staging && (($(now) < began + proof)) || { journalctl -u cholla-staging -n 15 --no-pager -o cat >&2; fail "$version does not become healthy"; }
    sleep 0.2
  done
  program "$dir-staging" --trial all "$staged" ${live_at:+"$live_at"} || faults=1

  install -d -o root -g cholla -m 0750 "$logs" # the journal is not for everybody
  journalctl "_SYSTEMD_INVOCATION_ID=$run" --no-pager -o cat >"$logs/staged" # not those of earlier tests
  : >"$logs/live"
  if [[ -n $live_at ]]; then behind=$(holder "$live_at"); behind=${behind:+$(service_of "$behind")}; fi
  if [[ -n $behind ]]; then journalctl -u "$behind" --since -7d --no-pager -o cat >"$logs/live" 2>/dev/null || true
  else say "NOTE: what answers at $live_at is no service of this machine, so there is no log to compare with. What is new in the log may be old"; fi
  chown root:cholla "$logs"/*
  chmod 0640 "$logs"/*
  program "$dir-staging" --trial log "$logs/staged" "$logs/live" || faults=1

  # An open page and a connection that is half way through a request must not hold up a restart.
  curl -sN -m 30 -o /dev/null "$staged/internal/ui/" --next -sN -m 30 -o /dev/null "$staged/olla/fleet?wait=30" &
  streams+=($!)
  (exec 3<>"/dev/tcp/127.0.0.1/$port" && printf 'POST /olla/proxy/v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n{' >&3 && sleep 30) 2>/dev/null &
  streams+=($!)
  sleep 1
  took=$(date +%s%N)
  systemctl stop cholla-staging
  took=$((($(date +%s%N) - took) / 1000000))
  kill "${streams[@]}" 2>/dev/null || true
  wait "${streams[@]}" 2>/dev/null || true
  if ((took < 3000)); then echo "ok    it stops in $took ms"; else echo "BAD   it takes $took ms to stop, see server.shutdown_timeout"; faults=1; fi

  ((faults == 0)) || fail "$version has not passed, see BAD above. Nothing was changed"
  [[ $(fingerprint "$dir-staging") == "$print" ]] || fail "$dir-staging was changed during the test. Test again"
  echo "$print $(cat /etc/machine-id) $(boot_id) $(now) $against" >"$dir-staging/tested"
  record "$version passed, against $against"
  say "$version has passed. Within $((tested_for / 3600)) hours, and before a restart of the machine: sudo $me activate"
}

# ---- activate and revert
#
# What is open while the folders are being changed is said by notes in them, which outlive a power
# cut:
#   DIR-staging/activating   an activation that has not got as far as DIR
#   DIR/activating           it has, but the new release is not proven
#   DIR/reverting            a revert that has not begun, or was taken back
#   DIR-staging/reverting    it is in place, but the release before is not proven again. "up" in it
#                            says that the other one worked
# The one that was DIR-old goes along in "older" and is deleted only after the proof. Every state can be
# finished or undone from there: by repair at the next call, and by boot before anything starts.

# unit_lines FOLDER: the lines of [Unit] in settings/service.conf that systemd would act on for the
# staged service as well, since unit_of puts them in its file too. They name services of the machine
# and say when this one starts, which is not what they mean when the staged one fails or is stopped.
# Only a word about what the service is may pass.
unit_lines() {
  local file=$1/settings/service.conf section= line bare
  [[ -f $file ]] || return 0
  while IFS= read -r line; do
    line=${line%$'\r'}
    # systemd reads an indented section header and an indented comment as well, so the look at the
    # line has to strip the leading space first or one under an indented header would pass.
    bare=${line#"${line%%[![:space:]]*}"}
    case $bare in ''|'#'*) continue ;; esac
    case $bare in
      \[*\]) section=${bare#\[}; section=${section%%\]} ;;
      *)
        [[ $section == Unit ]] || continue
        [[ $line =~ ^[[:space:]]*([^[:space:]=]+)[[:space:]]*= ]] || continue
        case ${BASH_REMATCH[1]} in Description|Documentation|Maintainers) continue ;; esac
        printf '%s\n' "$line"
        ;;
    esac
  done <"$file"
}

# unit_of FOLDER PLACE: the service file of the release in FOLDER when it is at PLACE.
unit_of() {
  sed "s|@DIR@|$2|g" "$1/cholla.service"
  [[ ! -f $1/settings/service.conf ]] || { printf '\n# From settings/service.conf\n'; cat "$1/settings/service.conf"; }
}

# keep_before UNITS...: services that are not from this tool are set aside in the live folder,
# which goes to DIR-old with them, so that a revert brings them back.
keep_before() {
  local name to=$dir/before-cholla
  rm -rf "$to.new" "$to"
  mkdir -p "$to.new"
  for name; do
    [[ -f $units/$name.service ]] || fail "there is no $units/$name.service"
    cp -a "$units/$name.service" "$to.new/"
    [[ ! -d $units/$name.service.d ]] || cp -a "$units/$name.service.d" "$to.new/"
    ! systemctl is-enabled --quiet "$name" || touch "$to.new/$name.enabled"
    ! systemctl is-active --quiet "$name" || touch "$to.new/$name.active"
  done
  mv -T "$to.new" "$to"
}
before() { find "$1/before-cholla" -maxdepth 1 -name '*.service' -printf '%f\n' 2>/dev/null | sed 's/\.service$//' | sort; }

put_unit() { # FILE NAME, in one step
  cp -a "$1" "$units/$2.new"
  mv -T "$units/$2.new" "$units/$2"
}

# place_units: the service files that belong to the live folder. The new ones are there before old ones
# go, and it can be done again after it was broken off anywhere.
place_units() {
  local name names want_unit
  rm -f /run/systemd/system/*.service.d/"$quiet" # from a run that was killed
  if [[ -d $dir/before-cholla ]]; then
    names=$(before "$dir")
    for name in $names; do
      if [[ $name == cholla ]]; then continue; fi
      put_unit "$dir/before-cholla/$name.service" "$name.service"
      [[ ! -d $dir/before-cholla/$name.service.d ]] || cp -a "$dir/before-cholla/$name.service.d" "$units/"
    done
    if [[ -f $dir/before-cholla/cholla.service ]]; then
      [[ ! -d $dir/before-cholla/cholla.service.d ]] || cp -a "$dir/before-cholla/cholla.service.d" "$units/"
      put_unit "$dir/before-cholla/cholla.service" cholla.service
    elif ours; then
      systemctl disable --quiet cholla 2>/dev/null || true
      rm -f "$unit"
    fi
    systemctl daemon-reload
    for name in $names; do [[ ! -e $dir/before-cholla/$name.enabled ]] || systemctl enable --quiet "$name"; done
    return
  fi
  complete "$dir" || return 0
  want_unit=$(unit_of "$dir" "$dir")
  if [[ $(cat "$unit" 2>/dev/null) != "$want_unit" ]]; then
    { echo "$want_unit" >"$unit.new"; } 2>/dev/null || true
    if [[ $(cat "$unit.new" 2>/dev/null) == "$want_unit" ]]; then mv -T "$unit.new" "$unit"
    else
      rm -f "$unit.new"
      ours || fail "$unit cannot be written. Is the disk full?"
      say "NOTE: $unit cannot be written, is the disk full? The service file of the other release stays, which is for the same folder"
    fi
  fi
  [[ ! -d $dir-old/before-cholla || ! -e $dir/activating ]] || rm -rf "$unit.d" # it was for the old service
  systemctl daemon-reload
  systemctl enable --quiet cholla
}

# end_quietly NAME: ends a service within about 10 seconds. If it is killed for that, or ends with an
# error, systemd must not take it for failed: it would start what its OnFailure= names, which may
# well be a stand-in that wants the same GPU or port.
quiet=zz-cholla-deploy.conf
end_quietly() {
  local extra=/run/systemd/system/$1.service.d
  mkdir -p "$extra"
  printf '[Service]\nTimeoutStopSec=60\nSuccessExitStatus=KILL ABRT %s\n' "$(seq -s ' ' 1 255)" >"$extra/$quiet"
  systemctl daemon-reload
  timeout 10 systemctl stop "$1" || systemctl kill -s KILL "$1" || true
  for _ in $(seq 50); do
    case $(systemctl show "$1" -p ActiveState --value) in inactive | failed) break ;; esac
    sleep 0.1
  done
  rm -f "$extra/$quiet"
  rmdir "$extra" 2>/dev/null || true
  systemctl daemon-reload
}

# run_live: has systemd run what is in the live folder now, whatever ran before.
run_live() {
  local pid name end
  if [[ -d $dir/before-cholla ]]; then
    # Back to services that are not from this tool. They must not find the port taken.
    if ours; then systemctl stop cholla 2>/dev/null || true; fi
    place_units
    for name in $(before "$dir"); do [[ ! -e $dir/before-cholla/$name.active ]] || systemctl start "$name" || true; done
    return
  fi
  place_units
  if [[ -e $dir/activating ]]; then
    for name in $(before "$dir-old"); do
      if [[ $name == cholla ]]; then continue; fi
      systemctl disable --quiet "$name" 2>/dev/null || true
      end_quietly "$name"
    done
  fi
  pid=$(property MainPID)
  systemctl reset-failed cholla 2>/dev/null || true
  systemctl restart --no-block cholla
  # It gets 5 seconds to finish its answers. New connections wait meanwhile.
  end=$(($(now) + 5))
  while [[ $pid != 0 && -e /proc/$pid ]]; do
    if (($(now) >= end)); then kill -9 "$pid" 2>/dev/null || true; break; fi
    sleep 0.05
  done
}

# runs_live: the service runs the release in DIR, also if its file was replaced or deleted since. The
# process goes on with the one it has. Its path follows a rename of the folder.
runs_live() {
  local pid exe
  pid=$(property MainPID)
  exe=$(readlink "/proc/$pid/exe" 2>/dev/null) || return 1
  [[ /proc/$pid/exe -ef $dir/cholla || ${exe% (deleted)} == "$(readlink -f "$dir")/cholla" ]]
}
runs_its_file() { local pid; pid=$(property MainPID); [[ $pid != 0 && /proc/$pid/exe -ef $dir/cholla ]]; }

# of_live ARGUMENTS...: runs the program of the live release. If its file is not the one that runs,
# it may be anything, and the process is asked for its own.
of_live() {
  local binary=
  if ! runs_its_file && runs_live; then binary=/proc/$(property MainPID)/exe; fi
  program "$dir" "$@"
}

# is_up: the live release runs and is healthy. Many checks protect just that, and must not be in
# the way when there is nothing to protect.
is_up() { [[ -d $dir ]] && runs_live && of_live --health >/dev/null 2>&1; }

# lost_program: what runs is the released program of DIR, but its file is another one now, or gone.
lost_program() {
  local sum
  ! runs_its_file && runs_live || return 1
  sum=$(sed -nE 's|^([0-9a-f]{64}) [ *]\./cholla$|\1|p' "$dir/program.sums" 2>/dev/null || true)
  [[ -n $sum && $(sha256sum <"/proc/$(property MainPID)/exe") == "$sum "* ]] || return 1
  [[ ! -f $dir/cholla || $(sha256sum <"$dir/cholla") != "$sum "* ]]
}
# keep_program: the release that runs is the way back, so it gets its program again.
keep_program() {
  lost_program || return 0
  if cp "/proc/$(property MainPID)/exe" "$dir/cholla.new" && chmod 0755 "$dir/cholla.new" && mv -T "$dir/cholla.new" "$dir/cholla"; then
    say "the program in $dir was not the one that runs. It is again, for the way back"
  else
    rm -f "$dir/cholla.new"
  fi
}

# runs_another: the service runs from another folder, and nothing answers. Without a note of a change
# that was broken off, a gateway that answers is left alone, wherever it runs from.
# One that ends again and again is none: between two starts there is no process, or not yet this program.
# So the process is looked at only once.
runs_another() {
  local pid exe folder address
  ours && complete "$dir" || return 1
  pid=$(property MainPID)
  exe=$(readlink "/proc/$pid/exe" 2>/dev/null) || return 1
  exe=${exe% (deleted)}
  [[ $exe == */cholla && $exe != "$(readlink -f "$dir")/cholla" && ! /proc/$pid/exe -ef $dir/cholla ]] || return 1
  [[ -z $was_open ]] || return 0
  for folder in "$dir" "${exe%/cholla}"; do
    address=$(program "$folder" --trial address 2>/dev/null) || continue
    if answers_at "$address"; then
      say "NOTE: the gateway runs from ${exe%/cholla} and not from $dir. It answers, so nothing is restarted. The next start takes what is in $dir"
      return 1
    fi
  done
  [[ -z $(no_way_back "$dir") ]] # or a restart would only make it worse
}

# prove: it is healthy and stays so as the same process, and a host answers through it.
prove() {
  local end pid=0 name began code taken= ends=3 last
  if [[ -d $dir/before-cholla ]]; then
    sleep 3
    for name in $(before "$dir"); do [[ ! -e $dir/before-cholla/$name.active ]] || systemctl is-active --quiet "$name" || return 1; done
    return 0
  fi
  began=$(now)
  end=$((began + proof))
  while :; do
    if ! runs_live && port_taken; then
      # That is not the fault of this release, and systemd starts it again every 2 seconds. What
      # comes after that gets its full time.
      last=$(property NRestarts)
      if [[ -z $taken ]]; then say "its port is taken by something else. It is tried again for $port_patience seconds"; fi
      taken=1
      (($(now) < began + port_patience)) || { say "its port is still taken, which is no fault of this release. To see by what: ss -tanp | grep :$(program "$dir" --trial address | sed 's/.*://')"; return 1; }
      end=$(($(now) + proof)) ends=$((last + 3))
      sleep 0.5
      continue
    fi
    (($(now) < end)) || { say "it is not healthy after $proof seconds"; return 1; }
    (($(property NRestarts) < ends)) || { say "it ends again and again"; return 1; } # a restart by hand counts from 0
    sleep 0.2
    runs_live || continue
    pid=$(property MainPID)
    if of_live --health >/dev/null 2>&1 && runs_live && [[ $(property MainPID) == "$pid" ]]; then break; fi
  done
  [[ -z $fresh ]] || { sleep 2; [[ $(property MainPID) == "$pid" ]]; return; } # a new machine may have no host yet
  # Only what is this program's own doing counts against it. Hosts that are busy get more time, and
  # after that it stays all the same.
  began=$(now)
  while :; do
    code=0
    last=$((began + patience - $(now)))
    limit=$((last > 0 ? last : 1)) of_live --trial answer 2>/run/cholla-deploy.answer || code=$?
    [[ $code != 0 ]] || break
    [[ $(property MainPID) == "$pid" ]] || { say "it has crashed since it became healthy"; return 1; }
    # 2 is the program's word for it. And if time is up, the request was still waiting, whatever
    # signal it took to end it.
    if ((code == 2 || (code > 2 && $(now) >= began + patience))); then
      (($(now) < began + patience)) || { say "it is healthy, but no host has answered within $patience seconds: $(tail -1 /run/cholla-deploy.answer)"; break; }
    elif (($(now) >= began + proof)); then
      say "no host answers through it: $(tail -1 /run/cholla-deploy.answer)"
      [[ -n $answered ]] || { say "that was so before, too"; break; }
      return 1
    fi
    sleep 0.5
  done
  # It serves already, so this costs nobody anything.
  for _ in $(seq "$watched"); do
    sleep 1
    [[ $(property MainPID) == "$pid" ]] || { say "it has crashed since it became healthy"; return 1; }
  done
}

# The probe asks all the time, so that the log has the gap as a client sees it.
start_probe() {
  rm -f /run/cholla-deploy.probe
  probe_at=${1:-}
  [[ -n $probe_at ]] || return 0
  (
    exec 9>&-
    while :; do
      echo "asks $(cut -d' ' -f1 /proc/uptime)"
      curl -s "${from_below[@]}" -o /dev/null -m 30 -w '%{http_code} %{time_total}\n' "$probe_at/internal/health" || true
      sleep 0.1
    done >>/run/cholla-deploy.probe
  ) &
  probe=$!
}
stop_probe() {
  gap="not measured"
  [[ -n ${probe:-} ]] || return 0
  sleep 0.3
  kill "$probe" 2>/dev/null || true
  wait "$probe" 2>/dev/null || true
  probe=
  gap=$(awk -v end="$(cut -d' ' -f1 /proc/uptime)" '
    $1 == "asks" { asked = $2; n++; next }
    { if ($1 == "200") { if ($2 > w) w = $2 } else lost++; asked = 0 }
    END { if (asked && end - asked > 1) waits = sprintf(", and one still waits after %.0f s", end - asked); printf "longest wait %.1f s, %d of %d refused%s", w, lost, n, waits }' /run/cholla-deploy.probe)
}

# begin_changing says that something is open, to linked gateways and to the next boot.
begin_changing() {
  local name after=cholla.service
  for name in "${take_over[@]}" $(before "$dir-old"); do after+=" $name.service"; done
  # Half of it would be worse than nothing: the next boot runs it.
  if ! { install -d -m 0700 "$keep" && cat "$self" >"$keep/deploy.sh" && boot_unit "$after" >"$units/$at_boot.new" &&
    mkdir -p "$units/multi-user.target.wants" && mv -T "$units/$at_boot.new" "$units/$at_boot" &&
    ln -sfn "$units/$at_boot" "$units/multi-user.target.wants/$at_boot"; } 2>/dev/null; then
    rm -f "$units/$at_boot.new"
    done_changing
    [[ $action == revert ]] || fail "cannot write to $keep and $units. Is the disk full? Nothing was changed"
    say "NOTE: cannot write to $keep and $units, is the disk full? The revert goes on. Only a power cut in the middle of it would not be put right by itself"
  fi
  mark_changing
  open=1
  sync
}
boot_unit() { # AFTER
  cat <<EOF
$mark, only while something is being changed
[Unit]
Description=Undoes or finishes a deployment of Cholla that a power cut has broken off
DefaultDependencies=yes
Before=$1
[Service]
Type=oneshot
ExecStart=/bin/bash $keep/deploy.sh run boot --dir $dir
[Install]
WantedBy=multi-user.target
EOF
}
# mark_changing also keeps the service from taking DIR-old for itself, which it does if it is started
# without a live folder.
mark_changing() {
  echo $$ >"$changing"
  # This folder is the service's, whose user may put anything there at any time. A rename replaces a
  # file and follows no link. If a folder is in the way each time, only the linked gateways miss it.
  mkdir -p "${told%/*}"
  for _ in 1 2 3 4 5; do
    rm -rf "$told" 2>/dev/null || true
    echo $$ >"$changing.new"
    if mv -fT "$changing.new" "$told" 2>/dev/null; then return; fi
  done
  rm -f "$changing.new"
  say "NOTE: something keeps $told from being written, so that linked gateways are not told about this change"
}
unmark_changing() {
  rm -f "$changing"
  rm -rf "$told" 2>/dev/null || true
}
done_changing() {
  rm -f "$units/multi-user.target.wants/$at_boot" "$units/$at_boot"
  rm -rf "$keep"
  unmark_changing
  open=
}

settle() { # the live one is proven
  local print name
  if [[ -e $dir/activating ]]; then
    # The services from before are kept in DIR-old, and not needed any more.
    for name in $(before "$dir-old"); do [[ $name == cholla ]] || rm -rf "$units/$name.service" "$units/$name.service.d"; done
  fi
  # One that only came back keeps its own, so that an edit by hand is still seen.
  if [[ -e $dir/activating || ! -e $dir/activated ]] && complete "$dir" && print=$(fingerprint "$dir"); then
    { echo "$print" >"$dir/activated"; } 2>/dev/null ||
      say "NOTE: $dir/activated cannot be written, is the disk full? The release is live all the same, but status will take it for changed by hand"
  fi
  rm -f "$dir/activating" "$dir/reverting" "$dir/tested" "$dir/deploy-released" "$dir-staging/reverting" "$dir-staging/activating"
  rm -rf --one-file-system "$dir/older"
  if [[ -d $dir/before-cholla ]]; then rm -rf "$dir/before-cholla" "$dir/activated"; rmdir "$dir" 2>/dev/null || true; fi
  [[ -e $command || -L $command ]] || ! complete "$dir" || ln -s "$dir/cholla" "$command" || true
  sync
  done_changing
}

# go_back: the live one becomes the staged one, and the old one live. What was being prepared in
# staging goes along inside it, in "replaced", since there are only three folders.
go_back() {
  if [[ -d $dir-staging ]]; then
    rm -rf "$dir-staging/replaced" "$dir/replaced"
    mv -T "$dir-staging" "$dir/replaced"; pause_here 5
  fi
  mv -T "$dir" "$dir-staging"; pause_here 6
  # If the one before was down and damaged, and the one before that is not, then that one it is.
  if [[ -n ${was_down:-} && -d $dir-staging/older && -n $(no_way_back "$dir-old") && -z $(no_way_back "$dir-staging/older") ]]; then
    mv -T "$dir-staging/older" "$dir"
  else
    mv -T "$dir-old" "$dir"; pause_here 7
    [[ ! -d $dir-staging/older ]] || mv -T "$dir-staging/older" "$dir-old"
  fi
  rm -f "$dir-staging/activating" "$dir-staging/tested"
  run_live; pause_here 8
}

# go_forward takes a revert back.
go_forward() {
  mv -T "$dir" "$dir-old"; pause_here 9
  mv -T "$dir-staging" "$dir"; pause_here 10
  [[ ! -d $dir/replaced ]] || mv -T "$dir/replaced" "$dir-staging"
  run_live
}

# put_by_us FOLDER: it is a release or a take-over of this tool, and not somebody's own folder.
put_by_us() { complete "$1" || [[ -f $1/activated || -d $1/before-cholla ]]; }

# place_folders undoes what was broken off between two renames. Sets $repaired.
place_folders() {
  repaired='' useless='' reverted=''
  if [[ -d $dir/replaced && ! -e $dir-staging ]]; then
    mv -T "$dir/replaced" "$dir-staging"
    repaired="the revert had not begun, nothing is changed"
  fi
  if [[ ! -e $dir && -d $dir-old ]] && { [[ -e $dir-staging/activating || -e $dir-staging/reverting ]] || put_by_us "$dir-old"; }; then
    mv -T "$dir-old" "$dir"
    repaired="$(name_of "$dir") is live"
  fi
  if [[ -d $dir-staging/older && ! -e $dir-old ]]; then mv -T "$dir-staging/older" "$dir-old"; fi
  if [[ -e $dir-staging/activating ]]; then
    rm -f "$dir-staging/activating" "$dir-staging/tested"
    repaired=${repaired:-"the activation had not begun, $(name_of "$dir") is still live"}
  fi
}

# repair: finishes or undoes what was broken off. Sets $repaired.
repair() {
  local was_open=
  [[ ! -e $changing ]] || was_open=1
  [[ ! -e $units/$at_boot ]] || mark_changing # something is open, and after a power cut the mark is gone
  place_folders
  [[ ! -e $dir-staging/reverting ]] || reverted=1 # unless it is taken back below
  if [[ -d $dir/before-cholla && ! -e $dir/activating ]]; then
    run_live
    if prove; then settle; fi
    repaired=${repaired:-"the services from before run"}
  elif complete "$dir" && { [[ -e $dir/activating || -e $dir/reverting || -e $dir-staging/reverting || -d $dir/older || -n $repaired ]] || runs_another; }; then
    # Once the folders were renamed, what runs has to be the file that is there now. Otherwise it is
    # enough that it runs from there.
    if ! runs_its_file && { [[ -e $dir/activating || -e $dir-staging/reverting ]] || ! runs_live; }; then run_live; fi
    if prove; then
      settle
      repaired=${repaired:-"$(name_of "$dir") is live and answers"}
    elif [[ -e $dir/activating && -d $dir-old ]]; then
      go_back
      prove && settle
      repaired="it did not work, $(name_of "$dir") is live again"
    elif [[ $(cat "$dir-staging/reverting" 2>/dev/null) == up ]]; then
      go_forward
      prove && settle
      reverted=
      repaired="the one before did not work, $(name_of "$dir") is live again"
    else
      repaired="${repaired:-"$(name_of "$dir") is live"}, but it does not work" useless=1
    fi
  fi
  if [[ -z ${job:-} ]] && ! runs_its_file && runs_live; then
    say "NOTE: the program in $dir was replaced or deleted while the gateway runs. It goes on with the one it has, and nothing is restarted for that. The next start takes what is there"
  fi
  # Whatever is still not right, it is in its place, and systemd goes on trying it.
  rm -f "$dir/activating" "$dir/reverting" "$dir-staging/reverting"
  done_changing
}

# boot runs before the services, if something was open when the power went. An activation is
# undone, since the new release is not proven. A revert is finished, and proven once it runs.
boot() {
  local name again=
  place_folders
  if [[ -e $dir/activating && -d $dir-old ]]; then
    mv -T "$dir" "$dir-staging"
    mv -T "$dir-old" "$dir"
    [[ ! -d $dir-staging/older ]] || mv -T "$dir-staging/older" "$dir-old"
    rm -f "$dir-staging/activating" "$dir-staging/tested"
    repaired="the activation was broken off, $(name_of "$dir") is live again"
  fi
  rm -f "$dir/reverting"
  place_units
  [[ ! -e $dir/activating && ! -e $dir-staging/reverting ]] || again=1
  record "after a power cut: ${repaired:-"$(name_of "$dir") is live"}"
  # It may start only now that the files are right. This one is not waited for.
  if [[ -d $dir/before-cholla ]]; then
    for name in $(before "$dir"); do [[ ! -e $dir/before-cholla/$name.active ]] || systemctl start --no-block "$name"; done
    [[ -n $again ]] || { rm -rf "${dir:?}/before-cholla" "${dir:?}/activated"; rmdir "$dir" 2>/dev/null || true; }
  else
    systemctl start --no-block cholla
  fi
  if [[ -z $again ]]; then done_changing; return; fi
  cp "$keep/deploy.sh" "$copy"
  systemd-run --quiet --no-block --collect --unit=cholla-deploy -p After=cholla.service -p Restart=on-abnormal -p RestartSec=1 \
    bash "$copy" run repair --dir "$dir"
}

# ---- what may be deleted, and what is a way back

# foreign FOLDER: the names in it that this tool has not put there.
foreign() (
  cd "$1" || exit 1
  {
    printf '%s\n' "${notes[@]}"
    sed -nE 's|^[0-9a-f]{64} [ *]\./||p' program.sums 2>/dev/null || true
  } >/run/cholla-deploy.known
  find . -mindepth 1 \( -path ./settings -o -path ./keys -o -path ./replaced -o -path ./older \) -prune -o ! -type d -printf '%P\n' |
    { grep -vxF -f /run/cholla-deploy.known || true; } | sort
)

# not_ours FOLDER: why it may hold something that is nowhere else, or nothing. This is for DIR-old, which every
# activation deletes.
not_ours() {
  local names print
  if [[ -d $1/before-cholla ]]; then echo "it is from before this tool, with the services $(before "$1" | xargs)"; return; fi
  names=$(foreign "$1" | sed -n 1,4p | xargs -r -d '\n' printf '%q ')
  if [[ -n $names ]]; then echo "it has files that this tool has not put there: $names"; return; fi
  complete "$1" || [[ -f $1/activated ]] || { echo "it is not from this tool"; return; }
  ! complete "$1" || genuine "$1" || { echo "files of the release were changed in it"; return; }
  print=$(fingerprint "$1" 2>/dev/null) || { echo "it cannot be read"; return; }
  [[ $print == "$(cat "$1/activated" 2>/dev/null)" || $print == "$(cat "$dir/staged" 2>/dev/null)" ]] || echo "its settings or keys were changed by hand"
}

# listing FOLDER: a name for exactly what is in it, by names, sizes and times.
listing() {
  find "$1" -mindepth 1 ! -path "$1/deploy-released" \( -type d -printf '%P/\n' -o -printf '%P %s %T@ %l\n' \) | sort | sha256sum | cut -c1-8
}
released() { [[ -f $1/deploy-released && $(cat "$1/deploy-released") == "$(listing "$1")" ]]; }

# may_go FOLDER: refuses if the next activation would delete something that is not this tool's.
may_go() {
  local why
  [[ -d $1 ]] || return 0
  why=$(not_ours "$1")
  [[ -z $why ]] || released "$1" ||
    fail "$1 would be deleted, and $why. Look what is in it: sudo $me release-old"
}

release_old() {
  local why name files newest code size old=$dir-old
  [[ -d $old ]] || fail "there is no $old"
  why=$(not_ours "$old")
  [[ -n $why ]] || { say "$old is a release that this tool has put there. The next activation deletes it, nothing has to be said"; return; }
  code=$(listing "$old")
  if [[ -n $want_code ]]; then
    [[ $want_code == "$code" ]] || fail "$want_code is not for what is in $old now. Look again: sudo $me release-old"
    echo "$code" >"$old/deploy-released"
    record "$old may be deleted, $(du -sh "$old" | cut -f1): $why"
    say "the next activation deletes $old. Until then a revert still goes back to it"
    return
  fi
  echo "$old: $why. It has"
  while IFS= read -r -d '' name; do
    size=$(du -sh "$old/$name" | cut -f1)
    files=$(find "$old/$name" ! -type d -printf x | wc -c)
    newest=$(find "$old/$name" ! -type d -printf '%TY-%Tm-%Td\n' | sort | tail -1)
    printf '  %7s  %6d files  newest %-10s  %q\n' "$size" "$files" "${newest:--}" "$name"
  done < <(find "$old" -mindepth 1 -maxdepth 1 ! -name deploy-released -printf '%f\0' | sort -z)
  echo "  $(du -sh "$old" | cut -f1) in all. Copy what you still need to another place."
  echo "All of it goes at the next activation once you say so: sudo $me release-old $code"
}

# no_way_back FOLDER: why it cannot be gone back to, or nothing.
no_way_back() {
  local name
  [[ -d $1 ]] || { echo "it is not there"; return; }
  if [[ -d $1/before-cholla ]]; then
    for name in $(before "$1"); do [[ ! -e $1/before-cholla/$name.active ]] || return 0; done
    echo "none of the services in it was running"
    return
  fi
  complete "$1" || { echo "it is not complete"; return; }
  genuine "$1" || { echo "its program is damaged"; return; }
  valid "$1" >/dev/null 2>&1 || echo "it does not accept its settings"
}

# port_is_free: nothing else listens where the staged one will. It would keep the port, and the new
# service would try for ever.
port_is_free() {
  local address pid name what
  address=$(program "$dir-staging" --trial address 2>/dev/null) || return 0 # valid says more about it
  pid=$(holder "$address")
  if [[ -n $pid ]]; then
    name=$(service_of "$pid")
    [[ -n $name && " cholla ${take_over[*]} " == *" $name "* ]] && return 0
    what="$(cat "/proc/$pid/comm" 2>/dev/null || true) (process $pid)"
    [[ -n $name ]] || fail "$what listens at $address and is no service, so it cannot be replaced. End it first. Nothing was changed"
    fail "$what of the service $name listens at $address. If that is the gateway to be replaced, say --take-over with its name. Otherwise end it first. Nothing was changed"
  fi
  [[ -n $up || ${#take_over[@]} != 0 ]] || ! answers_at "$address" || fail "something answers at $address, and no process of this machine can be seen listening there. End it first. Nothing was changed"
}

print_or_odd() { fingerprint "$1" 2>/dev/null || echo odd; }

# ready_to_activate also sets $print, for what is activated, and $was_down.
ready_to_activate() {
  local host booted when against tested address up= name uptime
  complete "$dir-staging" || fail "$dir-staging holds nothing complete. Begin with: stage"
  version=$(field "$dir-staging" version)
  [[ $(field "$dir-staging" from) == https://github.com/* ]] || in_container || fail "$version is from a test and not from GitHub"
  one_disk
  genuine "$dir-staging" || fail "the program in $dir-staging is not the one that was released"
  print=$(fingerprint "$dir-staging") || fail "$dir-staging cannot be activated"
  was_down=
  if is_up; then up=1; elif ((${#take_over[@]} == 0)) && { ours || [[ -d $dir ]]; }; then was_down=1; fi
  if [[ -z $fresh ]]; then
    [[ -f $dir-staging/tested ]] || fail "$version has not been tested: sudo $me test"
    read -r tested host booted when against <"$dir-staging/tested" || true
    uptime=$(now)
    [[ $print == "$tested" ]] || fail "$dir-staging was changed after its test. Test again"
    [[ $host == "$(cat /etc/machine-id)" ]] || fail "$version was tested on another machine"
    [[ $booted == "$(boot_id)" ]] || fail "$version was tested before this machine was started again. Test again"
    ((uptime - when < tested_for && uptime >= when)) || fail "the test of $version is more than $((tested_for / 3600)) hours old. Test again"
    if [[ $against == nothing ]]; then
      address=$(program "$dir-staging" --trial address)
      [[ -z $up ]] && ! answers_at "$address" || fail "$version was tested with --nothing-live, but there is a live one. Test again"
      for name in "${take_over[@]}"; do
        ! systemctl is-active --quiet "$name" || fail "$version was tested with --nothing-live, but $name runs. Test again, with --live and its address"
      done
    fi
  fi
  may_go "$dir-old"
  if [[ -d $dir-staging/replaced && -n $(foreign "$dir-staging/replaced") ]]; then
    fail "$dir-staging/replaced would be deleted, and it has files that this tool has not put there: $(foreign "$dir-staging/replaced" | sed -n 1,4p | xargs)"
  fi
  if [[ -e $unit && " ${take_over[*]} " != *" cholla "* ]] && ! ours; then
    fail "there is a cholla.service that is not from this tool. --take-over cholla replaces it, and a revert brings it back"
  elif ((${#take_over[@]})); then
    :
  elif complete "$dir"; then
    [[ $(print_or_odd "$dir") == "$(cat "$dir-staging/staged")" ]] ||
      fail "the live one was changed after $version was staged, and that would be lost. Stage again, which takes the change along"
    if { ! genuine "$dir" && ! lost_program; } || [[ $(cat "$dir-staging/staged") == odd ]]; then
      say "NOTE: the live release is damaged. $version replaces it, but afterwards there is no way back to it"
    fi
  elif [[ -d $dir && -z $fresh ]]; then
    ours || fail "$dir is there, but not from this tool, so there would be no way back"
    lost_program || say "NOTE: the live release is not complete. $version replaces it, but afterwards there is no way back to it"
  fi
  valid "$dir-staging" || fail "$version does not accept its settings, see above"
  port_is_free
  need_room 10240 "$(dirname "$dir")" "$keep" "$units" "$log"
  [[ -z $fresh ]] || return 0
  if [[ -n $up ]]; then address=$(of_live --trial address); else address=$live_at; fi
  if [[ -n $address ]]; then program "$dir-staging" --trial loaded "$address" || fail "once it is live, $version could not show that it works. Nothing was changed"; fi
  if ! peers_well; then
    [[ -n $was_down ]] || fail "while this one restarts, the linked gateway has to be there. Nothing was changed"
    say "NOTE: the linked gateway is no help, but this one is down already"
  fi
}

# peers_well: the linked gateways can stand in for this one. One that misses a single check of its
# hosts says for some seconds that it has none, so it is asked again, but not while this one is
# down: then that time is better spent.
peers_well() {
  local said end
  end=$(($(now) + peer_patience))
  until said=$(program "$dir-staging" --trial peers 2>&1); do
    if [[ $said == *"being changed"* || -n ${was_down:-} ]] || (($(now) >= end)); then echo "$said" >&2; return 1; fi
    sleep 1
  done
  [[ -n ${1:-} ]] || echo "$said"
}

# answers_before notes whether a host answers through the one that is to go.
answers_before() {
  local code=0
  answered=1
  [[ -n ${fresh:-} ]] || ! complete "$dir" || {
    limit=10 of_live --trial answer 2>/dev/null || code=$?
    ((code != 1)) || answered=
  }
}

activate() {
  local from address= print
  ready_to_activate
  from=$(name_of "$dir")
  if [[ -d $dir ]] && runs_live; then address=$(of_live --trial address); else address=$live_at; fi
  answers_before
  begin_changing
  # Both sides mark themselves before they look at the other, so that they cannot both go on.
  if [[ -z $fresh && -z $was_down ]] && ! peers_well quiet; then done_changing; fail "the linked gateway is not there any more, see above. Nothing was changed"; fi
  rights "$dir-staging" # from here on nobody edits it
  if [[ $(fingerprint "$dir-staging") != "$print" ]]; then done_changing; fail "$dir-staging was changed just now. Test again"; fi
  if ((${#take_over[@]})); then mkdir -p "$dir"; keep_before "${take_over[@]}"; else keep_program; fi
  if [[ -d $dir-staging/replaced ]]; then
    say "what a revert had put aside in $dir-staging/replaced is deleted now"
    rm -rf "$dir-staging/replaced"
  fi
  touch "$dir-staging/activating"
  sync
  start_probe "$address"

  # DIR-old goes along until the new one is proven. If a rename fails, all of it can still be undone.
  if [[ -d $dir-old ]]; then mv -T "$dir-old" "$dir-staging/older"; fi; pause_here 1
  if [[ -d $dir ]]; then mv -T "$dir" "$dir-old"; fi; pause_here 2
  mv -T "$dir-staging" "$dir"; pause_here 3
  run_live; pause_here 4

  if prove; then
    settle
    stop_probe
    record "$from -> $version, $gap"
    say "$version is live, $gap.$([[ -n $(no_way_back "$dir-old") ]] && echo " There is no way back" || echo " To go back: sudo $dir/deploy.sh revert")"
    return
  fi
  journalctl -u cholla -n 15 --no-pager -o cat >&2 || true
  [[ -d $dir-old || -d $dir/older ]] || { rm -f "$dir/activating"; done_changing; stop_probe; fail "$version does not work, and there is nothing to go back to. See: journalctl -u cholla"; }
  go_back
  if prove; then settle; stop_probe; fail "$version did not work, $(name_of "$dir") is live again, $gap. The other is in $dir-staging"; fi
  done_changing
  stop_probe
  fail "$version did not work, and $(name_of "$dir") does not work now either, $gap. See: journalctl -u cholla"
}
# Only the tests stop between two steps, to try a kill at each of them.
pause_here() {
  [[ -e /run/cholla-deploy.pause-$1 ]] && in_container || return 0
  touch /run/cholla-deploy.paused
  while [[ -e /run/cholla-deploy.pause-$1 ]]; do sleep 0.1; done
}

revert() {
  local from address= draft= why up= to
  [[ -d $dir-old ]] || fail "there is no $dir-old to go back to"
  one_disk
  why=$(no_way_back "$dir-old")
  [[ -z $why ]] || fail "$dir-old is no way back: $why. Nothing was changed. Another release can be staged, tested and activated"
  # A release finds all it needs. The services from before need their files in /etc again.
  [[ ! -d $dir-old/before-cholla ]] || need_room 1024 "$units"
  from=$(name_of "$dir") to=$(name_of "$dir-old") was_down=
  if [[ -d $dir ]] && runs_live; then address=$(of_live --trial address); fi
  if is_up; then up=up; fi
  answers_before
  [[ ! -d $dir-staging ]] || draft=", what was there before is in $dir-staging/replaced"
  begin_changing
  keep_program
  [[ ! -d $dir ]] || { echo "$up" >"$dir/reverting"; } 2>/dev/null || true # empty it still says what goes on
  sync
  start_probe "$address"
  go_back
  if prove; then
    settle
    stop_probe
    record "$from -> $to, $gap"
    say "$to is live again, $gap. $from is in $dir-staging$draft"
    return
  fi
  if [[ -n $up ]]; then
    go_forward
    if prove; then settle; stop_probe; fail "$to did not work, $from is live again, $gap. The other is still in $dir-old"; fi
    rm -f "$dir/reverting"
    done_changing
    stop_probe
    fail "$to did not work, and $from does not work now either, $gap. See: journalctl -u cholla"
  fi
  rm -f "$dir-staging/reverting"
  done_changing
  stop_probe
  fail "$to is in place again but does not work, and $from did not either, $gap. See: journalctl -u cholla. Another release can be staged, tested with --nothing-live and activated"
}

# ---- the rest

status() {
  local folder state when within why
  for folder in "$dir-staging" "$dir" "$dir-old"; do
    printf '%-28s ' "$folder"
    if [[ ! -d $folder ]]; then echo "-"; continue; fi
    within=
    [[ ! -d $folder/replaced ]] || within+=". In replaced/: $(name_of "$folder/replaced"), put aside by a revert, goes at the next activation"
    [[ ! -d $folder/before-cholla ]] || within+=". In before-cholla/: the services from before, $(before "$folder" | xargs), which a revert starts again"
    if [[ $folder == "$dir-old" ]]; then
      why=$(not_ours "$folder")
      if [[ -n $why ]]; then released "$folder" && within+=". You have allowed the next activation to delete it" || within+=". The next activation waits until you have looked at it: $why. See release-old"; fi
    fi
    if ! complete "$folder"; then echo "not complete, or not from this tool$within"; continue; fi
    state=
    genuine "$folder" || state=", THE PROGRAM IS NOT THE RELEASED ONE"
    if [[ $folder == "$dir-staging" ]]; then
      if [[ ! -f $folder/tested ]]; then state+=", not tested"
      elif [[ $(cut -d' ' -f1 "$folder/tested") != "$(fingerprint "$folder")" ]]; then state+=", changed after its test"
      elif [[ $(cut -d' ' -f3 "$folder/tested") != "$(boot_id)" ]]; then state+=", tested before this machine was started again"
      elif when=$(($(now) - $(cut -d' ' -f4 "$folder/tested"))) && ((when > tested_for)); then state+=", its test is too old"
      else state+=", tested $((when / 60)) minutes ago"; fi
    elif [[ -e $folder/activating ]]; then state+=", NOT PROVEN YET"
    elif [[ $(cat "$folder/activated" 2>/dev/null) != "$(fingerprint "$folder")" ]]; then state+=", CHANGED BY HAND after it was activated"; fi
    echo "$(field "$folder" version)  $(kind_of "$(field "$folder" version)")  commit $(field "$folder" commit)$state$within"
  done
  # A full disk is said here too, since status is what one looks at first and it has to work then.
  why=$(no_room 10240 "$(dirname "$dir")" "$dir-staging" /var/lib /var/log "$units" "$log") || true
  [[ -z $why ]] || echo "the disk is full or almost: $why. stage, test and activate refuse until there is room"
  echo "service: $(systemctl is-active cholla 2>/dev/null || true)$(if runs_its_file; then echo ", runs the live release"; elif runs_live; then echo ", runs the live release, BUT ITS PROGRAM FILE WAS REPLACED OR DELETED SINCE"; else echo ", DOES NOT RUN THE LIVE RELEASE"; fi), $(property NRestarts) restarts after a crash"
  if complete "$dir"; then port_note "$(program "$dir" --trial address 2>/dev/null || true)"; fi
  [[ ! -e $log ]] || tail -n 5 "$log"
}

install_all() {
  if complete "$dir" || ours; then
    stage
    if [[ $(field "$dir" checksum) == "$(field "$dir-staging" checksum)" ]]; then rm -rf "$dir-staging"; say "$version is live already"; return; fi
    test_staged
    detached activate
    return
  fi
  local address
  [[ ! -e $unit ]] || fail "there is a cholla.service already. Use stage, test and activate --take-over cholla"
  [[ ! -d $dir || -d $dir/settings ]] || fail "$dir is there and not from this tool"
  stage
  address=$(program "$dir-staging" --trial address)
  ! answers_at "$address" || fail "something answers at $address already. Use test and activate --take-over with the name of its service"
  fresh=1
  detached activate
  say "the settings are in $dir/settings/cholla.yaml. To change them: sudo $dir/deploy.sh stage --settings"
}

uninstall() {
  local name
  may_go "$dir-old"
  if [[ -d $dir-staging ]]; then
    name=$(foreign "$dir-staging" | sed -n 1,4p | xargs)
    [[ -z $name ]] || fail "$dir-staging has files that this tool has not put there: $name. Take them away first"
  fi
  if ours; then
    systemctl disable --now --quiet cholla
    rm -f "$unit"
    systemctl daemon-reload
  fi
  [[ $(readlink "$command" 2>/dev/null) != "$dir/cholla" ]] || rm -f "$command"
  rm -rf --one-file-system "${dir:?}-old" "${dir:?}-staging"
  if complete "$dir"; then
    # Only what came with the release. What somebody has added stays.
    sed -nE 's|^[0-9a-f]{64} [ *]\./||p' "$dir/program.sums" | while IFS= read -r name; do rm -f "${dir:?}/${name:?}"; done
    for name in "${notes[@]}"; do rm -f "${dir:?}/${name:?}"; done
    find "$dir" -mindepth 1 \( -path "$dir/settings" -o -path "$dir/keys" \) -prune -o -type d -empty -delete 2>/dev/null || true
    name=$(print_or_odd "$dir")
    echo "$name" >"$dir/activated" # a later installation knows that they are from here
  fi
  record "done"
  say "removed. Yours are still there: $dir/settings $dir/keys /var/lib/cholla, and the user cholla"
}

# detached ACTION: runs it as a job of systemd, so that it ends properly without anybody
# connected. If it is killed it starts again, and repairs what it finds.
detached() {
  local out=/run/cholla-deploy.out shown=0 size gone=0
  exec 9>&- # the job takes the lock
  local job=(bash "$copy" run "$1" --dir "$dir" --who "$who" ${fresh:+--fresh} ${live_at:+--live "$live_at"} ${take_over[@]:+--take-over "${take_over[@]}"})
  cat "${self:-$dir-staging/deploy.sh}" >"$copy.new" # from a pipe there is only the one that was staged
  mv "$copy.new" "$copy"
  rm -f "$out" /run/cholla-deploy.result
  systemctl reset-failed cholla-deploy 2>/dev/null || true
  systemd-run --quiet --collect --unit=cholla-deploy -p Restart=on-abnormal -p RestartSec=1 \
    -p StandardOutput="append:$out" -p StandardError="append:$out" ${CHOLLA_TEST_RELEASES:+-E CHOLLA_TEST_RELEASES="$CHOLLA_TEST_RELEASES"} \
    "${job[@]}" ||
    fail "systemd cannot start the job. Nothing was changed"
  # If it was killed it starts again, and for a moment systemd may say anything about it. So it has
  # ended if it says so itself, or if there is nothing of it for 3 seconds.
  while ((gone < 15)); do
    case $(systemctl is-active cholla-deploy) in
      active | activating | deactivating | reloading) gone=0 ;;
      *) [[ ! -e /run/cholla-deploy.result ]] || break; gone=$((gone + 1)) ;;
    esac
    show
    sleep 0.2
  done
  show
  [[ $(cat /run/cholla-deploy.result 2>/dev/null) == 0 ]] || exit 1
}
show() {
  size=$(stat -c %s "$out" 2>/dev/null || echo 0)
  ((size <= shown)) || { tail -c +$((shown + 1)) "$out" | head -c $((size - shown)); shown=$size; }
}

# end_job: whatever ended it, nothing is left open, and who called it gets to know.
end_job() {
  local code=$1
  trap - EXIT
  set +e
  [[ -z ${probe:-} ]] || kill "$probe" 2>/dev/null
  if [[ -n ${open:-} && $action != repair ]]; then
    exec 9>&-
    bash "$copy" run repair --dir "$dir" --who "$who" || unmark_changing
  fi
  echo "$code" >/run/cholla-deploy.result
}

take_lock() {
  local file pid
  # Whoever can open it for reading can hold it, so that is for root only. An earlier version made it
  # readable for all.
  (umask 077; : >>"$lock")
  chmod 0600 "$lock"
  exec 9>"$lock"
  if flock -n 9; then return; fi
  action=
  while IFS= read -r file; do
    pid=${file#/proc/} pid=${pid%%/*}
    [[ $(stat -c %u "/proc/$pid" 2>/dev/null || echo 0) == 0 ]] ||
      fail "$(stat -c %U "/proc/$pid") keeps $lock open with the process $pid ($(cat "/proc/$pid/comm")), since a time when everybody could. End that process and call again"
  done < <(find /proc/[0-9]*/fd -lname "$lock" 2>/dev/null || true)
  fail "another run is at work, or what was broken off is being put right. That takes up to two minutes. See: status"
}

main() {
  local here=${BASH_SOURCE[0]:-} given= first job=
  action='' dir='' want=latest only_settings='' replace='' live_at='' nothing_live='' want_code='' open='' answered=1 fresh='' take_over=() version='' who=${SUDO_USER:-root}
  # From a pipe there is no file, and the release that is staged brings one.
  if [[ -n $here && -f $here ]]; then self=$(readlink -f "$here"); here=$(dirname "$self"); else self= here=; fi
  case ${1:-} in
    run) job=1; shift ;;
  esac
  case ${1:-} in
    stage | test | activate | revert | status | install | uninstall | release-old) action=$1; shift ;;
    repair | boot) [[ -n $job ]] || fail "what is '$1'? See --help"; action=$1; shift ;;
    -h | --help | '') [[ -z $self ]] || sed -n '2,/^set /{/^set /d;s/^# \{0,1\}//;p}' "$self"; exit 0 ;;
    *) fail "what is '$1'? See --help" ;;
  esac
  while (($#)); do
    case $1 in
      --dir | --live | --who) (($# > 1)) || fail "$1 needs a value" ;;&
      --dir) given=${2%/}; shift ;;
      --live) live_at=${2%/}; shift ;;
      --who) who=$2; shift ;;
      --fresh) [[ -n $job ]] || fail "what is '$1'? See --help"; fresh=1 ;;
      --pre) want=newest ;;
      --settings) only_settings=1 ;;
      --nothing-live) [[ $action == test || $action == install ]] || fail "$action does not take $1"; nothing_live=1 ;;
      --replace) replace=1 ;;
      --take-over)
        while (($# > 1)) && [[ $2 != --* ]]; do take_over+=("${2%.service}"); shift; done
        ((${#take_over[@]})) || take_over=(cholla)
        ;;
      [0-9a-f]*) if [[ $action == release-old && $1 =~ ^[0-9a-f]{8}$ ]]; then want_code=$1; shift; continue; fi ;;&
      [0-9]* | v[0-9]* | cholla-v[0-9]*) [[ $action == stage || $action == install ]] || fail "$action takes no version"; want=$1 ;;
      *) fail "what is '$1'? See --help" ;;
    esac
    shift
  done

  [[ $(uname -s) == Linux && -d /run/systemd/system ]] || { action=; fail "this is for Linux with systemd. Elsewhere unpack a release by hand"; }
  [[ $(id -u) == 0 ]] || { echo "cholla: it needs root, run it with sudo" >&2; exit 1; }
  for first in curl tar sha256sum runuser useradd flock systemd-run awk; do command -v "$first" >/dev/null || fail "$first is missing, install it first"; done

  if ours; then
    dir=$(sed -n 's|^WorkingDirectory=-||p' "$unit" | sed -n 1p)
  elif [[ -n $here && -f $here/release ]]; then
    dir=${here%-staging}; dir=${dir%-old}
  fi
  [[ -z $given || -z $dir || $given == "$dir" ]] || fail "it is installed in $dir already"
  dir=${dir:-${given:-/opt/cholla}}
  # It goes into the service file, and the service cannot see anything in a home folder.
  [[ $dir =~ ^(/[A-Za-z0-9._-]+)+$ && $dir != *..* ]] || fail "the folder must be an absolute path of plain characters"
  [[ $dir != /home/* && $dir != /root/* && $dir != /tmp/* && $dir != /run/* ]] || fail "$dir is not a place for a service. /opt/cholla or /srv/cholla is"

  me=$dir/deploy.sh
  complete "$dir" || me=$dir-staging/deploy.sh
  if [[ $action == status ]]; then status; return; fi
  take_lock
  if [[ $action == boot ]]; then boot; return; fi
  [[ -z $job ]] || trap 'end_job $?' EXIT
  repair
  if [[ -n $repaired ]]; then
    record "repaired: $repaired"
    say "an earlier run was broken off: $repaired"
    # A job that was started again says how that ended. But if nothing works, go on: another release
    # may be the way out, and whether it was tested is looked at again.
    [[ -z $job || $action == repair || -n $useless ]] || { [[ -n $reverted && $action == revert || $action == activate && -f $dir/activated && ! -e $dir-staging ]]; return; }
  fi
  [[ $action != repair ]] || return 0
  if [[ -z $self ]] && [[ $action != install && $action != stage ]]; then fail "from a pipe only install and stage work"; fi
  case $action in
    stage) stage ;;
    test) version=$(field "$dir-staging" version); test_staged ;;
    activate | revert) if [[ -n $job ]]; then "$action"; else detached "$action"; fi ;;
    install) install_all ;;
    uninstall) uninstall ;;
    release-old) release_old ;;
  esac
}

# Called only here, so that a download that was cut off does nothing.
main "$@"
