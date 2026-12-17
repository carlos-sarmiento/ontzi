#!/bin/bash
# Ontzi guest init, run under tini. Each step depends on the one before it,
# so the order is fixed: cgroup2, threads-max, data disk, docker dir, warm
# disks, dockerd, sshd.
set -euo pipefail

log() { echo "ontzi-guest: $*" >&2; }

# 1. cgroup2 (Kata gives the container no /sys/fs/cgroup mount).
if ! mountpoint -q /sys/fs/cgroup; then
    mount -t cgroup2 -o nsdelegate cgroup2 /sys/fs/cgroup
fi
# Move this init and anything else in the top cgroup into /init and
# delegate every controller, as docker:dind does. Without it the top cgroup
# keeps processes and only cpuset, cpu and pids, so a container with a
# memory or CPU limit fails ("cannot enter cgroupv2 /sys/fs/cgroup/docker
# with domain controllers") and can leave the top cgroup threaded.
# The loop covers processes that appear between the move and the write
# (EBUSY); a write the kernel always rejects fails the boot after 50 tries
# with the cgroup state, instead of hanging until ontzi's boot timeout.
mkdir -p /sys/fs/cgroup/init
tries=0
until {
    xargs -rn1 </sys/fs/cgroup/cgroup.procs >/sys/fs/cgroup/init/cgroup.procs 2>/dev/null || :
    sed -e 's/ / +/g' -e 's/^/+/' </sys/fs/cgroup/cgroup.controllers \
        >/sys/fs/cgroup/cgroup.subtree_control 2>/dev/null
}; do
    tries=$((tries + 1))
    if [ "$tries" -ge 50 ]; then
        log "cannot delegate cgroup controllers: type $(cat /sys/fs/cgroup/cgroup.type)," \
            "controllers '$(cat /sys/fs/cgroup/cgroup.controllers)'," \
            "subtree_control '$(cat /sys/fs/cgroup/cgroup.subtree_control)'," \
            "procs $(tr '\n' ' ' </sys/fs/cgroup/cgroup.procs)"
        exit 1
    fi
    sleep 0.1
done

# 2. threads-max and the conntrack table are sized from the 512 MiB boot
# memory; raise both. At the default 3584 connections a parallel test run
# fills the table and Docker's DNS packets are dropped ("lookup postgres:
# Temporary failure in name resolution"). The guest kernel has
# nf_conntrack built in (no modules).
echo 4194304 > /proc/sys/kernel/threads-max
echo 262144 > /proc/sys/net/netfilter/nf_conntrack_max
echo 65536 > /sys/module/nf_conntrack/parameters/hashsize

# 3. Data disk: /dev/ontzi-data at /data (ext4, made by ontzi).
mkdir -p /data
mount -t ext4 -o noatime /dev/ontzi-data /data
mkdir -p /data/work /data/docker
# /work belongs to the login user, build (uid 2000). A disk last used when
# the login was root (resumed after the switch, or restored from a backup
# of one) holds root-owned checkouts and tool caches, which build cannot
# write: give everything under /work to build once per disk, then mark it.
if [ ! -e /data/.ontzi-work-owner ]; then
    chown -R 2000:2000 /data/work
    touch /data/.ontzi-work-owner
fi
mount --bind /data/work /work

# 4. Docker's state on the data disk.
mount --bind /data/docker /var/lib/docker

# 5. Warm disks (docs/warm-disks.md). ontzi binds the container's disk list
# read-only at /etc/ontzi/disks: one line per disk, guest device and mount
# path, tab separated. They mount after the binds above and before dockerd
# starts, so a disk can legitimately replace /var/lib/docker, and they are
# fatal if they fail: an agent that asked for its cache at a path must not
# get a silently empty directory there.
if [ -s /etc/ontzi/disks ]; then
    while IFS=$'\t' read -r dev mnt; do
        [ -n "$dev" ] && [ -n "$mnt" ] || continue
        if [ ! -b "$dev" ]; then
            log "warm disk $dev for $mnt is not a block device"
            exit 1
        fi
        mkdir -p "$mnt"
        if ! mount -t ext4 -o noatime "$dev" "$mnt"; then
            log "cannot mount warm disk $dev at $mnt"
            exit 1
        fi
        # The disk belongs to the login user, build (uid 2000), as /work
        # does, except where Docker owns the store itself.
        case "$mnt" in
            /var/lib/docker*) : ;;
            *) chown 2000:2000 "$mnt" ;;
        esac
    done < /etc/ontzi/disks
fi

# 6. dockerd (inherits RLIMIT_NOFILE/NPROC from the OCI spec).
mkdir -p /run/docker
dockerd --host unix:///run/docker.sock >/var/log/dockerd.log 2>&1 &
for _ in $(seq 1 120); do
    if docker info >/dev/null 2>&1; then
        break
    fi
    sleep 0.5
done
docker info >/dev/null 2>&1 || { log "dockerd did not start"; tail -50 /var/log/dockerd.log >&2; exit 1; }

# 7. sshd in the foreground; ontzi waits for port 22.
mkdir -p /run/sshd
exec /usr/sbin/sshd -D -e
