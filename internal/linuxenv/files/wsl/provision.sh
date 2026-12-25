#!/bin/bash
# Finishes a freshly imported distro. The ready file is written last, so an interrupted setup is never used.
set -euo pipefail
lib=/usr/local/lib/agentopo
export DEBIAN_FRONTEND=noninteractive

# The base image has no root certificates, so the first install cannot check the server's.
# Packages are still authenticated: apt verifies the archive's signature either way.
unverified=(-o Acquire::https::Verify-Peer=false -o Acquire::https::Verify-Host=false)
apt-get "${unverified[@]}" update --quiet --error-on=any
apt-get "${unverified[@]}" install --yes --quiet --no-install-recommends ca-certificates
apt-get update --quiet --error-on=any
apt-get install --yes --quiet --no-install-recommends docker.io iproute2 iptables slirp4netns
apt-get clean

"$lib/sentinel" trace-config >/etc/agentopo/trace.json
bash "$lib/start.sh"
bash "$lib/selftest.sh"
cp /etc/agentopo/environment /etc/agentopo/ready
