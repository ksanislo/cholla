#!/usr/bin/env bash
# Tries packaging/deploy.sh in throwaway containers with systemd, where every mistake that it must
# make impossible is made on purpose. Each part runs in a fresh container.
#
#   test/scripts/install/test-install.sh [BASE [PART...]]      default: debian:13 and all parts
#
# Needs docker, go and bun. The containers publish no port and are not privileged.
set -euo pipefail
cd "$(dirname "$0")/../../.."
here=test/scripts/install
work=$(mktemp -d "${TMPDIR:-/tmp}/cholla-install.XXXXXX")
names=()
cleanup() { for name in "${names[@]}"; do docker rm -f "$name" >/dev/null; done; rm -rf "$work"; }
trap cleanup EXIT

base=${1:-debian:13}
shift || true
parts=("$@")
((${#parts[@]})) || parts=(release untested compare noload wayback hand full down busy clock port peers live apart kills power boot program fallback takeover powertakeover first)

# Without it the dashboard answers 503, which the trial finds.
[[ -f internal/app/handlers/dashboard/dist/index.html ]] || make build-web >/dev/null
arch=$(go env GOARCH)
mkdir -p "$work/www/releases/download"
printf '{"Replace":{"%s/zz_fault.go":"%s/%s/fault.go"}}' "$PWD" "$work" "src" >"$work/overlay.json"
mkdir "$work/src"
grep -v '^//go:build ignore' $here/fault.go >"$work/src/fault.go"
# pack VERSION [FAULT]: a release as scripts/release-cholla.sh makes it.
pack() {
  local name=cholla-$1-linux-$arch to=$work/www/releases/download/cholla-v$1
  mkdir -p "$work/$name" "$to"
  cp -R packaging/deploy.sh packaging/cholla.service config.yaml config CHANGELOG.md LICENSE readme.md "$work/$name/"
  CGO_ENABLED=0 GOOS=linux go build -overlay "$work/overlay.json" -trimpath \
    -ldflags "-X github.com/thushan/olla/internal/version.Version=$1 -X github.com/thushan/olla/internal/version.Commit=abcdef0123456789 -X main.fault=${2:-}" -o "$work/$name/cholla" .
  tar -C "$work" --owner=0 --group=0 -czf "$to/$name.tar.gz" "$name"
  (cd "$to" && sha256sum -- *.tar.gz >"cholla-$1-checksums.txt")
  rm -r "${work:?}/$name"
}
for release in 1.0.0 1.0.1-beta.2 1.0.1-beta.10 1.0.1-rc.1 1.0.1 1.0.2:crash 1.0.3:hang 1.0.4:die 1.0.5 1.0.6:mute 1.0.7:nostop 1.0.8:later 1.0.9:rank; do
  pack "${release%:*}" "$([[ $release != *:* ]] || echo "${release#*:}")"
done
printf 'x' >>"$work/www/releases/download/cholla-v1.0.5/cholla-1.0.5-linux-$arch.tar.gz"
cp packaging/deploy.sh $here/{inside.sh,serve.py,cholla.yaml,peer.yaml,ranking.yaml,trial.yaml} "$work/www/"
CGO_ENABLED=0 go build -o "$work/www/ollamock" ./test/cmd/ollamock
CGO_ENABLED=0 go build -o "$work/www/peer" .
# For the part that sets the clock of the tool, which a container cannot do in another way.
! command -v gcc >/dev/null || gcc -shared -fPIC -o "$work/www/clock.so" $here/clock.c -ldl

image=cholla-install-test:${base//[:\/]/-}
docker build -q --build-arg "BASE=$base" -t "$image" $here >/dev/null
# Each systemd takes some of the inotify instances that all containers and the machine share
# (fs.inotify.max_user_instances, often 128). Without any left it is "degraded", or ends at once.
wait_up() {
  local state=
  for _ in $(seq 600); do
    state=$(docker exec "$1" systemctl is-system-running 2>/dev/null) || true # "degraded" is an error
    [[ $state != running && $state != degraded ]] || return 0
    sleep 0.2
  done
  echo "the container does not start: ${state:-it has ended}. Too many containers at once?"; exit 1
}
result=0
for part in "${parts[@]}"; do
  name=cholla-install-test-$$-$part
  names+=("$name")
  # The gateway's port lies where the kernel takes ports for outgoing connections, of which there are
  # many here. One of them on it would keep the gateway from starting, which is what "port" is about.
  reserved=(--sysctl net.ipv4.ip_local_reserved_ports=40110-40299)
  [[ $part != port ]] || reserved=(--sysctl net.ipv4.ip_local_reserved_ports=5000,5002-5004)
  docker run -d --name "$name" "${reserved[@]}" --cgroupns=private --tmpfs /run --tmpfs /tmp --cap-add SYS_ADMIN --cap-add SYS_PTRACE \
    --security-opt seccomp=unconfined --security-opt apparmor=unconfined -v "$work/www:/www:ro" "$image" >/dev/null
  wait_up "$name"
  echo "== $base: $part"
  docker exec "$name" bash /www/inside.sh setup || { echo "BAD   setup"; result=1; continue; }
  if [[ $part == power* ]]; then
    # A power cut at each step, which only the outside can play. f is the way back of an
    # activation that has failed.
    steps=(a1 a2 a3 a4 r5 r6 r7 r8 w9 w10)
    [[ $part == power ]] || steps=(a1 a2 a3 a4 f6 f7 f8 r6 r7 r8)
    for step in "${steps[@]}"; do
      docker exec "$name" bash /www/inside.sh "$part-before" "$step" || result=1
      docker kill -s KILL "$name" >/dev/null
      docker start "$name" >/dev/null
      wait_up "$name"
      docker exec "$name" bash /www/inside.sh "$part-after" "$step" || result=1
    done
  else
    docker exec "$name" bash /www/inside.sh "$part" || result=1
  fi
  docker rm -f "$name" >/dev/null
  names=("${names[@]/$name/}")
  names=($(printf '%s\n' "${names[@]}" | grep . || true))
done
echo "result $result"
exit "$result"
