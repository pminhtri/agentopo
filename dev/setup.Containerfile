# A disposable Linux machine with systemd and Docker, for testing `agentopo setup` on Linux. Never shipped.
# It needs a rootful engine, because gVisor requires the cpuset controller. See TestLiveHost in internal/linuxenv.
FROM docker.io/library/ubuntu:24.04
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates docker.io iptables openssh-client systemd \
 && apt-get clean \
 && systemctl enable docker \
 && mkdir -p /etc/docker \
 && echo '{"log-driver": "local", "runtimes": {"other": {"path": "/usr/bin/runc"}}}' >/etc/docker/daemon.json
STOPSIGNAL SIGRTMIN+3
CMD ["/usr/lib/systemd/systemd"]
