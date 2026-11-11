#!/bin/bash
# Ontzi guest init, run under tini. Order is fixed by the implementation
# plan: cgroup2, threads-max, data disk, docker dir, dockerd, sshd.
set -euo pipefail

log() { echo "ontzi-guest: $*" >&2; }

# 1. cgroup2 (Kata gives the container no /sys/fs/cgroup mount).
if ! mountpoint -q /sys/fs/cgroup; then
    mount -t cgroup2 -o nsdelegate cgroup2 /sys/fs/cgroup
fi

# 2. threads-max is sized from the 512 MiB boot memory; raise it.
echo 4194304 > /proc/sys/kernel/threads-max

# 3. Data disk: /dev/ontzi-data at /data (ext4, made by ontzi).
mkdir -p /data
mount -t ext4 -o noatime /dev/ontzi-data /data
mkdir -p /data/work /data/docker
mount --bind /data/work /work

# 4. Docker's state on the data disk.
mount --bind /data/docker /var/lib/docker

# 5. dockerd (inherits RLIMIT_NOFILE/NPROC from the OCI spec).
mkdir -p /run/docker
dockerd --host unix:///run/docker.sock >/var/log/dockerd.log 2>&1 &
for _ in $(seq 1 120); do
    if docker info >/dev/null 2>&1; then
        break
    fi
    sleep 0.5
done
docker info >/dev/null 2>&1 || { log "dockerd did not start"; tail -50 /var/log/dockerd.log >&2; exit 1; }

# 6. sshd in the foreground; ontzi waits for port 22.
mkdir -p /run/sshd
exec /usr/sbin/sshd -D -e
