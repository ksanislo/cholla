#!/usr/bin/env bash
# Runs one part inside the container, started by test-install.sh.
set -uo pipefail
bad=0 D=/opt/cholla P=http://127.0.0.1:40114
export CHOLLA_TEST_RELEASES=http://127.0.0.1:8000 SUDO_USER=alice
ok() { if "${@:2}" >/tmp/out 2>&1; then echo "ok    $1"; else echo "BAD   $1"; { grep '^BAD' /tmp/out; tail -6 /tmp/out; } | sed 's/^/        /'; bad=$((bad + 1)); fi; }
# no WHAT TEXT COMMAND...: it must be refused, and for that reason
no() { if "${@:3}" >/tmp/out 2>&1; then echo "BAD   $1 (was accepted)"; bad=$((bad + 1)); elif grep -q -- "$2" /tmp/out; then echo "ok    $1: $(grep -- "$2" /tmp/out | tail -1 | cut -c1-170)"; else echo "BAD   $1, but not because of '$2'"; tail -25 /tmp/out; bad=$((bad + 1)); fi; }
latest() { echo "$1" >/var/tmp/latest; }
piped() { bash -s -- "$@" </www/deploy.sh; }
tool() { "$D/deploy.sh" "$@"; }
staged() { "$D-staging/deploy.sh" "$@"; }
pid() { systemctl show cholla -p MainPID --value; }
version() { sed -n 's/^version=//p' "$1/release"; }
ask() { curl -s -o /dev/null -m 10 -w '%{http_code}' -H "Authorization: Bearer $(cat "${2:-/var/tmp/keys}/agents.key")" -H 'Content-Type: application/json' -d "{\"model\":\"$1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" $P/olla/proxy/v1/chat/completions; }
answers() { [[ $(ask "$1") == 200 ]]; }
# runs VERSION: it is live, it is what runs, and a host answers through it
runs() { [[ $(version $D) == "$1" && /proc/$(pid)/exe -ef $D/cholla ]] && systemctl is-active -q cholla && answers small-chat || { version $D; readlink "/proc/$(pid)/exe"; ask small-chat; journalctl -u cholla -n 5 --no-pager -o cat; false; }; }
only_three() { local all; all=$(cd /opt && ls -d cholla* | grep -vxE 'cholla|cholla-old|cholla-staging'); [[ -z $all ]] || { echo "$all"; false; }; }
# folders STAGING LIVE OLD, each a version or -
folders() {
  local f got=
  for f in $D-staging $D $D-old; do got+="$([[ -d $f ]] && version "$f" || echo -) "; done
  [[ $got == "$* " ]] && only_three || { echo "staging, live, old: $got"; false; }
}
ready() { tool stage "$1" --replace && tool test; } # a version that only has to be activated
mode() { [[ $(stat -c '%a %U %G' "$1") == "$2" ]] || { stat -c '%a %U %G' "$1"; return 1; }; }
own_settings() {
  cp /www/cholla.yaml /www/ranking.yaml /www/trial.yaml $D-staging/settings/
  cp /var/tmp/keys/* $D-staging/keys/
}
bring_up() { latest 1.0.0; piped stage && own_settings && staged test && staged activate; }
# gap COMMAND...: a new connection every 20 ms while it runs. How many are refused, and the longest wait
gap() {
  python3 - "$@" <<'PY'
import subprocess, sys, threading, time, urllib.request
p = subprocess.Popen(sys.argv[1:], stdout=open("/tmp/gap", "w"), stderr=subprocess.STDOUT); asked = []; lost = []; waits = []
def ask():
    t = time.time()
    try: urllib.request.urlopen("http://127.0.0.1:40114/internal/health", timeout=40).read(); waits.append(time.time() - t)
    except OSError as e: lost.append(e)
while p.poll() is None:
    x = threading.Thread(target=ask); x.start(); asked.append(x); time.sleep(0.02)
for x in asked: x.join()
open("/tmp/lost", "w").write(str(len(lost)))
print(f"      {' '.join(sys.argv[1:])[-40:]}: exit {p.returncode}, {len(asked)} requests, {len(lost)} lost, longest wait {max(waits, default=0):.1f} s {lost[:1] or ''}")
PY
}
none_lost() { [[ $(cat /tmp/lost) == 0 ]]; }
# until_paused STEP COMMAND...: starts it and returns when it stands at that step
until_paused() {
  rm -f /run/cholla-deploy.paused /run/cholla-deploy.pause-*
  touch "/run/cholla-deploy.pause-$1"
  "${@:2}" >/tmp/paused.out 2>&1 &
  for _ in $(seq 300); do [[ ! -e /run/cholla-deploy.paused ]] || return 0; sleep 0.1; done
  cat /tmp/paused.out
  return 1
}
go_on() { rm -f /run/cholla-deploy.pause-*; wait; }

part_setup() {
  useradd -m alice
  mkdir -p /var/tmp/keys
  for k in agents viewer; do echo "$k-key-of-the-test-0000000000000000" >/var/tmp/keys/$k.key; done
  echo "peer-key-of-the-test-000000000000" >/var/tmp/keys/peer.token
  latest 1.0.0
  make_unit() { printf '[Service]\nWorkingDirectory=%s\nRuntimeDirectory=%s\nExecStart=%s\n[Install]\nWantedBy=multi-user.target\n' "$3" "$1" "$2" >/etc/systemd/system/$1.service; }
  make_unit releases "/usr/bin/python3 /www/serve.py" /
  make_unit host-1 "/www/ollamock --addr 127.0.0.1:19001 --name host-1 --models small-chat --saguaro 2" /
  make_unit host-2 "/www/ollamock --addr 127.0.0.1:19002 --name host-2 --models large-chat --saguaro 2" /
  mkdir -p /srv/peer
  tar -xzf /www/releases/download/cholla-v1.0.0/*.tar.gz -C /srv/peer --strip-components=1
  make_unit peer "/www/peer -c /www/peer.yaml" /srv/peer
  systemctl daemon-reload
  systemctl enable --now --quiet releases host-1 host-2 peer
  sleep 2
}

part_release() { # 8: only what was released
  no "a build from a work folder" "what is" piped stage /www/peer
  no "a version of another form" "is not X.Y.Z" piped stage 1.0.1-dirty
  no "a commit after a release" "is not X.Y.Z" piped stage "1.0.1+5.gabc"
  no "one that does not exist" "cannot download" piped stage 9.9.9
  no "a wrong checksum" "not the published one" piped stage 1.0.5
  ok "nothing is left of these" folders - - -
  no "nothing can be activated" "nothing complete" bash /www/deploy.sh activate
  no "releases from elsewhere" "only for tests" env CHOLLA_TEST_RELEASES=http://192.0.2.1:8000 bash /www/deploy.sh stage
  no "a folder in a home" "not a place for a service" piped stage --dir /home/alice/cholla
  latest 1.0.0
  ok "the latest full release" piped stage; ok "is 1.0.0" folders 1.0.0 - -
  ok "--pre takes the newest" piped stage --pre --replace; ok "is 1.0.7" folders 1.0.7 - -
  ok "a beta by name" piped stage cholla-v1.0.1-beta.10 --replace
  ok "status names kind and commit" bash -c "bash /www/deploy.sh status >/tmp/st; grep commit /tmp/st | tail -1 >&2; grep -qF '1.0.1-beta.10  beta, more is to come  commit abcdef01' /tmp/st"
  no "staging is not thrown away silently" "holds 1.0.1-beta.10 already" piped stage
  ok "in the right order" bash -c "printf '1.0.1\n1.0.1-rc.1\n1.0.1-beta.10\n1.0.1-beta.2\n' | tr - '~' | sort -V | tr '~' - | xargs | grep -x '1.0.1-beta.2 1.0.1-beta.10 1.0.1-rc.1 1.0.1'"
  ok "1.0.0 goes live" bash -c "$(declare -f); D=$D; rm -r $D-staging; bring_up"; ok "it runs" runs 1.0.0
  ok "another program in staging" bash -c "$D/deploy.sh stage 1.0.1 && cp /www/peer $D-staging/cholla"
  no "is not tested" "not the one that was released" tool test
  ok "a tested one" ready 1.0.1
  sed -i 's/^from=.*/from=http:\/\/192.0.2.1/' $D-staging/release
  no "another origin than the tested" "changed after its test" tool activate
  ok "1.0.0 still runs" runs 1.0.0
}

part_untested() { # 1, 2, 7
  ok "1.0.0 goes live" bring_up; ok "it runs" runs 1.0.0
  ok "stage" tool stage 1.0.1
  no "without a test" "has not been tested" tool activate
  ok "alice edits the staged settings without sudo" runuser -u alice -- sh -c "echo '# mine' >>$D-staging/settings/cholla.yaml"
  no "alice cannot read the keys" "Permission denied" runuser -u alice -- cat $D-staging/keys/agents.key
  ok "test" tool test
  cp -a $D-staging/tested /var/tmp/tested
  ok "a change after the test" runuser -u alice -- sh -c "echo '# more' >>$D-staging/settings/ranking.yaml"
  no "a changed ranking" "changed after its test" tool activate
  ok "test again" tool test
  touch $D-staging/settings/empty
  no "a new file" "changed after its test" tool activate
  rm $D-staging/settings/empty
  ln -s /etc/passwd $D-staging/settings/link
  no "a link" "neither a file nor a folder" tool activate
  rm $D-staging/settings/link
  cp $D-staging/tested /var/tmp/good
  awk '{ $3 -= 5 * 3600; print }' /var/tmp/good >$D-staging/tested
  no "an old test" "hours old" tool activate
  awk '{ $2 = "another"; print }' /var/tmp/good >$D-staging/tested
  no "a test of another machine" "another machine" tool activate
  cp /var/tmp/good $D-staging/tested
  no "there is no --force" "what is '--force'" tool activate --force
  ok "1.0.0 still runs" runs 1.0.0; ok "the folders" folders 1.0.1 1.0.0 -

  echo "- the live folder"
  ok "belongs to root" mode $D/settings "2750 root cholla"
  ok "the keys are for the service only" mode $D/keys/agents.key "640 root cholla"
  no "alice cannot edit it" "Permission denied" runuser -u alice -- sh -c "echo x >>$D/settings/cholla.yaml"
  no "nor can the service's user" "Permission denied" runuser -u cholla -- sh -c "echo x >>$D/settings/cholla.yaml"
  no "nor the service itself" "ead-only" nsenter -t "$(pid)" -m -- touch $D/settings/x
  echo "# by hand" >>$D/settings/cholla.yaml
  ok "status shows a hand edit" bash -c "$D/deploy.sh status | grep 'CHANGED BY HAND'"
  no "a hand edit would be lost" "would be lost" tool activate
  ok "stage takes it along" bash -c "$D/deploy.sh stage 1.0.1 --replace | grep NOTE"
  ok "test" tool test; ok "activate" tool activate
  ok "1.0.1 runs" runs 1.0.1; ok "with the hand edit" grep -q '^# by hand' $D/settings/cholla.yaml
  ok "the folders" folders - 1.0.1 1.0.0
  ok "status finds no hand edit any more" bash -c "! $D/deploy.sh status | grep '^$D .*CHANGED'"

  echo "- settings that are wrong"
  ok "a change of settings only" tool stage --settings; ok "is the same program" folders 1.0.1 1.0.1 1.0.0
  echo "nonsense: [" >>$D-staging/settings/cholla.yaml
  no "settings that do not validate" "does not accept its settings" tool test
  ok "again" tool stage --settings --replace
  sed -i "s|keys/agents.key|$D/keys/agents.key|" $D-staging/settings/cholla.yaml
  no "a path into the live release" "have to be relative" tool test
  ok "again" tool stage --settings --replace
  sed -i "s|19001|19009|" $D-staging/settings/cholla.yaml
  no "a host that is not there" "has not passed" tool test
  ok "again" tool stage --settings --replace
  sed -i "s|shutdown_timeout: 2s|shutdown_timeout: 20s|" $D-staging/settings/cholla.yaml
  no "one that is slow to stop" "has not passed" tool test
  grep -E '^BAD' /tmp/out
  ok "1.0.1 still runs" runs 1.0.1
}

part_wayback() { # 2, 3, 4, 6
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1
  rm $D-staging/release
  no "incomplete" "nothing complete" tool activate
  ok "again" ready 1.0.1
  cp -a $D/cholla /var/tmp/cholla.keep; echo x >>$D/LICENSE
  no "no way back, the live release is damaged" "no way back" tool activate
  cp -a /www/releases/../deploy.sh /dev/null; tar -xzf /www/releases/download/cholla-v1.0.0/*.tar.gz -C $D --strip-components=1 --no-same-owner --wildcards '*/LICENSE'
  mv $D-staging /var/tmp/aside; mkdir $D-staging; mount -t tmpfs none $D-staging; cp -a /var/tmp/aside/. $D-staging/
  no "another disk" "on another disk" tool activate
  umount $D-staging; rmdir $D-staging; mv /var/tmp/aside $D-staging
  mv $D-staging /var/tmp/aside; ln -s /var/tmp/aside $D-staging
  no "a link" "is a link" tool activate
  rm $D-staging; mv /var/tmp/aside $D-staging
  ok "1.0.0 still runs" runs 1.0.0

  echo "- two at once"
  ok "one stands in the middle" until_paused 1 tool activate
  no "a second activate" "another run" tool activate
  no "a revert meanwhile" "another run" tool revert
  no "a stage meanwhile" "another run" tool stage --replace
  ok "status still works" tool status
  go_on
  ok "the first one went through" runs 1.0.1; ok "the folders" folders - 1.0.1 1.0.0

  echo "- no gap"
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1
  gap $D/deploy.sh activate; ok "activated" runs 1.0.1-rc.1; ok "no request lost" none_lost
  gap $D/deploy.sh revert; ok "reverted" runs 1.0.1; ok "no request lost" none_lost
  ok "the folders" folders 1.0.1-rc.1 1.0.1 -
  no "there is no second revert" "to go back to" tool revert
  no "the one reverted needs a new test" "has not been tested" tool activate
  ok "test" tool test; ok "and it can go live again" tool activate; ok "it runs" runs 1.0.1-rc.1

  echo "- a revert while something is being prepared"
  ok "a draft" tool stage 1.0.0; echo "# draft" >>$D-staging/settings/cholla.yaml
  ok "revert" tool revert; ok "1.0.1 runs" runs 1.0.1
  ok "the folders" folders 1.0.1-rc.1 1.0.1 -
  ok "the draft is not lost" grep -q '^# draft' $D-staging/replaced/settings/cholla.yaml
  ok "status shows it" bash -c "$D/deploy.sh status | grep 'In replaced/: 1.0.0'"
  ok "test" tool test; ok "activate" tool activate
  ok "it is not carried along" test ! -e $D/replaced -a ! -e $D-old/replaced
  ok "the log" cat /var/log/cholla-deploy.log; tail -4 /tmp/out | sed 's/^/      /'

  echo "- staying down"
  for v in 1.0.2 1.0.3 1.0.4 1.0.6; do
    ok "$v passes its test" ready $v
    gap $D/deploy.sh activate; tail -1 /tmp/gap | sed 's/^/      /'
    ok "$v does not work, 1.0.1-rc.1 is back" runs 1.0.1-rc.1
    # One that dies takes the requests with it that it had begun. Nothing outside can prevent that.
    [[ $v == 1.0.4 ]] || ok "no request lost" none_lost
    ok "the failed one is in staging" folders $v 1.0.1-rc.1 -
  done
  ok "1.0.1 is ready" ready 1.0.1
  # Without anybody connected: the one who called it is killed right away.
  setsid $D/deploy.sh activate >/dev/null 2>&1 & sleep 0.7; kill -9 -- -$! 2>/dev/null || kill -9 $!
  sleep 2; settled; ok "it goes on without the caller" runs 1.0.1
  ok "1.0.7 is ready" ready 1.0.7; ok "it goes live" tool activate
  ok "1.0.1 is ready" ready 1.0.1
  gap $D/deploy.sh activate; ok "one that does not stop is killed" runs 1.0.1; ok "no request lost" none_lost
}

part_peers() { # 3
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1
  touch /run/peer/changing
  no "the linked gateway is being changed" "being changed itself" tool activate
  rm /run/peer/changing
  ok "it knows when this one is" until_paused 3 tool activate
  ok "this one says so" bash -c "curl -s -H 'Authorization: Bearer $(cat /var/tmp/keys/agents.key)' $P/olla/fleet | grep '\"changing\":true'"
  go_on
  ok "1.0.1 runs" runs 1.0.1
  ok "and not any more" bash -c "! curl -s -H 'Authorization: Bearer $(cat /var/tmp/keys/agents.key)' $P/olla/fleet | grep '\"changing\":true'"
  ok "1.0.0 is ready" ready 1.0.0
  systemctl stop peer
  no "the linked gateway is down" "is not well" tool activate
  ok "a revert does not ask for it" tool revert; ok "1.0.0 runs" runs 1.0.0
}

part_live() { # the running one reads its own files between the renames and the restart
  ok "1.0.0 goes live" bring_up; ok "old-name is an alias" answers old-name
  ok "other settings" tool stage --settings
  sed -i 's/old-name/new-name/' $D-staging/settings/ranking.yaml
  echo "another-key-of-the-test-00000000000000" >$D-staging/keys/agents.key
  ok "test" tool test
  before=$(pid)
  ok "renamed, not restarted" until_paused 3 tool activate
  sleep 8 # longer than it takes to notice a changed file
  ok "still the same process" test "$before" = "$(pid)"
  ok "it keeps its ranking" answers old-name
  ok "and not the new one" test "$(ask new-name)" != 200
  ok "it keeps its keys" test "$(ask small-chat)" = 200
  ok "and does not take the new ones" test "$(ask small-chat $D/keys)" = 401
  go_on
  ok "after the restart the new ones count" test "$(ask new-name $D/keys)$(ask new-name)" = 200401
  ok "revert" tool revert; ok "settings and keys are back too" answers old-name
  ok "the history survives" test -n "$(ls /var/lib/cholla/cholla-history)"
}

everything_live() {
  (
    cd /
    find var/lib/cholla srv/hist tmp/live.hold run/cholla -type d -exec stat -c '%n %Y %U' {} +
    find var/lib/cholla srv/hist tmp/live.hold run/cholla -type f -exec stat -c '%n %Y %U' {} + -exec sha256sum {} +
  ) | sort
}
part_apart() { # the staged one cannot touch anything of the live one
  ok "1.0.0 goes live" bring_up
  systemctl stop cholla # so that only the staged one could write
  mkdir -p /srv/hist
  echo '{"remembered":1}' | tee /srv/hist/hosts-v1.json >/var/lib/cholla/cholla-history/hosts-v1.json
  echo hold >/tmp/live.hold; echo hold >/run/cholla/cards.hold
  chown -R cholla /srv/hist /var/lib/cholla /tmp/live.hold /run/cholla/cards.hold
  everything_live >/var/tmp/before
  for folder in /var/lib/cholla/cholla-history /srv/hist; do
    ok "stage" tool stage 1.0.1 --replace
    sed -i '/^history_folder/d' $D-staging/settings/cholla.yaml
    echo "history_folder: $folder" >>$D-staging/settings/cholla.yaml
    printf '[Service]\nReadWritePaths=/srv/hist /tmp\n' >$D-staging/settings/service.conf
    tool test >/tmp/test.out 2>&1 &
    for _ in $(seq 200); do s=$(systemctl show cholla-staging -p MainPID --value); [[ $s != 0 && /proc/$s/exe -ef $D-staging/cholla ]] && break; sleep 0.05; done
    in_staged() { nsenter -t "$s" -m -- "$@"; }
    no "the staged one sees none of the history in $folder" "No such file" in_staged ls $folder/hosts-v1.json
    no "it cannot remove a hold file" "ead-only" in_staged rm /tmp/live.hold
    no "nor one beside the live one" "ead-only" in_staged rm /run/cholla/cards.hold
    no "nor change the live release" "ead-only" in_staged touch $D/settings/cholla.yaml
    ok "it can write its own history" in_staged touch $folder/x
    wait
    ok "the test passes" grep "has passed" /tmp/test.out
    grep ^BAD /tmp/test.out
    everything_live >/var/tmp/after
    ok "the live files are byte for byte unchanged" diff /var/tmp/before /var/tmp/after
  done
}

kill_tool() { systemctl kill -s KILL --kill-whom=main cholla-deploy 2>/dev/null || systemctl kill -s KILL --kill-who=main cholla-deploy; rm -f /run/cholla-deploy.pause-*; }
settled() { for _ in $(seq 150); do flock -n /run/lock/cholla-deploy.lock true && ! systemctl is-active -q cholla-deploy && [[ $(systemctl is-active cholla-deploy) != activating ]] && return; sleep 0.3; done; return 1; }
part_kills() { # 5: the tool is killed
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1; ok "activate" tool activate
  for step in 1 2 3 4; do
    ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1
    ok "activate stands at $step" until_paused $step tool activate
    kill_tool; wait
    ok "it ends by itself" settled
    if ((step < 3)); then ok "1.0.1 is live" runs 1.0.1; else ok "1.0.1-rc.1 is live" runs 1.0.1-rc.1; fi
    ok "only the three folders" only_three
    ok "nothing is left open" bash -c "! ls $D*/activating /run/cholla/changing 2>/dev/null"
    ok "no hand edit is seen" bash -c "! $D/deploy.sh status | grep CHANGED"; ok "status" tool status; grep -E "^/opt" /tmp/out | sed 's/^/      /'
    ((step < 3)) || ok "back to 1.0.1" tool revert
  done
  for step in 5 6 7 8; do
    ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1; ok "activate" tool activate
    ok "a draft" tool stage 1.0.0
    ok "revert stands at $step" until_paused $step tool revert
    kill_tool; wait
    ok "it ends by itself" settled
    if ((step == 5)); then ok "1.0.1-rc.1 is live" runs 1.0.1-rc.1; else ok "1.0.1 is live" runs 1.0.1; fi
    ok "only the three folders" only_three
    ok "the draft is there" test -n "$(ls -d $D-staging/replaced 2>/dev/null)$([[ $(version $D-staging) != 1.0.0 ]] || echo staging)"
    ((step != 5)) || ok "the revert again" tool revert
  done
}

part_power-before() {
  case $1 in
    a1) bring_up >/dev/null 2>&1 && ready 1.0.1 >/dev/null 2>&1 && tool activate >/dev/null 2>&1 ;;
  esac
  ok "before $1: 1.0.1 is live" runs 1.0.1
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1
  if [[ $1 == r* ]]; then ok "it goes live" tool activate; ok "a draft" tool stage 1.0.0; ok "the revert stands" until_paused "${1#r}" tool revert
  else ok "the activation stands" until_paused "${1#a}" tool activate; fi
  sync
}
part_power-after() {
  for _ in $(seq 100); do answers small-chat && break; sleep 0.2; done
  # Nobody has called the tool yet.
  if [[ $1 == r5 ]]; then ok "after $1: 1.0.1-rc.1 runs by itself" runs 1.0.1-rc.1; else ok "after $1: 1.0.1 runs by itself" runs 1.0.1; fi
  ok "only the three folders" only_three
  ok "the next call tidies up" tool stage 1.0.1-beta.2 --replace
  ok "nothing is left open" bash -c "! ls $D*/activating $D/replaced 2>/dev/null"
  [[ $1 != r5 ]] || { ok "the revert again" tool revert; }
  ok "1.0.1 runs" runs 1.0.1
}

part_boot() { # 5: only the old one is there
  ok "1.0.0 goes live" bring_up
  systemctl stop cholla; mv $D $D-old
  ok "the service starts" systemctl start cholla; sleep 2
  ok "from the old one" runs 1.0.0; ok "the folders" folders - 1.0.0 -
  kill -9 "$(pid)"; sleep 4; ok "a crash is no reason to change anything" folders - 1.0.0 -
}

part_takeover() {
  mkdir -p /opt/cholla/b $D/keys /srv/old; cp -R /srv/peer/. /srv/old/; cp /www/cholla.yaml /www/ranking.yaml /srv/old/; cp /var/tmp/keys/* /srv/old/keys/ 2>/dev/null || { mkdir /srv/old/keys; cp /var/tmp/keys/* /srv/old/keys/; }
  echo old >$D/b/program
  for n in cholla cholla-house; do
    p=40114; [[ $n == cholla ]] || p=40116
    printf '[Service]\nUser=alice\nWorkingDirectory=/srv/old\nEnvironment=OLLA_SERVER_PORT=%s\nExecStart=/srv/old/cholla -c /srv/old/cholla.yaml\n[Install]\nWantedBy=multi-user.target\n' $p >/etc/systemd/system/$n.service
  done
  mkdir /etc/systemd/system/cholla.service.d; printf '[Service]\nEnvironment=OLLA_FILE_OUTPUT=false\n' >/etc/systemd/system/cholla.service.d/mine.conf
  chown -R alice /srv/old; systemctl daemon-reload; systemctl enable --now --quiet cholla cholla-house; sleep 2
  find /etc/systemd/system -name 'cholla*' -type f -exec sha256sum {} + >/var/tmp/units
  old_runs() { systemctl is-active -q cholla cholla-house && systemctl is-enabled -q cholla cholla-house && curl -fs $P/internal/health && curl -fs 127.0.0.1:40116/internal/health && sha256sum -c --quiet /var/tmp/units && [[ $(cat $D/b/program) == old ]]; }
  ok "the old services run" old_runs
  ok "stage beside them" piped stage 1.0.2; own_settings
  ok "test against the old one" staged test --live $P
  no "not without being told" "not from this tool" staged activate
  no "one that does not work" "did not work" staged activate --live $P --take-over cholla cholla-house; tail -1 /tmp/out | sed 's/^/      /'
  sleep 1; ok "the old services are back" old_runs; ok "nothing of it is left in the live folder" test ! -e $D/before-cholla
  ok "stage" bash -c "bash /www/deploy.sh stage 1.0.1 --replace"; own_settings; ok "test" staged test --live $P
  ok "stands in the middle" until_paused 2 staged activate --live $P --take-over cholla cholla-house
  kill_tool; wait; ok "killed, it ends by itself" settled; sleep 1; ok "the old services run on" old_runs
  ok "test" staged test --live $P
  gap $D-staging/deploy.sh activate --live $P --take-over cholla cholla-house
  ok "1.0.1 runs" runs 1.0.1; ok "the other service is gone" bash -c "! systemctl is-active -q cholla-house && [ ! -e /etc/systemd/system/cholla-house.service ] && [ ! -e /etc/systemd/system/cholla.service.d ]"
  ok "status shows them" bash -c "$D/deploy.sh status | grep 'before-cholla/: the services from before, cholla cholla-house'"
  gap $D/deploy.sh revert; sleep 1; ok "revert: the old services are back" old_runs
  ok "only the three folders" only_three
  ok "test" staged test --live $P; ok "and over again" staged activate --take-over cholla cholla-house; ok "1.0.1 runs" runs 1.0.1
  ok "the next one" ready 1.0.1-rc.1; ok "activate" tool activate
  ok "carries nothing of them along" test ! -e $D/before-cholla -a ! -e $D-old/before-cholla -a ! -e $D-old/b
}

part_first() {
  latest 1.0.0
  ok "one command on a new machine" piped install
  ok "it is healthy" curl -fs $P/internal/health
  ok "as its own user" test "$(ps -o user= -p "$(pid)")" = cholla
  ok "the folders" folders - 1.0.0 -
  ok "the command" cholla --version
  ok "the same again changes nothing" bash -c "a=\$(systemctl show cholla -p MainPID); $D/deploy.sh install && [ \"\$a\" = \"\$(systemctl show cholla -p MainPID)\" ]"
  ok "its own settings" tool stage --settings; own_settings
  no "other rights than the live one" "has not passed" tool test
  grep '^BAD' /tmp/out | sed 's/^/      /'
  echo 'accept: ["401, live 200", "401, live 404", "404, live 200", "403, live 200"]' >>$D-staging/settings/trial.yaml
  ok "test" tool test; ok "activate" tool activate; ok "it runs" runs 1.0.0
  latest 1.0.1
  ok "the same command upgrades" tool install; ok "1.0.1 runs" runs 1.0.1
  ok "uninstall" tool uninstall
  ok "settings, keys and history are left" bash -c "ls $D/settings/cholla.yaml $D/keys/agents.key /var/lib/cholla/cholla-history && [ ! -e $D-old ] && ! systemctl is-active -q cholla"
  ok "installed again with them" piped install; ok "1.0.1 runs" runs 1.0.1
}

"part_$1" "${@:2}"
((bad == 0)) || echo "$bad BAD"
exit $((bad > 0))
