#!/bin/bash
# Starts sentinel and Docker unless both already work. WSL may stop an idle distro, so this runs before every use.
set -euo pipefail
lib=/usr/local/lib/agentopo
run=/run/agentopo
log=/var/log/agentopo
mkdir -p -m 0700 "$run" "$log"

exec 9>"$run/start.lock"
flock 9

# alive <name> <program>: the PID file may be left over from before a restart.
alive() {
  local pid
  pid=$(cat "$run/$1.pid" 2>/dev/null) && [ "$(readlink "/proc/$pid/exe")" = "$(readlink -f "$2")" ]
}

stop() {
  local pid
  if alive "$1" "$2"; then
    pid=$(cat "$run/$1.pid")
    kill "$pid"
    for _ in $(seq 100); do alive "$1" "$2" || return 0; sleep 0.1; done
    kill -9 "$pid"
  fi
}

wait_for() {
  local name=$1
  shift
  for _ in $(seq 300); do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; done
  echo "$name did not start:" >&2
  tail -n 20 "$log/$name.log" >&2
  return 1
}

if ! alive sentinel "$lib/sentinel"; then
  setsid "$lib/sentinel" serve </dev/null >"$log/sentinel.log" 2>&1 9>&- &
  echo $! >"$run/sentinel.pid"
  wait_for sentinel test -S "$run/trace.sock"
fi

if ! alive engine /usr/bin/dockerd || ! alive uplink /usr/bin/slirp4netns || ! docker info >/dev/null 2>&1; then
  stop uplink /usr/bin/slirp4netns
  stop engine /usr/bin/dockerd
  rm -f /run/docker.pid

  # Never start on the distro's own file system, which has no limits.
  mountpoint -q /var/lib/docker || mount -o loop,discard,pquota /var/lib/agentopo/engine.xfs /var/lib/docker

  # Docker silently drops the swap limit unless its own cgroup has the memory controller.
  echo '+cpuset +cpu +io +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
  mkdir -p /sys/fs/cgroup/engine

  # All WSL distros share one network. The engine gets its own, so its bridges and firewall rules
  # stay out of the other distros. slirp4netns gives it a way out for pulling images.
  setsid unshare --net bash -c '
    echo $$ >/sys/fs/cgroup/engine/cgroup.procs
    echo $$ >/run/agentopo/engine.pid
    ip link set lo up
    exec /usr/bin/dockerd' </dev/null >"$log/engine.log" 2>&1 9>&- &
  wait_for engine alive engine /usr/bin/dockerd
  setsid /usr/bin/slirp4netns --configure --mtu=65520 --disable-host-loopback "$(cat "$run/engine.pid")" tap0 \
    </dev/null >"$log/uplink.log" 2>&1 9>&- &
  echo $! >"$run/uplink.pid"
  wait_for engine docker info
fi
