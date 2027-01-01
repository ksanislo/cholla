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
#   sudo DIR/deploy.sh test [--live URL]
#        runs it beside the live one and compares them
#   sudo DIR/deploy.sh activate [--take-over UNIT...]
#        rm -r DIR-old; mv DIR DIR-old; mv DIR-staging DIR; restart. It goes back by itself if
#        the new one does not answer. --take-over replaces services that are not from this tool.
#   sudo DIR/deploy.sh revert
#        mv DIR DIR-staging; mv DIR-old DIR; restart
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
unit=/etc/systemd/system/cholla.service
mark="# Written by Cholla's deploy.sh"
log=/var/log/cholla-deploy.log
lock=/run/lock/cholla-deploy.lock
changing=/run/cholla/changing       # the service tells linked gateways about it
copy=/run/cholla-deploy.sh          # the folder this script is in moves while it works
command=/usr/local/bin/cholla
proof=15                            # seconds for the new one to become healthy, and again to answer
watched=5                           # seconds that it has to stay up after that
tested_for=$((4 * 3600))            # hosts and keys change, so a test is not good for ever

say() { echo "cholla: $*"; }
fail() { note_failure "$*"; echo "cholla: $*" >&2; exit 1; }
note_failure() { [[ -z ${action:-} || $action == status ]] || record "FAILED: $*"; }
record() { printf '%s  %s  %s  %s\n' "$(date +%FT%T%z)" "${who:-root}" "$action" "$*" >>"$log"; }
field() { sed -n "s/^$2=//p" "$1/release" 2>/dev/null; }
name_of() { [[ ! -d $1 ]] && echo nothing || { local v; v=$(field "$1" version); echo "${v:-something not from this tool}"; }; }
ours() { [[ -f $unit ]] && grep -qF "$mark" "$unit"; }
property() { systemctl show cholla -p "$1" --value; }
in_container() { systemd-detect-virt --container --quiet; }

# Only for this tool's own tests: releases from a server on this machine, and only inside a
# container. They are marked, and no other machine activates one.
if [[ -n ${CHOLLA_TEST_RELEASES:-} ]]; then
  [[ $CHOLLA_TEST_RELEASES == http://127.0.0.1:* ]] && in_container || { echo "CHOLLA_TEST_RELEASES is only for tests in a container" >&2; exit 1; }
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
  odd=$(find . ! -type f ! -type d -print -quit)
  [[ -z $odd ]] || { echo "cholla: $1/$odd is neither a file nor a folder" >&2; exit 1; }
  {
    find . -type d ! -path './replaced*' -print0 | sort -z
    find . -type f ! -path ./tested ! -path ./activated ! -path ./activating ! -path './replaced/*' -print0 | sort -z | xargs -0 sha256sum --
  } | sha256sum | cut -d' ' -f1
)

# one_disk: a rename is only one step within a file system.
one_disk() {
  local folder place
  place=$(stat -c %d "$(dirname "$dir")")
  for folder in "$dir" "$dir-staging" "$dir-old"; do
    [[ ! -L $folder ]] || fail "$folder is a link, it has to be a folder"
    [[ ! -e $folder || $(stat -c %d "$folder") == "$place" ]] || fail "$folder is on another disk than $(dirname "$dir")"
  done
}

# program FOLDER ARGUMENTS...: runs its cholla as the service would, without the sandbox.
program() (
  cd "$1" || exit 1
  shift
  settings=() known=()
  read -ra settings <<<"$(property Environment)"
  for s in "${settings[@]}"; do [[ $s != OLLA_[A-Z]*=* ]] || known+=("$s"); done
  exec runuser -u cholla -- env "${known[@]}" "./cholla" -c settings/cholla.yaml "$@"
)

valid() {
  local report
  report=$(program "$1" --validate-config 2>&1) && return 0
  grep -E '^\[(FAIL|WARN)|^  ' <<<"$report" >&2 || echo "$report" >&2
  ! grep -q '^\[FAIL' <<<"$report" && grep -q '^\[WARN' <<<"$report" # the service starts with warnings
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

get() { curl -fsSL --retry 3 --connect-timeout 20 "$@"; }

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
  local to=$dir-staging/download arch name sum
  case $(uname -m) in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "there is no release for $(uname -m)" ;;
  esac
  name=cholla-$version-linux-$arch
  mkdir "$to"
  say "downloading $version"
  get -o "$to/archive" "$site/releases/download/cholla-v$version/$name.tar.gz" || fail "cannot download $name.tar.gz"
  get -o "$to/sums" "$site/releases/download/cholla-v$version/cholla-$version-checksums.txt" || fail "cannot download the checksums of $version"
  sum=$(awk -v name="$name.tar.gz" '$2 == name || $2 == "*" name { print $1 }' "$to/sums")
  [[ $sum =~ ^[0-9a-f]{64}$ ]] || fail "$name.tar.gz has no published checksum"
  echo "$sum  $to/archive" | sha256sum -c --status || fail "the checksum of $name.tar.gz is not the published one"
  tar -xzf "$to/archive" -C "$to" --no-same-owner --no-same-permissions
  [[ -x $to/$name/cholla && -f $to/$name/deploy.sh && -f $to/$name/cholla.service ]] || fail "$version is from before this tool, which cannot deploy it"
  rm "$to/archive" "$to/sums"
  (cd "$to/$name" && find . -type f -print0 | sort -z | xargs -0 sha256sum --) >"$to/program.sums"
  find "$to/$name" -mindepth 1 -maxdepth 1 -exec mv -t "$dir-staging" {} +
  mv "$to/program.sums" "$dir-staging/"
  rm -r "$to"
  {
    echo "version=$version"
    echo "commit=$("$dir-staging/cholla" --version 2>&1 | sed $'s/\x1b\\[[0-9;]*m//g' | grep -oiE 'commit[: ]+[0-9a-f]{7,40}' | grep -oE '[0-9a-f]{7,40}$' | head -1)"
    echo "checksum=$sum"
    echo "from=$site"
  } >"$dir-staging/release"
}

stage() {
  local part settled= base
  one_disk
  if [[ -e $dir-staging ]]; then
    [[ -n $replace ]] || fail "$dir-staging holds $(name_of "$dir-staging") already. Go on with it, or throw it away with --replace"
    rm -rf "$dir-staging"
  fi
  id -u cholla >/dev/null 2>&1 ||
    useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin cholla
  [[ -n $only_settings ]] || find_version
  mkdir -p "$(dirname "$dir")"
  trap 'rm -rf "$dir-staging"' EXIT # until it is complete
  mkdir "$dir-staging"
  if [[ -n $only_settings ]]; then
    complete "$dir" || fail "there is no live release to copy"
    cp -R "$dir/." "$dir-staging/"
    rm -rf "$dir-staging"/{staged,tested,activated,activating,replaced,before-cholla}
    genuine "$dir-staging" || fail "the program in $dir is not the one that was released. Stage the version again: stage $(field "$dir" version)"
    version=$(field "$dir" version)
  else
    download
    for part in settings keys; do
      if [[ -d $dir/$part ]]; then cp -R "$dir/$part" "$dir-staging/"; settled=1; else mkdir "$dir-staging/$part"; fi
    done
    if [[ ! -e $dir-staging/settings/cholla.yaml ]]; then
      cp "$dir-staging/config.yaml" "$dir-staging/settings/cholla.yaml"
      settled=
    fi
  fi
  if complete "$dir"; then
    base=$(fingerprint "$dir") || fail "$dir cannot be read"
    if [[ $base != "$(cat "$dir/activated" 2>/dev/null)" ]]; then
      say "NOTE: somebody has edited $dir after it was activated. The settings and keys are taken as they are now"
    fi
  else
    base=none
  fi
  rights "$dir-staging" "$who"
  if command -v restorecon >/dev/null; then restorecon -RF "$dir-staging" || true; fi
  echo "$base" >"$dir-staging/staged" # last, because it says that staging is complete
  trap - EXIT
  record "$version, $(kind_of "$version")"
  say "$version is in $dir-staging, $(kind_of "$version"), with ${settled:+the live settings}$([[ -n $settled || -n $only_settings ]] || echo "the default settings"). Edit $dir-staging/settings if needed, then: sudo $me test"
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
  local print port staged faults=0 logs=/run/cholla-deploy.logs began streams=() took run place apart=
  complete "$dir-staging" || fail "$dir-staging holds nothing complete. Begin with: stage"
  genuine "$dir-staging" || fail "the program in $dir-staging is not the one that was released"
  one_disk
  rm -f "$dir-staging/tested"
  print=$(fingerprint "$dir-staging") || fail "$dir-staging cannot be tested"
  rights "$dir-staging" "$who"
  if grep -rnE "(^|[^A-Za-z0-9._/-])$dir(-staging|-old)?/" "$dir-staging/settings" >&2; then
    fail "paths in the settings have to be relative to the release, such as keys/name.key, or it would read the files of another one"
  fi
  valid "$dir-staging" || fail "$version does not accept its settings, see above"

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
    printf 'Restart=no\nEnvironment=OLLA_SERVER_HOST=127.0.0.1 OLLA_SERVER_PORT=%s\n' "$port"
  } >/run/systemd/system/cholla-staging.service
  systemctl daemon-reload
  say "testing $version at $staged${live_at:+ against $live_at}"
  systemctl start cholla-staging || { journalctl -u cholla-staging -n 15 --no-pager -o cat >&2; fail "$version does not start"; }
  run=$(systemctl show cholla-staging -p InvocationID --value)
  began=$SECONDS
  until curl -fs -m 2 -o /dev/null "$staged/internal/health"; do
    systemctl is-active --quiet cholla-staging && ((SECONDS < began + proof)) || { journalctl -u cholla-staging -n 15 --no-pager -o cat >&2; fail "$version does not become healthy"; }
    sleep 0.2
  done
  if [[ -z $live_at ]] && complete "$dir" && systemctl is-active --quiet cholla; then live_at=$(program "$dir" --trial address); fi
  program "$dir-staging" --trial all "$staged" ${live_at:+"$live_at"} || faults=1

  mkdir -p "$logs"
  journalctl "_SYSTEMD_INVOCATION_ID=$run" --no-pager -o cat >"$logs/staged" # not those of earlier tests
  journalctl -u cholla --since -7d --no-pager -o cat >"$logs/live" 2>/dev/null || true
  chmod -R a+rX "$logs"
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
  echo "$print $(cat /etc/machine-id) $(date +%s)" >"$dir-staging/tested"
  record "$version passed"
  say "$version has passed. Within $((tested_for / 3600)) hours: sudo $me activate"
}

# ---- activate and revert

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
    [[ -f /etc/systemd/system/$name.service ]] || fail "there is no /etc/systemd/system/$name.service"
    cp -a "/etc/systemd/system/$name.service" "$to.new/"
    [[ ! -d /etc/systemd/system/$name.service.d ]] || cp -a "/etc/systemd/system/$name.service.d" "$to.new/"
    ! systemctl is-enabled --quiet "$name" || touch "$to.new/$name.enabled"
    ! systemctl is-active --quiet "$name" || touch "$to.new/$name.active"
  done
  mv -T "$to.new" "$to"
}
before() { find "$1/before-cholla" -maxdepth 1 -name '*.service' -printf '%f\n' 2>/dev/null | sed 's/\.service$//' | sort; }

# run_live: has systemd run what is in the live folder now, whatever ran before.
run_live() {
  local pid name end names
  if [[ -d $dir/before-cholla ]]; then
    # Back to services that are not from this tool. They must not find the port taken.
    systemctl disable --quiet cholla 2>/dev/null || true
    systemctl stop cholla 2>/dev/null || true
    rm -f "$unit"
    names=$(before "$dir")
    for name in $names; do cp -a "$dir/before-cholla/$name.service"* /etc/systemd/system/; done
    systemctl daemon-reload
    for name in $names; do
      [[ ! -e $dir/before-cholla/$name.enabled ]] || systemctl enable --quiet "$name"
      [[ ! -e $dir/before-cholla/$name.active ]] || systemctl start "$name"
    done
    return
  fi
  if [[ -d $dir-old/before-cholla ]]; then
    names=$(before "$dir-old")
    for name in $names; do
      if [[ $name != cholla ]] || ! ours; then
        systemctl disable --quiet "$name" 2>/dev/null || true
        timeout 10 systemctl stop "$name" || systemctl kill -s KILL "$name" || true
        rm -rf "/etc/systemd/system/$name.service" "/etc/systemd/system/$name.service.d"
      fi
    done
  fi
  unit_of "$dir" "$dir" >"$unit.new"
  mv "$unit.new" "$unit"
  systemctl daemon-reload
  systemctl enable --quiet cholla
  pid=$(property MainPID)
  systemctl reset-failed cholla 2>/dev/null || true
  systemctl restart --no-block cholla
  # It gets 5 seconds to finish its answers. New connections wait meanwhile.
  end=$((SECONDS + 5))
  while [[ $pid != 0 && -e /proc/$pid ]]; do
    if ((SECONDS >= end)); then kill -9 "$pid" 2>/dev/null || true; break; fi
    sleep 0.05
  done
}

runs_live() { local pid; pid=$(property MainPID); [[ $pid != 0 && /proc/$pid/exe -ef $dir/cholla ]]; }

# runs_another: the folders were renamed, and the restart did not come any more.
runs_another() { ours && systemctl is-active --quiet cholla && ! runs_live && genuine "$dir"; }

# prove: it is healthy and stays so as the same process, and a host answers through it.
prove() {
  local end=$((SECONDS + proof)) pid=0 name
  if [[ -d $dir/before-cholla ]]; then
    sleep 3
    for name in $(before "$dir"); do [[ ! -e $dir/before-cholla/$name.active ]] || systemctl is-active --quiet "$name" || return 1; done
    return 0
  fi
  while :; do
    ((SECONDS < end)) || { say "it is not healthy after $proof seconds"; return 1; }
    (($(property NRestarts) < 3)) || { say "it ends again and again"; return 1; } # a restart by hand counts from 0
    sleep 0.2
    runs_live || continue
    pid=$(property MainPID)
    if program "$dir" --health >/dev/null 2>&1 && runs_live && [[ $(property MainPID) == "$pid" ]]; then break; fi
  done
  [[ -z $fresh ]] || { sleep 2; [[ $(property MainPID) == "$pid" ]]; return; } # a new machine may have no host yet
  end=$((SECONDS + proof))
  until program "$dir" --trial answer 2>/run/cholla-deploy.answer; do
    ((SECONDS < end)) || { say "no host answers through it: $(tail -1 /run/cholla-deploy.answer)"; return 1; }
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
      curl -s -o /dev/null -m 30 -w '%{http_code} %{time_total}\n' "$probe_at/internal/health" >>/run/cholla-deploy.probe || true
      sleep 0.1
    done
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
  gap=$(awk '{ if ($1 == "200") { if ($2 > w) w = $2 } else lost++ } END { printf "longest wait %.1f s, %d of %d refused", w, lost, NR }' /run/cholla-deploy.probe)
}

# The folder is the service's. What is there is replaced and never followed, if it is a link.
begin_changing() { rm -f "$changing"; (set -C; echo $$ >"$changing"); }
done_changing() { rm -f "$changing"; }
settle() { # the live one is proven
  local print
  # One that only came back keeps its own, so that an edit by hand is still seen.
  if [[ -e $dir/activating || ! -e $dir/activated ]] && print=$(fingerprint "$dir"); then echo "$print" >"$dir/activated"; fi
  rm -f "$dir/activating" "$dir/tested"
  if [[ -d $dir/before-cholla ]]; then rm -rf "$dir/before-cholla" "$dir/activated"; rmdir "$dir" 2>/dev/null || true; fi
  [[ -e $command && ! -L $command ]] || ! complete "$dir" || ln -sfn "$dir/cholla" "$command"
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
  mv -T "$dir-old" "$dir"; pause_here 7
  rm -f "$dir-staging/activating" "$dir-staging/tested"
  run_live; pause_here 8
}

# repair: finishes or undoes what was broken off, by a kill or a power cut. Sets $repaired.
repair() {
  repaired=
  if [[ -d $dir/replaced && ! -e $dir-staging ]]; then
    mv -T "$dir/replaced" "$dir-staging" # a revert that had not begun yet
    repaired="the revert had not begun, nothing is changed"
  fi
  if [[ ! -e $dir && -d $dir-old ]]; then
    mv -T "$dir-old" "$dir"
    repaired="$(name_of "$dir") is live"
  fi
  if [[ -e $dir-staging/activating ]]; then
    rm -f "$dir-staging/activating" "$dir-staging/tested"
    # It may be half deleted, and then it is no way back.
    [[ ! -d $dir-old ]] || [[ -d $dir-old/before-cholla ]] || [[ $(fingerprint "$dir-old") == "$(cat "$dir-old/activated" 2>/dev/null)" ]] || rm -rf "$dir-old"
    repaired=${repaired:-"the activation had not begun, $(name_of "$dir") is still live"}
  fi
  if [[ -d $dir/before-cholla && ! -e $dir/activating ]]; then
    if ours; then run_live; else rm -rf "$dir/before-cholla"; rmdir "$dir" 2>/dev/null || true; fi
    repaired=${repaired:-"the services from before run"}
  elif complete "$dir" && { [[ -e $dir/activating || -n $repaired ]] || runs_another; }; then
    if ! runs_live; then run_live; fi
    if prove; then
      settle
      repaired=${repaired:-"$(name_of "$dir") is live and answers"}
    elif [[ -e $dir/activating && -d $dir-old ]]; then
      go_back
      prove && settle
      repaired="it did not answer, $(name_of "$dir") is live again"
    else
      repaired="$repaired, but it does not answer"
    fi
  fi
  done_changing
}

# ready_to_activate also sets $print, for what is activated.
ready_to_activate() {
  local host when tested
  complete "$dir-staging" || fail "$dir-staging holds nothing complete. Begin with: stage"
  version=$(field "$dir-staging" version)
  [[ $(field "$dir-staging" from) == https://github.com/* ]] || in_container || fail "$version is from a test and not from GitHub"
  one_disk
  genuine "$dir-staging" || fail "the program in $dir-staging is not the one that was released"
  print=$(fingerprint "$dir-staging") || fail "$dir-staging cannot be activated"
  if [[ -z $fresh ]]; then
    [[ -f $dir-staging/tested ]] || fail "$version has not been tested: sudo $me test"
    read -r tested host when <"$dir-staging/tested"
    [[ $print == "$tested" ]] || fail "$dir-staging was changed after its test. Test again"
    [[ $host == "$(cat /etc/machine-id)" ]] || fail "$version was tested on another machine"
    (($(date +%s) - when < tested_for && $(date +%s) >= when)) || fail "the test of $version is more than $((tested_for / 3600)) hours old. Test again"
  fi
  if complete "$dir"; then
    genuine "$dir" || fail "the live program is damaged, so there would be no way back. See: status"
    [[ $(fingerprint "$dir") == "$(cat "$dir-staging/staged")" ]] ||
      fail "the live one was changed after $version was staged, and that would be lost. Stage again, which takes the change along"
  elif [[ -e $unit ]] && ! ours && ((${#take_over[@]} == 0)); then
    fail "there is a cholla.service that is not from this tool. --take-over cholla replaces it, and a revert brings it back"
  elif [[ -d $dir && -z $fresh ]] && ((${#take_over[@]} == 0)); then
    fail "$dir is there, but not from this tool, so there would be no way back"
  fi
  valid "$dir-staging" || fail "$version does not accept its settings, see above"
  if [[ -z $fresh ]]; then program "$dir-staging" --trial peers || fail "while this one restarts, the linked gateway has to be there. Nothing was changed"; fi
}

activate() {
  local from address= print
  ready_to_activate
  from=$(name_of "$dir")
  if complete "$dir" && runs_live; then address=$(program "$dir" --trial address); else address=$live_at; fi
  mkdir -p /run/cholla
  begin_changing
  # Both sides mark themselves before they look at the other, so that they cannot both go on.
  if [[ -z $fresh ]] && ! program "$dir-staging" --trial peers >/dev/null; then done_changing; fail "the linked gateway is being changed right now. Nothing was changed"; fi
  rights "$dir-staging" # from here on nobody edits it
  if [[ $(fingerprint "$dir-staging") != "$print" ]]; then done_changing; fail "$dir-staging was changed just now. Test again"; fi
  if ((${#take_over[@]})); then mkdir -p "$dir"; keep_before "${take_over[@]}"; fi
  if [[ -d $dir-staging/replaced ]]; then
    say "what a revert had put aside in $dir-staging/replaced is deleted now"
    rm -rf "$dir-staging/replaced"
  fi
  touch "$dir-staging/activating"
  sync
  start_probe "$address"

  rm -rf "$dir-old"; pause_here 1
  if [[ -d $dir ]]; then mv -T "$dir" "$dir-old"; fi; pause_here 2
  mv -T "$dir-staging" "$dir"; pause_here 3
  run_live; pause_here 4

  if prove; then
    settle
    stop_probe
    record "$from -> $version, $gap"
    say "$version is live, $gap. To go back: sudo $dir/deploy.sh revert"
    return
  fi
  journalctl -u cholla -n 15 --no-pager -o cat >&2 || true
  [[ -d $dir-old ]] || { done_changing; stop_probe; fail "$version does not work, and there is nothing to go back to. See: journalctl -u cholla"; }
  go_back
  if prove; then settle; stop_probe; fail "$version did not work, $(name_of "$dir") is live again, $gap. The other is in $dir-staging"; fi
  done_changing
  stop_probe
  fail "$version did not work, and $(name_of "$dir") does not answer now either, $gap. See: journalctl -u cholla"
}
# Only the tests stop between two steps, to try a kill at each of them.
pause_here() {
  [[ -e /run/cholla-deploy.pause-$1 ]] && in_container || return 0
  touch /run/cholla-deploy.paused
  while [[ -e /run/cholla-deploy.pause-$1 ]]; do sleep 0.1; done
}

revert() {
  local from address= draft=
  [[ -d $dir-old ]] || fail "there is no $dir-old to go back to"
  one_disk
  from=$(name_of "$dir")
  ! complete "$dir" || ! runs_live || address=$(program "$dir" --trial address)
  [[ ! -d $dir-staging ]] || draft=", what was there before is in $dir-staging/replaced"
  mkdir -p /run/cholla
  begin_changing
  start_probe "$address"
  go_back
  if prove; then
    settle
    stop_probe
    record "$from -> $(name_of "$dir"), $gap"
    say "$(name_of "$dir") is live again, $gap. $from is in $dir-staging$draft"
    return
  fi
  done_changing
  stop_probe
  fail "$(name_of "$dir") is in place again but does not answer, $gap. See: journalctl -u cholla"
}

# ---- the rest

status() {
  local folder state when within
  for folder in "$dir-staging" "$dir" "$dir-old"; do
    printf '%-28s ' "$folder"
    if [[ ! -d $folder ]]; then echo "-"; continue; fi
    within=
    [[ ! -d $folder/replaced ]] || within+=". In replaced/: $(name_of "$folder/replaced"), put aside by a revert, goes at the next activation"
    [[ ! -d $folder/before-cholla ]] || within+=". In before-cholla/: the services from before, $(before "$folder" | xargs), which a revert starts again. The next activation deletes this folder"
    if ! complete "$folder"; then echo "not complete, or not from this tool$within"; continue; fi
    state=
    genuine "$folder" || state=", THE PROGRAM IS NOT THE RELEASED ONE"
    if [[ $folder == "$dir-staging" ]]; then
      if [[ ! -f $folder/tested ]]; then state+=", not tested"
      elif [[ $(cut -d' ' -f1 "$folder/tested") != "$(fingerprint "$folder")" ]]; then state+=", changed after its test"
      elif when=$(($(date +%s) - $(cut -d' ' -f3 "$folder/tested"))) && ((when > tested_for)); then state+=", its test is too old"
      else state+=", tested $((when / 60)) minutes ago"; fi
    elif [[ -e $folder/activating ]]; then state+=", NOT PROVEN YET"
    elif [[ $(cat "$folder/activated" 2>/dev/null) != "$(fingerprint "$folder")" ]]; then state+=", CHANGED BY HAND after it was activated"; fi
    echo "$(field "$folder" version)  $(kind_of "$(field "$folder" version)")  commit $(field "$folder" commit)$state$within"
  done
  echo "service: $(systemctl is-active cholla 2>/dev/null || true)$(runs_live && echo ", runs the live release" || echo ", DOES NOT RUN THE LIVE RELEASE"), $(property NRestarts) restarts after a crash"
  [[ ! -e $log ]] || tail -n 5 "$log"
}

install_all() {
  if complete "$dir"; then
    stage
    if [[ $(field "$dir" checksum) == "$(field "$dir-staging" checksum)" ]]; then rm -rf "$dir-staging"; say "$version is live already"; return; fi
    test_staged
    detached activate
    return
  fi
  [[ ! -e $unit ]] || ours || fail "there is a cholla.service already. Use stage, test and activate --take-over cholla"
  [[ ! -d $dir || -d $dir/settings ]] || fail "$dir is there and not from this tool"
  stage
  fresh=1
  detached activate
  say "the settings are in $dir/settings/cholla.yaml. To change them: sudo $dir/deploy.sh stage --settings"
}

uninstall() {
  if ours; then
    systemctl disable --now --quiet cholla
    rm -f "$unit"
    systemctl daemon-reload
  fi
  [[ $(readlink "$command" 2>/dev/null) != "$dir/cholla" ]] || rm -f "$command"
  rm -rf "$dir-old" "$dir-staging"
  [[ ! -d $dir ]] || find "$dir" -mindepth 1 -maxdepth 1 ! -name settings ! -name keys -exec rm -rf {} +
  record "done"
  say "removed. Yours are still there: $dir/settings $dir/keys /var/lib/cholla, and the user cholla"
}

# detached ACTION: runs it as a job of systemd, so that it ends properly without anybody
# connected. If it is killed it starts again, and repairs what it finds.
detached() {
  local out=/run/cholla-deploy.out shown=0 size
  exec 9>&- # the job takes the lock
  cat "${self:-$dir-staging/deploy.sh}" >"$copy.new" # from a pipe there is only the one that was staged
  mv "$copy.new" "$copy"
  rm -f "$out" /run/cholla-deploy.result
  systemctl reset-failed cholla-deploy 2>/dev/null || true
  systemd-run --quiet --collect --unit=cholla-deploy -p Restart=on-abnormal -p RestartSec=1 \
    -p StandardOutput="append:$out" -p StandardError="append:$out" ${CHOLLA_TEST_RELEASES:+-E CHOLLA_TEST_RELEASES="$CHOLLA_TEST_RELEASES"} \
    bash "$copy" run "$1" --dir "$dir" --who "$who" ${fresh:+--fresh} ${live_at:+--live "$live_at"} ${take_over[@]:+--take-over "${take_over[@]}"} ||
    fail "systemd cannot start the job. Nothing was changed"
  while systemctl status cholla-deploy >/dev/null 2>&1 || [[ $(systemctl is-active cholla-deploy) == activating ]]; do show; sleep 0.2; done
  show
  [[ $(cat /run/cholla-deploy.result 2>/dev/null) == 0 ]] || exit 1
}
show() {
  size=$(stat -c %s "$out" 2>/dev/null || echo 0)
  ((size <= shown)) || { tail -c +$((shown + 1)) "$out" | head -c $((size - shown)); shown=$size; }
}

take_lock() {
  exec 9>"$lock"
  flock -n 9 || { action=; fail "another run is at work. See: status"; }
}

main() {
  local here=${BASH_SOURCE[0]:-} given= first job=
  action='' dir='' want=latest only_settings='' replace='' live_at='' fresh='' take_over=() version='' who=${SUDO_USER:-root}
  # From a pipe there is no file, and the release that is staged brings one.
  if [[ -n $here && -f $here ]]; then self=$(readlink -f "$here"); here=$(dirname "$self"); else self= here=; fi
  case ${1:-} in
    run) job=1; shift ;;
  esac
  case ${1:-} in
    stage | test | activate | revert | status | install | uninstall) action=$1; shift ;;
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
      --replace) replace=1 ;;
      --take-over)
        while (($# > 1)) && [[ $2 != --* ]]; do take_over+=("${2%.service}"); shift; done
        ((${#take_over[@]})) || take_over=(cholla)
        ;;
      [0-9]* | v[0-9]* | cholla-v[0-9]*) [[ $action == stage || $action == install ]] || fail "$action takes no version"; want=$1 ;;
      *) fail "what is '$1'? See --help" ;;
    esac
    shift
  done

  [[ $(uname -s) == Linux && -d /run/systemd/system ]] || { action=; fail "this is for Linux with systemd. Elsewhere unpack a release by hand"; }
  [[ $(id -u) == 0 ]] || { echo "cholla: it needs root, run it with sudo" >&2; exit 1; }
  for first in curl tar sha256sum runuser useradd flock systemd-run awk; do command -v "$first" >/dev/null || fail "$first is missing, install it first"; done

  if ours; then
    dir=$(sed -n 's|^WorkingDirectory=-||p' "$unit" | head -1)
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
  if [[ -n $job ]]; then
    trap 'rc=$?; [[ -z ${probe:-} ]] || kill "$probe" 2>/dev/null; echo "$rc" >/run/cholla-deploy.result' EXIT
  fi
  repair
  if [[ -n $repaired ]]; then
    record "repaired: $repaired"
    say "an earlier run was broken off: $repaired"
    [[ -z $job ]] || { [[ $action == activate && -f $dir/activated && ! -e $dir-staging ]]; return; }
  fi
  if [[ -z $self ]] && [[ $action != install && $action != stage ]]; then fail "from a pipe only install and stage work"; fi
  case $action in
    stage) stage ;;
    test) version=$(field "$dir-staging" version); test_staged ;;
    activate | revert) if [[ -n $job ]]; then "$action"; else detached "$action"; fi ;;
    install) install_all ;;
    uninstall) uninstall ;;
  esac
}

# Called only here, so that a download that was cut off does nothing.
main "$@"
