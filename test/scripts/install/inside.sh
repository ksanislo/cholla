#!/usr/bin/env bash
# Runs one part inside the container, started by test-install.sh.
set -uo pipefail
bad=0 D=/opt/cholla P=http://127.0.0.1:40114
export CHOLLA_TEST_RELEASES=http://127.0.0.1:8000 SUDO_USER=alice
# What the command before has said is in /tmp/prev for the next one to look at.
ok() { [[ ! -e /tmp/out ]] || mv /tmp/out /tmp/prev; if "${@:2}" >/tmp/out 2>&1; then echo "ok    $1"; else echo "BAD   $1"; { grep '^BAD' /tmp/out; tail -6 /tmp/out; } | sed 's/^/        /'; bad=$((bad + 1)); fi; }
# no WHAT TEXT COMMAND...: it must be refused, and for that reason
no() { [[ ! -e /tmp/out ]] || mv /tmp/out /tmp/prev; if "${@:3}" >/tmp/out 2>&1; then echo "BAD   $1 (was accepted)"; bad=$((bad + 1)); elif grep -q -- "$2" /tmp/out; then echo "ok    $1: $(grep -- "$2" /tmp/out | tail -1 | cut -c1-170)"; else echo "BAD   $1, but not because of '$2'"; tail -25 /tmp/out; bad=$((bad + 1)); fi; }
fails() { ! "$@"; }
latest() { echo "$1" >/var/tmp/latest; }
piped() { bash -s -- "$@" </www/deploy.sh; }
tool() { "$D/deploy.sh" "$@"; }
staged() { "$D-staging/deploy.sh" "$@"; }
pid() { systemctl show cholla -p MainPID --value; }
version() { sed -n 's/^version=//p' "$1/release"; }
ask() { curl -s -o /dev/null -m 10 -w '%{http_code}' -H "Authorization: Bearer $(cat "${2:-/var/tmp/keys}/agents.key")" -H 'Content-Type: application/json' -d "{\"model\":\"$1\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" $P/olla/proxy/v1/chat/completions; }
answers() { [[ $(ask "$1") == 200 ]]; }
# lists NAME [KEYS]: the ranking in force has NAME. An answer shows nothing, as a task "default" takes unknown names too
lists() { curl -sf -m 10 -H "Authorization: Bearer $(cat "${2:-/var/tmp/keys}/agents.key")" $P/olla/proxy/v1/models | grep -q "\"$1\""; }
# runs VERSION: it is live, it is what runs, and a host answers through it
runs() { [[ $(version $D) == "$1" && /proc/$(pid)/exe -ef $D/cholla ]] && systemctl is-active -q cholla && answers small-chat || { version $D; readlink "/proc/$(pid)/exe"; ask small-chat; grep -i ":9CB2 " /proc/net/tcp; journalctl -u cholla -n 5 --no-pager -o cat; false; }; }
# runs_soon VERSION: runs VERSION, asking again for up to 20 s. After a power cut the service may
# be just starting, and a single ask then is no answer.
runs_soon() { for _ in $(seq 100); do runs "$1" && return 0; sleep 0.2; done; return 1; }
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
bring_up() { latest 1.0.0; piped stage && own_settings && staged test --nothing-live && staged activate; }
bring_up_with() { latest 1.0.0; piped stage && own_settings && sed -i "$1" $D-staging/settings/cholla.yaml && staged test --nothing-live && staged activate; }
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
open("/tmp/lost", "w").write(str(len(lost))); open("/tmp/kinds", "w").write("\n".join(map(str, lost)))
print(f"      {' '.join(sys.argv[1:])[-40:]}: exit {p.returncode}, {len(asked)} requests, {len(lost)} lost, longest wait {max(waits, default=0):.1f} s {lost[:1] or ''}")
PY
}
none_lost() { [[ $(cat /tmp/lost) == 0 ]]; }
# One that is killed takes the requests with it that it has accepted and not answered. Nobody is refused.
few_cut_off() { (($(cat /tmp/lost) <= 5)) && ! grep -v 'reset by peer\|closed connection without response' /tmp/kinds; }
# until_paused STEP COMMAND...: starts it and returns when it stands at that step
until_paused() {
  rm -f /run/cholla-deploy.paused /run/cholla-deploy.pause-*
  touch "/run/cholla-deploy.pause-$1"
  "${@:2}" >/tmp/paused.out 2>&1 &
  for _ in $(seq "${patient:-300}"); do [[ ! -e /run/cholla-deploy.paused ]] || return 0; sleep 0.1; done
  cat /tmp/paused.out
  return 1
}
nothing_open() { ok "nothing is left open" bash -c "! ls -d $D*/activating $D*/reverting $D/replaced $D*/older /run/cholla/changing /run/cholla-deploy.changing /var/lib/cholla-deploy /etc/systemd/system/cholla-deploy-boot.service /etc/systemd/system/multi-user.target.wants/cholla-deploy-boot.service 2>/dev/null"; }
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
  for port in 8000 19001 19002 40115; do
    for _ in $(seq 300); do (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null && break; sleep 0.2; done
  done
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
  ok "--pre takes the newest" piped stage --pre --replace; ok "is the newest" folders 1.0.9 - -
  ok "a beta by name" piped stage cholla-v1.0.1-beta.10 --replace
  ok "status names kind and commit" bash -c "bash /www/deploy.sh status >/tmp/st; grep commit /tmp/st | tail -1 >&2; grep -qF '1.0.1-beta.10  beta, more is to come  commit abcdef01' /tmp/st"
  no "staging is not thrown away silently" "holds 1.0.1-beta.10 already" piped stage
  ok "in the right order" bash -c "printf '1.0.1\n1.0.1-rc.1\n1.0.1-beta.10\n1.0.1-beta.2\n' | tr - '~' | sort -V | tr '~' - | xargs | grep -x '1.0.1-beta.2 1.0.1-beta.10 1.0.1-rc.1 1.0.1'"
  ok "1.0.0 goes live" bash -c "$(declare -f); D=$D; rm -r $D-staging; bring_up"; ok "it runs" runs 1.0.0
  ok "another program in staging" bash -c "$D/deploy.sh stage 1.0.1 && cp --remove-destination /www/peer $D-staging/cholla"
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
  awk '{ $4 -= 5 * 3600; print }' /var/tmp/good >$D-staging/tested
  no "an old test" "hours old" tool activate
  awk '{ $2 = "another"; print }' /var/tmp/good >$D-staging/tested
  no "a test of another machine" "another machine" tool activate
  awk '{ $3 = "another"; print }' /var/tmp/good >$D-staging/tested
  no "a test from before a restart of the machine" "started again" tool activate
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
  ok "a change of settings only" tool stage --settings; ok "says what it has" grep "with the live settings\. Edit" /tmp/prev; ok "is the same program" folders 1.0.1 1.0.1 1.0.0
  echo "nonsense: [" >>$D-staging/settings/cholla.yaml
  no "settings that do not validate" "does not accept its settings" tool test
  ok "again" tool stage --settings --replace
  sed -i "s|keys/agents.key|$D/keys/agents.key|" $D-staging/settings/cholla.yaml
  no "a path into the live release" "have to be relative" tool test
  ok "again" tool stage --settings --replace
  echo "# the keys were at $D/keys before, and now they are in keys/ # nothing else" >>$D-staging/settings/cholla.yaml
  ok "a note that names the live folder is no reason to refuse" tool test
  sed -i "s|keys/agents.key|$D/keys/agents.key|" $D-staging/settings/cholla.yaml
  no "the same path as a value is" "have to be relative" tool test
  ok "again" tool stage --settings --replace
  echo "- a [Unit] line in service.conf"
  printf '[Unit]\nOnFailure=host-1.service\n' >$D-staging/settings/service.conf
  no "one that names another service" "cholla.service.d" tool test
  printf '  [Unit]\nOnFailure=host-1.service\n' >$D-staging/settings/service.conf
  no "one under an indented header" "cholla.service.d" tool test
  printf '[Unit]\nDescription=Cholla\n' >$D-staging/settings/service.conf
  ok "a word about what the service is is no reason to refuse" tool test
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
  mv $D-staging /var/tmp/aside; mkdir $D-staging; mount -t tmpfs none $D-staging; cp -a /var/tmp/aside/. $D-staging/
  no "another disk" "on another disk" tool activate
  umount $D-staging; rmdir $D-staging; mv /var/tmp/aside $D-staging
  mv $D-staging /opt/aside; mkdir $D-staging; mount --bind /opt/aside $D-staging
  no "a mount from the same disk" "is mounted at" tool activate
  umount $D-staging; rmdir $D-staging; mv /opt/aside $D-staging
  mv $D /opt/aside; mkdir $D; mount --bind /opt/aside $D
  no "the live one as such a mount" "is mounted at" tool activate
  umount $D; rmdir $D; mv /opt/aside $D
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
    ok "the failed one is in staging" folders $v 1.0.1-rc.1 1.0.1
  done
  ok "1.0.1 is ready" ready 1.0.1
  # Without anybody connected: the one who called it is killed right away.
  setsid $D/deploy.sh activate >/dev/null 2>&1 &
  for _ in $(seq 300); do systemctl is-active -q cholla-deploy && break; sleep 0.1; done; kill -9 -- -$! 2>/dev/null || kill -9 $!
  sleep 2; ok "it ends" settled; ok "it goes on without the caller" runs 1.0.1
  ok "1.0.7 is ready" ready 1.0.7; ok "it goes live" tool activate
  ok "1.0.1 is ready" ready 1.0.1
  gap $D/deploy.sh activate; ok "one that does not stop is killed" runs 1.0.1; ok "only what it had accepted is cut off" few_cut_off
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
  (sleep 4; systemctl start peer) &
  ok "it is back after 4 s" tool activate; ok "1.0.0 runs" runs 1.0.0; wait; systemctl stop peer
  ok "a revert does not ask for it" tool revert; ok "1.0.1 runs" runs 1.0.1
}

part_live() { # the running one reads its own files between the renames and the restart
  ok "1.0.0 goes live" bring_up; ok "old-name is an alias" lists old-name
  ok "other settings" tool stage --settings
  sed -i 's/old-name/new-name/' $D-staging/settings/ranking.yaml
  echo "another-key-of-the-test-00000000000000" >$D-staging/keys/agents.key
  no "what cannot be compared with a new key has to be wanted" "has not passed" tool test; grep '^BAD' /tmp/out | sed 's/^/      /'
  echo 'accept: ["names, places and contexts: cannot be compared", "the rank of agents: cannot be compared"]' >>$D-staging/settings/trial.yaml
  ok "test" tool test
  before=$(pid)
  ok "renamed, not restarted" until_paused 3 tool activate
  sleep 8 # longer than it takes to notice a changed file
  ok "still the same process" test "$before" = "$(pid)"
  ok "it keeps its ranking" lists old-name
  ok "and not the new one" fails lists new-name
  ok "it keeps its keys" test "$(ask small-chat)" = 200
  ok "and does not take the new ones" test "$(ask small-chat $D/keys)" = 401
  go_on
  ok "after the restart the new ones count" test "$(ask new-name $D/keys)$(ask new-name)" = 200401
  ok "also the ranking" lists new-name $D/keys; ok "instead of the old one" fails lists old-name $D/keys
  ok "revert" tool revert; ok "settings and keys are back too" lists old-name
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
    tool test --nothing-live >/tmp/test.out 2>&1 & # it is stopped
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
settled() { for _ in $(seq 400); do flock -n /run/cholla-deploy.lock true && ! systemctl is-active -q cholla-deploy && [[ $(systemctl is-active cholla-deploy) != *activating && ! -e /etc/systemd/system/cholla-deploy-boot.service ]] && return; sleep 0.3; done; return 1; }
part_kills() { # 5: the tool is killed
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1; ok "activate" tool activate
  for step in 1 2 3 4; do
    ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1
    ok "activate stands at $step" until_paused $step tool activate
    kill_tool; wait
    ok "it ends by itself" settled
    if ((step < 3)); then ok "1.0.1 is live" runs 1.0.1; else ok "1.0.1-rc.1 is live" runs 1.0.1-rc.1; fi
    ok "only the three folders" only_three
    nothing_open
    ok "no hand edit is seen" bash -c "! $D/deploy.sh status | grep CHANGED"; ok "status" tool status; grep -E "^/opt" /tmp/out | sed 's/^/      /'
    ((step < 3)) || ok "back to 1.0.1" tool revert
  done
  for step in 5 6 7 8; do
    ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1; ok "activate" tool activate
    ok "a draft" tool stage 1.0.0
    # Who waits for the job asks systemd about it, and this lets time pass after an answer like "activating".
    ((step != 8)) || { printf '#!/bin/sh\n/usr/bin/systemctl "$@"; c=$?\ncase "$*" in "status cholla-deploy" | "is-active cholla-deploy") [ $c = 0 ] || sleep 1.5 ;; esac\nexit $c\n' >/usr/local/bin/systemctl; chmod +x /usr/local/bin/systemctl; }
    ok "revert stands at $step" until_paused $step tool revert; job=$!
    kill_tool
    if ((step == 5)); then ok "the caller hears that it did not happen" fails wait "$job"; else ok "the caller hears that it went well" wait "$job"; fi
    rm -f /usr/local/bin/systemctl; hash -r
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
    w9) { ready 1.0.8 && tool activate && ready 1.0.1 && tool activate; } >/dev/null 2>&1 ;; # the one before will not work
  esac
  if [[ $1 == w* ]]; then touch /var/tmp/breaks; ok "before $1: 1.0.1 is live" runs 1.0.1; ok "the failed revert stands" until_paused "${1#w}" tool revert; sync; return; fi
  ok "before $1: 1.0.1 is live" runs 1.0.1
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1
  if [[ $1 == r* ]]; then ok "it goes live" tool activate; ok "a draft" tool stage 1.0.0; ok "the revert stands" until_paused "${1#r}" tool revert
  else ok "the activation stands" until_paused "${1#a}" tool activate; fi
  sync
}
part_power-after() {
  for _ in $(seq 200); do answers small-chat && break; sleep 0.2; done
  # Nobody has called the tool yet.
  if [[ $1 == r5 ]]; then ok "after $1: 1.0.1-rc.1 runs by itself" runs_soon 1.0.1-rc.1; else ok "after $1: 1.0.1 runs by itself" runs_soon 1.0.1; fi
  ok "only the three folders" only_three
  ok "the machine has put it right" settled # a call meanwhile is told to wait
  if [[ $1 == w* ]]; then nothing_open; ok "proven again by itself" folders - 1.0.1 1.0.8; return; fi
  ok "the next call tidies up" tool stage 1.0.1-beta.2 --replace
  nothing_open
  [[ $1 != r5 ]] || { ok "the revert again" tool revert; }
  ok "1.0.1 runs" runs 1.0.1
}

part_boot() { # 5: only the old one is there
  echo "- and is somebody's own, with a service that runs from it"
  mkdir -p $D-old/data; echo precious >$D-old/data/x; cp /bin/sleep $D-old/worker
  printf '[Service]\nWorkingDirectory=%s/data\nExecStart=%s/worker 1000000\n' $D-old $D-old >/etc/systemd/system/mine.service; systemctl daemon-reload; systemctl start mine
  ok "stage" piped stage; ok "it is where it was" test -e $D-old/data/x -a ! -e $D
  ok "its service starts again" systemctl restart mine; sleep 1; ok "and runs" systemctl is-active mine
  own_settings; ok "test" staged test --nothing-live; no "it is not deleted unseen" "release-old" staged activate
  ok "it is still there" grep precious $D-old/data/x; systemctl stop mine; rm -rf $D-old $D-staging
  echo "- it is a release"
  ok "1.0.0 goes live" bring_up
  systemctl stop cholla; mv $D $D-old
  ok "the service starts" systemctl start cholla; sleep 2
  ok "from the old one" runs 1.0.0; ok "the folders" folders - 1.0.0 -
  kill -9 "$(pid)"; sleep 4; ok "a crash is no reason to change anything" folders - 1.0.0 -
  systemctl stop cholla; mv $D $D-old
  ok "a call finds it too" bash /www/deploy.sh stage 1.0.1; ok "the folders" folders 1.0.1 1.0.0 -; ok "it runs" runs 1.0.0
}

# as_before PID: nobody has restarted the gateway, and it answers
as_before() { [[ $(pid) == "$1" ]] && answers small-chat || { echo "was $1, is $(pid)"; systemctl status cholla -n 5 --no-pager; false; }; }
part_hand() { # somebody replaces files and renames folders by hand, and the gateway runs on
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1; ok "activate" tool activate; was=$(pid)
  echo "- the program is replaced by the same one, as from a backup"
  cp $D/cholla /opt/new; mv /opt/new $D/cholla
  ok "status says so" bash -c "$D/deploy.sh status | grep 'PROGRAM FILE WAS REPLACED'"
  ok "stage" tool stage 1.0.1-rc.1; ok "says that nothing is restarted" grep "nothing is restarted for that" /tmp/prev; ok "nothing was" as_before "$was"
  ok "test" tool test; ok "nothing was restarted" as_before "$was"
  echo "- by one that does not run"
  cp /bin/false /opt/new; mv /opt/new $D/cholla
  ok "release-old" tool release-old; sleep 3; ok "nothing was restarted" as_before "$was"
  ok "stage" tool stage 1.0.2 --replace; ok "nothing was restarted" as_before "$was"
  ok "test finds the live one" tool test; ok "nothing was restarted" as_before "$was"
  no "one that crashes: the way back is there all the same" "1.0.2 did not work, 1.0.1 is live again" tool activate; grep "way back" /tmp/out | sed 's/^/      /'
  ok "1.0.1 runs" runs 1.0.1; ok "its own file is back" bash -c "! $D/deploy.sh status | grep 'NOT THE RELEASED ONE\|REPLACED\|BY HAND'"
  echo "- it is deleted"
  was=$(pid); rm $D/cholla
  ok "stage" tool stage 1.0.1-rc.1 --replace; ok "test" staged test; ok "nothing was restarted" as_before "$was"
  ok "activate" staged activate; ok "it runs" runs 1.0.1-rc.1; was=$(pid); rm $D/cholla
  ok "revert" $D/deploy.sh revert; ok "1.0.1 runs" runs 1.0.1; ok "the other is whole again" test -x $D-staging/cholla
  echo "- the folders are renamed"
  rm -rf $D-staging; was=$(pid); mv $D $D-old; cp -a $D-old $D
  ok "a call" tool release-old; ok "says where it runs" grep "runs from $D-old and not from $D" /tmp/prev; ok "nothing was restarted" as_before "$was"
  kill -STOP "$was"; ok "if it does not answer" tool release-old; ok "the next call puts it right" runs 1.0.1; nothing_open
}

fill() { head -c 4G /dev/zero >/opt/filler 2>/dev/null; df -k --output=avail /opt | tail -1 | xargs echo "      KB free:"; }
part_full() { # a disk without any room
  mount -t tmpfs -o size=700m,mode=755 none /opt
  ok "1.0.0 goes live" bring_up; ok "stage" tool stage 1.0.1
  echo "# an hour of work" >>$D-staging/settings/cholla.yaml; rm $D-staging/cholla; : >$D-staging/cholla; fill
  no "what is staged is not thrown away if the next has no room" "the disk of /opt is full" tool stage 1.0.1-rc.1 --replace
  ok "the edit is still there" grep -q "an hour of work" $D-staging/settings/cholla.yaml
  ok "status still works" tool status; ok "and says so" grep "the disk of /opt is full" /tmp/prev; rm /opt/filler
  echo "- with everything that deploy.sh writes on it"
  for f in var/lib var/log etc/systemd/system; do mkdir -p /opt/.all/$f; cp -a /$f/. /opt/.all/$f/; mount --bind /opt/.all/$f /$f; done
  ok "1.0.1 is ready" ready 1.0.1; was=$(pid); fill
  no "an activation says so first" "is full, or almost" tool activate; ok "nothing was restarted" as_before "$was"; ok "the folders" folders 1.0.1 1.0.0 -; nothing_open
  no "a test says so" "is full, or almost" tool test
  ok "status still works" tool status; ok "and says so" grep "is full, or almost" /tmp/prev
  rm /opt/filler; ok "test" tool test; ok "with room" tool activate; ok "1.0.1 runs" runs 1.0.1
  echo "- it fills up in the middle"
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1; ok "restarted" until_paused 4 tool activate; job=$!; fill; rm -f /run/cholla-deploy.pause-*
  ok "the activation says that it went well" wait "$job"; grep ^cholla: /tmp/paused.out | sed 's/^/      /'; ok "1.0.1-rc.1 runs" runs 1.0.1-rc.1; nothing_open
  rm /opt/filler; fill # what was deleted has made room
  ok "a revert goes on" tool revert; ok "says so" grep "The revert goes on" /tmp/prev; cp /tmp/prev /tmp/out; grep -v "^[^c]" /tmp/out | sed 's/^/      /'; ok "1.0.1 runs" runs 1.0.1; ok "the folders" folders 1.0.1-rc.1 1.0.1 -; nothing_open
  rm /opt/filler; ok "1.0.2 is ready" ready 1.0.2; ok "renamed" until_paused 3 tool activate; job=$!; fill; rm -f /run/cholla-deploy.pause-*
  ok "one that crashes is an error" fails wait "$job"; ok "says so" grep "1.0.2 did not work, 1.0.1 is live again" /tmp/paused.out; ok "1.0.1 runs" runs 1.0.1; nothing_open
  rm /opt/filler
}

part_down() { # a way to a release that works, whatever is broken
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1; ok "activate" tool activate
  echo "- the one before is damaged"
  # A program that has just ended can still be "busy" for some milliseconds, so none is written into.
  cp -a $D-old/cholla /var/tmp/good.cholla; cp -a --remove-destination /var/tmp/good.cholla /var/tmp/bad.cholla; truncate -s 1000000 /var/tmp/bad.cholla
  cp -a --remove-destination /var/tmp/bad.cholla $D-old/cholla; before=$(pid)
  no "a revert looks first" "no way back: its program is damaged" tool revert
  ok "1.0.1 has not even been restarted" test "$before" = "$(pid)"; ok "it runs" runs 1.0.1; ok "the folders" folders - 1.0.1 1.0.0
  ok "another one" ready 1.0.1-rc.1
  no "the damaged one is not deleted unseen" "files of the release were changed" tool activate
  cp -a --remove-destination /var/tmp/good.cholla $D-old/cholla

  echo "- one byte too many in the live one"
  ok "activate" tool activate; rm -rf $D-old; printf x >>$D/LICENSE
  ok "another one" ready 1.0.1
  ok "it can be replaced" tool activate; ok "with a word about it" grep "the live release is damaged" /tmp/prev
  ok "1.0.1 runs" runs 1.0.1
  no "it is no way back" "no way back: its program is damaged" tool revert
  ok "the next one waits for a word" ready 1.0.1-rc.1
  no "about the damaged one" "release-old" tool activate
  code=$(tool release-old | grep -oE '[0-9a-f]{8}$'); ok "release-old $code" tool release-old "$code"; ok "and then it goes" tool activate; ok "it runs" runs 1.0.1-rc.1

  echo "- nothing runs any more"
  ok "1.0.8 is ready" ready 1.0.8; ok "activate" tool activate
  touch /var/tmp/breaks; kill -9 "$(pid)"; sleep 3; echo x >>$D/LICENSE; rm -rf $D-old
  # It ends and is started again all the time. At no moment of that is it a change that was broken off.
  for _ in $(seq 400); do tool release-old 2>&1; done >/tmp/often || true
  ok "a crash is not taken for a broken-off change" bash -c "! grep -m 3 'broken off' /tmp/often"
  ok "stage" tool stage 1.0.1
  no "there is nothing to compare with" "say --nothing-live" tool test
  ok "test" tool test --nothing-live
  systemctl stop peer
  ok "a linked gateway that is down is no obstacle either" tool activate; ok "1.0.1 runs" runs 1.0.1
  systemctl start peer; rm /var/tmp/breaks

  echo "- a revert that fails"
  no_old() { code=$(tool release-old | grep -oE '[0-9a-f]{8}$'); tool release-old "$code"; }
  ok "release-old" no_old; ok "1.0.8 is ready" ready 1.0.8; ok "activate" tool activate; ok "1.0.1 is ready" ready 1.0.1; ok "activate" tool activate
  ok "a draft" tool stage 1.0.0; touch /var/tmp/breaks
  gap $D/deploy.sh revert; ok "says so" grep "1.0.8 did not work, 1.0.1 is live again" /tmp/gap; tail -1 /tmp/gap | sed 's/^/      /'
  ok "1.0.1 runs" runs 1.0.1; ok "the folders are as before" folders 1.0.0 1.0.1 1.0.8; nothing_open; ok "no request lost" none_lost
  for step in 9 10; do
    ok "it stands at $step" until_paused $step tool revert
    kill_tool; wait; ok "killed, it ends by itself" settled
    ok "1.0.1 runs" runs 1.0.1; ok "the folders are as before" folders 1.0.0 1.0.1 1.0.8; nothing_open
  done
  rm /var/tmp/breaks; ok "and when 1.0.8 works again" tool revert; ok "it runs" runs 1.0.8

  echo "- what is staged is kept until the next one is there"
  echo "# an hour of work" >>$D-staging/settings/cholla.yaml
  no "a version that does not exist" "cannot download" tool stage 9.9.9 --replace
  ok "the edit is still there" grep -q "an hour of work" $D-staging/settings/cholla.yaml

  echo "- others on the machine"
  runuser -u alice -- sh -c 'flock -n /run/lock/cholla-deploy.lock sleep 5' & sleep 0.3
  ok "nobody else can hold the lock" tool stage 1.0.1 --replace
  no "nor open it for writing" "Permission denied" runuser -u alice -- sh -c ': >>/run/cholla-deploy.lock'
  no "nor for reading, which is enough to hold it" "Permission denied" runuser -u alice -- sh -c ': </run/cholla-deploy.lock'
  chmod 0644 /run/cholla-deploy.lock # as an earlier version has left it
  runuser -u alice -- sh -c 'exec 9</run/cholla-deploy.lock; flock 9; touch /tmp/holds; exec sleep 300' & for _ in $(seq 50); do [[ ! -e /tmp/holds ]] || break; sleep 0.1; done
  no "who has opened it before is named" "alice keeps /run/cholla-deploy.lock open" tool test
  pkill -u alice -x sleep; ok "after that it works" tool test; ok "and is for root only" mode /run/cholla-deploy.lock "600 root root"
  runuser -u cholla -- mkdir -p /run/cholla/changing/x
  ok "nor be in the way" tool test; ok "activate" tool activate; ok "1.0.1 runs" runs 1.0.1
  ok "the next one" ready 1.0.1-rc.1
  runuser -u cholla -- python3 - <<'PY' &
# The service's user makes the mark itself, all the time: as a file, and as a folder with something in it
import os
m = "/run/cholla/changing"
n = 0
while not os.path.exists("/var/tmp/enough"):
    n += 1
    try:
        if n % 2000 < 1000: os.close(os.open(m, os.O_CREAT | os.O_WRONLY))
        else: os.makedirs(m + "/x", exist_ok=True)
    except OSError: pass
PY
  sleep 0.5; ok "nor while it makes the mark again and again" tool activate; ok "1.0.1-rc.1 runs" runs 1.0.1-rc.1
  ok "and back" tool revert; ok "1.0.1 runs" runs 1.0.1
  touch /var/tmp/enough; wait; rm -rf /run/cholla/changing; nothing_open; rm /var/tmp/enough
  ok "stage" tool stage --settings --replace
  printf '[Service]\nEnvironment="AGENTS=agents-key-of-the-test-0000000000000000" OLLA_MARKER=visible-secret\n' >$D-staging/settings/service.conf
  sed -i 's|key_file: keys/agents.key|key: "${AGENTS}"|' $D-staging/settings/cholla.yaml
  runuser -u alice -- python3 - >/tmp/seen <<'PY' &
import glob, os, time
end = time.time() + 12; seen = set()
while time.time() < end:
    for f in glob.glob("/proc/[0-9]*/cmdline"):
        try: text = open(f, "rb").read()
        except OSError: continue
        if b"visible-secret" in text or b"agents-key-of" in text: seen.add("in the process list: " + text.replace(b"\0", b" ").decode()[:90])
    try: seen.add("journal: " + open("/run/cholla-deploy.logs/live").read()[:20])
    except OSError: pass
print("\n".join(seen))
PY
  ok "a key from service.conf works in the test" tool test; wait
  ok "and nobody else sees it" bash -c "! grep . /tmp/seen"
}

without() { sed -i "$1" $D-staging/settings/"${2:-cholla.yaml}"; }
part_compare() { # a difference that would break clients
  ok "1.0.0 goes live" bring_up
  finds() { no "$1" "has not passed" tool test; ok "  and says: $2" grep -F -- "$2" /tmp/last; }
  tool() { "$D/deploy.sh" "$@" 2>&1 | tee /tmp/last; return "${PIPESTATUS[0]}"; }
  again() { tool stage --settings --replace >/dev/null; rm $D-staging/settings/trial.yaml; }
  again; ok "the same settings" tool test; ok "  compared with" grep "sum   compared with $P" /tmp/last; grep '^sum' /tmp/last | sed 's/^/      /'
  again; without '/name: host-2/d'; without 's/"old-name"/"typo-name"/' ranking.yaml
  finds "a host is missing, and an alias is misspelt" "BAD   the host host-2 is gone"
  ok "  the model" grep "BAD   no model large-chat" /tmp/last; ok "  the alias" grep "BAD   the name old-name is gone" /tmp/last
  again; without 's/name: host-2, \(.*\)19002/name: host-9, \119002/'; without 's/"old-name"/"typo-name"/' ranking.yaml
  finds "a renamed host hides nothing" "BAD   the name old-name is gone"; ok "  it is said that it is only renamed" grep "note  the host host-2 is now called host-9" /tmp/last
  ok "  and not taken for a new one" bash -c "! grep 'the host host-9: it is new' /tmp/last"
  again; without 's/{name: agents,/{name: another,/'
  finds "a client is missing" "BAD   the client agents is gone"
  again; without 's/{name: agents,/{name: agents, keychain: {host-1: {shared: true}},/'
  finds "a client may use less" "BAD   the client agents may not use host-2 any more"
  again; without 's/max_rank: 9/max_rank: 5/'
  finds "the settings lower a rank" "BAD   the rank of agents: a 9 counts as 5, live as 9"
  echo 'accept: ["rank of agents: a 9 counts as 5, live as 9"]' >$D-staging/settings/trial.yaml
  ok "unless that is wanted" tool test
  ok "a new version" tool stage 1.0.9 --replace
  finds "lowers the rank by itself" "BAD   the rank of agents: a 9 counts as 5, live as 9"
  no "and cannot go live" "has not been tested" tool activate
  again; no "--nothing-live is no way around it" "there is a live one at $P" tool test --nothing-live
  ok "1.0.0 still runs" runs 1.0.0
}

loads() { for p in 19001 19002; do curl -s 127.0.0.1:$p/_mock/stats | python3 -c 'import json,sys; s=json.load(sys.stdin)["saguaro"]; print(s["loads"]+s["swaps"], s["model"], end=" ")'; done; }
mock() { curl -sf -o /dev/null -H 'Content-Type: application/json' -d "$2" "127.0.0.1:$1/_mock/saguaro"; }
part_noload() { # a test makes no host load or switch a model
  both='"capacity":true,"installed":{"small-chat":{"slots":2,"context":9000,"load_ms":300},"large-chat":{"slots":2,"context":9000,"load_ms":300}}'
  mock 19001 "{$both}"; mock 19002 "{$both}"; sleep 1
  ok "1.0.0 goes live" bring_up
  ok "stage" tool stage 1.0.1
  sed -i 's/load_balancer: priority}/load_balancer: priority, model_affinity: {load_empty_at_percent: 1}}/' $D-staging/settings/cholla.yaml
  was=$(loads); ok "test" tool test; ok "nothing was loaded: $was" test "$was" = "$(loads)"
  mock 19001 '{"busy":2}'; sleep 3; was=$(loads)
  echo "- host-1 is full, and host-2 could switch to its model"
  tool test >/tmp/full 2>&1; grep '^BAD' /tmp/full | head -4 | sed 's/^/      /'
  ok "nothing was loaded: $was" test "$was" = "$(loads)"
  mock 19001 '{"busy":0}'; mock 19002 '{"unloaded":true}'; sleep 3; was=$(loads)
  ok "stage" tool stage 1.0.1 --replace; rm $D-staging/settings/trial.yaml
  ok "test with an empty host" tool test; ok "it is still empty: $was" test "$was" = "$(loads)"
  echo 'requests: [{client: agents, model: large-chat}]' >$D-staging/settings/trial.yaml
  no "nor does trial.yaml make it load" "has not passed" tool test; ok "it is still empty: $was" test "$was" = "$(loads)"
  rm $D-staging/settings/trial.yaml; ok "test" tool test
  mock 19001 '{"unloaded":true}'; sleep 3; was=$(loads)
  no "no activation while nothing could show that it works" "Load a model first" tool activate
  no "and no test" "has not passed" tool test; ok "it says why" grep "Load a model first" /tmp/prev; ok "nothing was loaded: $was" test "$was" = "$(loads)"
}

# slow SECONDS: for each answer, while everything else is quick as ever
slow() { echo "$1" >/var/tmp/slow; }
slow_hosts() {
  slow 0
  python3 - <<'PY' &
import http.server, threading, time, urllib.request, urllib.error
def serve(port):
    class H(http.server.BaseHTTPRequestHandler):
        def go(self, body=None):
            if body is not None: time.sleep(float(open("/var/tmp/slow").read()))
            headers = {k: v for k, v in self.headers.items() if k.lower() not in ("host", "connection", "accept-encoding")}
            try: a = urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{port}{self.path}", body, headers), timeout=200)
            except urllib.error.HTTPError as e: a = e
            try:
                text = a.read(); self.send_response(a.status)
                for k, v in a.headers.items():
                    if k.lower() not in ("transfer-encoding", "content-length", "connection"): self.send_header(k, v)
                self.send_header("Content-Length", str(len(text))); self.end_headers(); self.wfile.write(text)
            except OSError: pass
        def do_GET(self): self.go()
        def do_POST(self): self.go(self.rfile.read(int(self.headers.get("Content-Length", 0))))
        def log_message(self, *a): pass
    http.server.ThreadingHTTPServer(("127.0.0.1", port + 100), H).serve_forever()
threading.Thread(target=serve, args=(19001,)).start(); serve(19002)
PY
  for p in 19101 19102; do curl -s -o /dev/null --retry 30 --retry-delay 1 --retry-connrefused 127.0.0.1:$p/health; done
}
part_busy() { # the hosts are no reason to go back
  slow_hosts
  ok "1.0.0 goes live" bring_up_with 's/19001/19101/;s/19002/19102/'; ok "1.0.1 is ready" ready 1.0.1
  slow 20
  ok "every answer takes 20 s" tool activate; tail -1 /tmp/out | sed 's/^/      /'
  slow 0; ok "1.0.1 runs" runs 1.0.1
  slow 100
  ok "none comes within the time: a revert" tool revert; ok "says so" grep "no host has answered within 60 seconds" /tmp/prev
  slow 0; ok "1.0.0 runs" runs 1.0.0; ok "the folders" folders 1.0.1 1.0.0 -
}

# hold SECONDS: an outgoing connection that got the gateway's port as its own
hold() {
  python3 -c 'import socket, sys, time
c = socket.socket()
c.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1) # old connections are still there
c.bind(("127.0.0.1", 40114)); c.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 0); c.connect(("127.0.0.1", 19001))
open("/var/tmp/held", "w").close(); time.sleep(float(sys.argv[1]))' "$1" &
  holder=$!
  for _ in $(seq 50); do [[ ! -e /var/tmp/held ]] || break; sleep 0.1; done
  rm /var/tmp/held
}
part_port() { # the kernel has given the port away
  latest 1.0.0
  ok "stage" piped stage; ok "it warns" grep "ip_local_reserved_ports = 5000,5002-5004,40114" /tmp/prev; own_settings
  ok "test" staged test --nothing-live; ok "it warns" grep "ip_local_reserved_ports = 5000,5002-5004,40114" /tmp/prev
  hold 20
  ok "the first start, while it is taken for 20 s" staged activate; sed 's/^/      /' /tmp/out
  ok "says so" grep "port is taken by something else" /tmp/prev
  ok "1.0.0 runs" runs 1.0.0
  ok "status" tool status; ok "it warns" grep "ip_local_reserved_ports = " /tmp/prev
  # An upgrade hands the socket over, so nobody can take it meanwhile.
  ok "1.0.1 is ready" ready 1.0.1; gap $D/deploy.sh activate; ok "1.0.1 runs" runs 1.0.1
  # As after a boot: nothing is handed over.
  systemctl stop cholla; hold 9; systemctl start cholla; sleep 3
  ok "it cannot start yet" bash -c "! curl -fs $P/internal/health"
  sleep 10; ok "it does by itself" runs 1.0.1
  # A version that crashes is still found out after the port has come free.
  ok "1.0.2 is ready" ready 1.0.2; systemctl stop cholla; hold 9
  no "one that crashes, and a taken port before" "is down\|did not work\|does not work" tool activate
  wait "$holder"; systemctl is-active -q cholla || systemctl restart cholla; sleep 4; ok "1.0.1 runs" runs 1.0.1
  # A service that cannot start is started every 2 seconds, and must not take a folder for itself
  # while the tool is between two renames.
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1; systemctl stop cholla; hold 300
  patient=900
  ok "the way back stands between two renames" until_paused 6 tool activate; sleep 6
  patient=
  ok "nobody has put a folder there" test ! -e $D
  kill "$holder"; go_on; ok "it ends" settled; sleep 4
  ok "1.0.1 runs" runs 1.0.1; ok "the folders" folders 1.0.1-rc.1 1.0.1 1.0.0; nothing_open
  # For as long as it takes: it ends, and says whose fault it is not.
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1; systemctl stop cholla; hold 300
  no "taken for good" "does not work now either" tool activate; cat /tmp/out | sed 's/^/      /' | grep -v timestamp
  ok "says so" grep "no fault of this release" /tmp/prev
  kill "$holder"; sleep 4
  ok "then the next call puts it right" tool status; nothing_open; ok "1.0.1 runs" runs 1.0.1
}

part_clock() { # the wall clock may jump
  [[ -e /www/clock.so ]] || { echo "ok    not tried, there is no gcc to build what shifts the clock"; return; }
  ok "1.0.0 goes live" bring_up; ok "1.0.1 is ready" ready 1.0.1
  echo 0 >/var/tmp/clock; echo /www/clock.so >/etc/ld.so.preload
  frozen() { # the new one starts, and is stopped for a while. SECONDS CLOCK
    ok "renamed" until_paused 3 tool activate; old=$(pid); rm -f /run/cholla-deploy.pause-*
    for _ in $(seq 200); do n=$(pid); [[ $n != 0 && $n != "$old" ]] && break; sleep 0.02; done
    kill -STOP "$n"; sleep 2; echo "$2" >/var/tmp/clock; sleep "$1"; kill -CONT "$n" 2>/dev/null; began=$(cut -d. -f1 /proc/uptime)
    wait; echo "      $(grep ^cholla: /tmp/paused.out | tail -1), $(($(cut -d. -f1 /proc/uptime) - began)) s later"; echo 0 >/var/tmp/clock
  }
  frozen 2 7200; ok "two hours ahead: it is not given up" runs 1.0.1
  ok "1.0.1-rc.1 is ready" ready 1.0.1-rc.1
  frozen 30 -3600; ok "an hour back: it is given up in time" runs 1.0.1; ok "in time" grep -q "did not work" /tmp/paused.out
  ok "ready" ready 1.0.1-rc.1; echo 86400 >/var/tmp/clock
  ok "a test does not get old by the clock" tool activate; ok "it runs" runs 1.0.1-rc.1
  rm /etc/ld.so.preload
}

# The state that step leads to, for a cut there. a: an activation, f: its way back, r: a revert
part_powertakeover-before() {
  old_functions # each step is a shell of its own
  [[ $1 != a1 ]] || old_setup
  for _ in $(seq 100); do old_runs >/dev/null 2>&1 && break; sleep 0.2; done
  ok "before $1: the old services run" old_runs
  v=1.0.1; [[ $1 != f* ]] || v=1.0.2
  ok "stage" bash -c "bash /www/deploy.sh stage $v --replace"; own_settings; ok "test finds the old one by itself" staged test
  grep -q "against $P" /tmp/out || echo "BAD   not compared with the old one"
  if [[ $1 == r* ]]; then ok "1.0.1 goes live" staged activate --take-over cholla cholla-house; ok "the revert stands" until_paused "${1#r}" tool revert
  else ok "it stands" until_paused "${1#[af]}" staged activate --take-over cholla cholla-house; fi
  sync
}
part_powertakeover-after() {
  old_functions
  for _ in $(seq 100); do old_runs >/dev/null 2>&1 && break; sleep 0.2; done
  ok "after $1: the old services run by themselves" old_runs
  ok "only the three folders" only_three; ok "the machine has put it right" settled # a call meanwhile is told to wait
  ok "the next call" bash /www/deploy.sh stage 1.0.1 --replace; nothing_open
  ok "they still run" old_runs; ok "nothing of it is left in the live folder" test ! -e $D/before-cholla
}

old_functions() {
  old_runs() { systemctl is-active -q cholla cholla-house && systemctl is-enabled -q cholla cholla-house && curl -fs $P/internal/health && curl -fs 127.0.0.1:40116/internal/health && sha256sum -c --quiet /var/tmp/units && [[ $(cat $D/b/program) == old ]]; }
}
old_setup() {
  mkdir -p /opt/cholla/b $D/keys /srv/old; cp -R /srv/peer/. /srv/old/; cp /www/cholla.yaml /www/ranking.yaml /srv/old/; cp /var/tmp/keys/* /srv/old/keys/ 2>/dev/null || { mkdir /srv/old/keys; cp /var/tmp/keys/* /srv/old/keys/; }
  echo old >$D/b/program
  for n in cholla cholla-house; do
    p=40114; [[ $n == cholla ]] || p=40116
    printf '[Service]\nUser=alice\nWorkingDirectory=/srv/old\nEnvironment=OLLA_SERVER_PORT=%s\nExecStart=/srv/old/cholla -c /srv/old/cholla.yaml\n[Install]\nWantedBy=multi-user.target\n' $p >/etc/systemd/system/$n.service
  done
  mkdir /etc/systemd/system/cholla.service.d; printf '[Service]\nEnvironment=OLLA_FILE_OUTPUT=false\n' >/etc/systemd/system/cholla.service.d/mine.conf
  chown -R alice /srv/old; systemctl daemon-reload; systemctl enable --now --quiet cholla cholla-house; sleep 2
  find /etc/systemd/system -name 'cholla*' -type f -exec sha256sum {} + >/var/tmp/units
  old_functions
}

part_fallback() { # the old service has a stand-in, which would push something else aside
  old_setup
  printf '[Service]\nExecStart=/bin/sleep 1000000\n' >/etc/systemd/system/fake-llm.service
  printf '[Unit]\nConflicts=fake-llm.service\n[Service]\nExecStart=/bin/sleep 1000000\n' >/etc/systemd/system/old-swap.service
  mkdir /etc/systemd/system/cholla-house.service.d
  printf '[Unit]\nOnFailure=old-swap.service\n[Service]\nExecStartPre=/bin/echo WARN the lamp of this machine is broken\nTimeoutStopSec=45\n' >/etc/systemd/system/cholla-house.service.d/mine.conf
  # It must not give up on the slow host and ask the other one, which it does after 30 s otherwise.
  sed -i 's/shutdown_timeout: 2s/shutdown_timeout: 25s/; s/load_balancer: priority}/load_balancer: priority, response_header_timeout: 300s}/' /srv/old/cholla.yaml
  systemctl daemon-reload; systemctl restart cholla cholla-house; systemctl start fake-llm; sleep 3
  ok "the old services run" old_runs
  stands() { systemctl is-active -q fake-llm && ! systemctl is-active -q old-swap || { systemctl status cholla-house old-swap fake-llm -n 4 --no-pager; false; }; }
  hosts() { for p in 19001 19002; do curl -s -o /dev/null -H 'Content-Type: application/json' -d "$1" 127.0.0.1:$p/_mock/behaviour; done; }
  echo "- the log of the service that is compared with"
  ok "stage" piped stage 1.0.1; own_settings
  printf '[Service]\nExecStartPost=/bin/echo WARN the lamp of this machine is broken\n' >$D-staging/settings/service.conf
  ok "a warning that the one behind --live has too is not new" staged test --live http://127.0.0.1:40116
  no "but it is beside another one" "has not passed" staged test --live $P; ok "says so" grep "BAD   new in the log: .*the lamp" /tmp/prev
  rm $D-staging/settings/service.conf; ok "test" staged test --live $P
  echo "- a take-over that has to kill the old one, which has an answer under way"
  hosts '{"mode":"slow","latency_ms":120000}'
  curl -s -o /dev/null -m 130 -H "Authorization: Bearer $(cat /var/tmp/keys/agents.key)" -H 'Content-Type: application/json' -d '{"model":"small-chat","messages":[{"role":"user","content":"hi"}]}' http://127.0.0.1:40116/olla/proxy/v1/chat/completions & long=$!
  sleep 1; hosts '{"mode":"ok"}' # the answer under way stays slow, and the linked gateway has to find its hosts well again
  for _ in $(seq 60); do curl -fs -o /dev/null -H "Authorization: Bearer $(cat /var/tmp/keys/peer.token)" 127.0.0.1:40115/olla/fleet && break; sleep 1; done
  ok "renamed" until_paused 2 staged activate --live $P --take-over cholla cholla-house; job=$!; ok "the answer is still under way" kill -0 $long; rm -f /run/cholla-deploy.pause-*
  ok "the take-over" wait "$job"; grep ^cholla: /tmp/paused.out | sed 's/^/      /'
  ok "it had to be killed" bash -c "journalctl -u cholla-house --no-pager -o cat | grep -i 'status=9\|SIGKILL'"
  ok "1.0.1 runs" runs 1.0.1; ok "the stand-in was not started" stands; ok "nothing of it stays" bash -c "! ls /run/systemd/system/*/zz-cholla-deploy.conf"
  ok "revert" tool revert; sleep 1; ok "the old services are back" old_runs; ok "the stand-in was not started" stands
  ok "a real failure" systemctl kill -s KILL cholla-house; sleep 2; ok "still starts it" systemctl is-active old-swap
}

part_program() { # what answers is a program that is no service
  mkdir -p /srv/old/keys; cp -R /srv/peer/. /srv/old/; cp /www/cholla.yaml /www/ranking.yaml /srv/old/; cp /var/tmp/keys/* /srv/old/keys/; chown -R alice /srv/old
  (cd /srv/old && exec setsid runuser -u alice -- ./cholla -c cholla.yaml >/srv/old/out 2>&1) &
  for _ in $(seq 100); do answers small-chat && break; sleep 0.2; done; ok "the old one answers" answers small-chat; was=$(pgrep -u alice -x cholla)
  ok "stage" piped stage 1.0.1; own_settings; ok "test" staged test; ok "says that there is no log" grep "no log to compare with" /tmp/prev
  no "it is found before anything is set up" "(process $was) listens at $P and is no service" staged activate
  ok "no service is there" test -z "$(systemctl cat cholla 2>/dev/null)" -a ! -e $D; nothing_open; ok "the old one still answers" answers small-chat
  kill "$was"; while kill -0 "$was" 2>/dev/null; do sleep 0.1; done
  ok "once it has ended" staged activate; ok "1.0.1 runs" runs 1.0.1
}

part_takeover() {
  old_setup
  ok "the old services run" old_runs
  ok "stage beside them" piped stage 1.0.2; own_settings
  ok "test against the old one" staged test --live $P
  no "not without being told" "not from this tool" staged activate
  no "nor if only another one is named" "cholla.service that is not from this tool" staged activate --take-over cholla-house
  sed -i 's/40114/40116/' $D-staging/settings/cholla.yaml; ok "on the port of the other one" staged test --live $P
  no "which has to be named too" "of the service cholla-house listens at http://127.0.0.1:40116" staged activate --take-over cholla
  ok "the old services still run" old_runs; sed -i 's/40116/40114/' $D-staging/settings/cholla.yaml; ok "test" staged test --live $P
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
  ok "the next one" ready 1.0.1-rc.1
  no "the old pile is not deleted unseen" "services cholla cholla-house. Look what is in it" tool activate
  ok "release-old shows it" tool release-old; cat /tmp/out | sed 's/^/      /'; code=$(grep -oE '[0-9a-f]{8}$' /tmp/out)
  ok "the folder b is in the list" grep -E ' 1 files .* b$' /tmp/prev
  no "a wrong code" "is not for what is in" tool release-old 00000000
  echo more >$D-old/b/more; no "another file came in meanwhile" "is not for what is in" tool release-old "$code"
  rm $D-old/b/more; ok "with the code" tool release-old "$code"; ok "it is still there" test -e $D-old/b/program
  echo more >$D-old/b/more; no "another file came in after it" "release-old" tool activate; rm $D-old/b/more
  ok "status says so" bash -c "$D/deploy.sh status | grep 'You have allowed'"
  ok "activate" tool activate
  ok "carries nothing of them along" test ! -e $D/before-cholla -a ! -e $D-old/before-cholla -a ! -e $D-old/b
}

part_first() {
  latest 1.0.0
  ok "one command on a new machine" piped install
  ok "it is healthy" curl -fs $P/internal/health
  ok "as its own user" test "$(ps -o user= -p "$(pid)")" = cholla
  ok "the folders" folders - 1.0.0 -
  ok "the command" cholla --version
  ok "no word about a port that is reserved" bash -c "! $D/deploy.sh status | grep ip_local_reserved_ports"
  ok "the same again changes nothing" bash -c "a=\$(systemctl show cholla -p MainPID); $D/deploy.sh install && [ \"\$a\" = \"\$(systemctl show cholla -p MainPID)\" ]"
  ok "its own settings" tool stage --settings; own_settings
  no "other rights than the live one" "has not passed" tool test
  grep '^BAD' /tmp/out | sed 's/^/      /'
  echo 'accept: ["is gone", "no model", "401, live 200", "401, live 404", "404, live 200", "403, live 200"]' >>$D-staging/settings/trial.yaml
  ok "test" tool test; ok "activate" tool activate; ok "it runs" runs 1.0.0
  latest 1.0.1
  ok "the same command upgrades" tool install; ok "1.0.1 runs" runs 1.0.1
  echo mine >$D/notes.txt; ok "uninstall" tool uninstall; ok "what somebody has added is left" test -e $D/notes.txt; rm $D/notes.txt
  ok "settings, keys and history are left" bash -c "ls $D/settings/cholla.yaml $D/keys/agents.key /var/lib/cholla/cholla-history && [ ! -e $D-old ] && ! systemctl is-active -q cholla"
  ok "installed again with them" piped install; ok "1.0.1 runs" runs 1.0.1
  # The note was taken away since, so what would be deleted is not quite what was left there.
  ok "and upgraded" ready 1.0.1-rc.1; no "but not without a word about what was left" "changed by hand" tool activate
  tool release-old >/tmp/shown; ok "which is given" tool release-old "$(grep -oE '[0-9a-f]{8}$' /tmp/shown)"
  ok "activate" tool activate; ok "it runs" runs 1.0.1-rc.1
}

"part_$1" "${@:2}"
((bad == 0)) || echo "$bad BAD"
exit $((bad > 0))
