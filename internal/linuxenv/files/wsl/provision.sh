#!/bin/bash
# provision.sh <bytes>: finishes a freshly imported distro, whose engine may use that much disk space.
# The ready file is written last, so an interrupted setup is never used.
set -euo pipefail
lib=/usr/local/lib/agentopo
export DEBIAN_FRONTEND=noninteractive

# The base image has no root certificates, so the first install cannot check the server's.
# Packages are still authenticated: apt verifies the archive's signature either way.
unverified=(-o Acquire::https::Verify-Peer=false -o Acquire::https::Verify-Host=false)
apt-get "${unverified[@]}" update --quiet --error-on=any
apt-get "${unverified[@]}" install --yes --quiet --no-install-recommends ca-certificates
apt-get update --quiet --error-on=any
apt-get install --yes --quiet --no-install-recommends docker.io iproute2 iptables slirp4netns xfsprogs
apt-get clean

# A file system of its own limits everything that sandboxes store, and XFS can also limit each volume.
# The file grows only as far as it is used.
mkdir -p /var/lib/agentopo /var/lib/docker
truncate --size "$1" /var/lib/agentopo/engine.xfs
mkfs.xfs -q /var/lib/agentopo/engine.xfs

"$lib/sentinel" trace-config >/etc/agentopo/trace.json
bash "$lib/start.sh"
bash "$lib/selftest.sh"
cp /etc/agentopo/environment /etc/agentopo/ready
