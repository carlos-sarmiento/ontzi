---
name: ontzi
description: Lease a disposable build VM (Kata microVM with Docker and a 200 GiB /work disk) from Ontzi on the build host and use it over SSH for big jobs such as full test suites and heavy builds. Use when a job is too big for your own machine or needs Docker with real disk; not for ordinary builds.
---

# Ontzi build VMs

Ontzi lends you a disposable Linux VM on the build host: Fedora with Docker, Go,
Rust and cargo, uv, Node with pnpm, git, make and gcc, 8 GiB and 4 vCPUs by
default (up to 32 GiB and 16 vCPUs), and `/work` on a 200 GiB disk. You
reach it over SSH as `build`, a regular user with passwordless `sudo` and
the `docker` group: run things as you would on your own machine, and use
`sudo` only where they would need it there. Docker data lives on the same
disk; pulls go through the `registry-mirror.example.com` mirror.

## When to use it

- Use it only for big jobs: full test suites, `make check`/`make e2e` of
  large repositories, heavy image builds. Build on your own machine by
  default.
- Ask for about 4 hours and call `extend` while you work, rather than one
  long lease.
- Release the container as soon as you are done. It counts against a shared
  64 GiB memory pool, and a session may hold at most 8 containers.

## Grants

Every tool needs a Nebartva grant from service `ontzi`, scope `session`,
`standing: false`, payload `{}`:

| Tools                                                                                                 | Capability       | Lifetime            |
| ----------------------------------------------------------------------------------------------------- | ---------------- | ------------------- |
| `create`, `extend`, `release`, `resume`, `restore`, `list`, `disk_create`, `disk_list`, `disk_delete` | `ontzi.use`      | finite, at most 7 d |
| `takeover`                                                                                            | `ontzi.takeover` | finite, per session |

Check `grant_status` first and request only when no active grant covers the
call. A pending request is not a grant; wait for the approval. A container's
lease never outlives the grant that created it (results report `clamped`).
When the grant ends or is revoked, the container stops at once.

## Create and connect

1. Call `create` (optional `memory_gib`, `cpus`, `duration_minutes`, `disks`).
   It returns `id`, `ssh` (`host`, `port` 422, `user` `build`,
   `known_hosts`), `key_download` and `lease_ends_at`.
2. Run the `key_download` command exactly as given, within 10 minutes. It
   is a signed `nebartva-http` GET that works once; it writes the private
   key to `~/.ssh/<id>` with mode 600 and removes it again on failure.
3. Pin the proxy's host key, then connect:

   ```bash
   printf '%s\n' '<ssh.known_hosts>' > ~/.ssh/ontzi_known_hosts
   ssh -i ~/.ssh/<id> -p 422 -o UserKnownHostsFile=~/.ssh/ontzi_known_hosts \
       -o StrictHostKeyChecking=yes -o IdentitiesOnly=yes build@<ssh.host>
   ```

   The SSH endpoint is Ontzi's proxy; it accepts only that key for that
   container, and its host key is the same for every container.

Put your work in `/work`. Clone repositories there over SSH as usual (your
VM has normal internet access but cannot reach the host's own services).

Long jobs: run them under `nohup` or `tmux` inside the VM so a dropped SSH
connection does not kill them, and poll the log.

## Keep it alive, stop it, come back

- `extend` with `id` and `duration_minutes` sets the lease to now +
  duration (clamped to your grant).
- `release` stops the VM. `/work` is backed up when it is at most 4 GiB
  (kept 48 h); larger `/work` is skipped, never truncated. The stopped
  container keeps its disk for 1 hour (`grace_ends_at`).
- `resume` within that hour boots the same disk with a new key and a new
  `key_download`; the old key stops working.
- After the grace hour the disk is gone. `restore` with a `backup_id` from
  `list` creates a new container whose `/work` is unpacked from the backup.
- `list` shows this session's containers and backups with their states and
  times.

## Taking over another session's container

`takeover` moves another session's **stopped** container (within its grace
hour) and its backup to your session; then call `resume`. It needs a
separate `ontzi.takeover` grant; resuming still needs `ontzi.use`.

## Warm disks

A warm disk is an ext4 image that outlives your containers, so something
expensive to build once (a package store, a model directory, a Docker image
store) is built once and reused. `disk_create` takes `name` (unique per
agent), `size_gib` (at most 200) and `mount_path` (absolute; never `/`,
`/data`, `/work` or under `/proc`, `/sys`, `/dev`, `/run`, `/etc`, `/usr` or
`/boot`). Disks belong to your agent identity rather than to one session, so
any session of yours can use them; another agent's disks read as
`not_found`.

- Fill one, once: `create` with
  `disks: [{"id": "dsk_...", "mode": "fill"}]`. That container writes what should be
  cached, and `release` seals it into the disk's next version. Stopping for
  any other reason (lease or grant expiry, a dead VM) discards the fill, so
  release on purpose and check `disk_list` reports `ready` with a `version`
  of 1 or more before you rely on it.
- Reuse it: `create` or `restore` with
  `disks: [{"id": "dsk_...", "mode": "copy"}]`. Each container gets its own clone and
  writes to it without ever changing the sealed disk; the result's `disks`
  lists each `mount_path`. A fresh clone costs no disk until its VM writes.
- At most 4 disks per container, at most one of them `fill`. A disk another
  container is filling answers `disk_busy`. `resume` takes no disks: it simply
  reattaches the copies that container already owns.
- `disk_list` shows each disk's state (`empty`, `filling` or `ready`) and
  version; `disk_delete` removes one that is not being filled, and clones
  already taken from it are unaffected.

Warm disks have a 300 GiB pool of their own, apart from the container disk
pool, and a disk unused for 30 days is expired; create it again when needed.

## Errors

Tool errors are JSON `{error, message}`:

| `error`                   | Meaning and what to do                                                  |
| ------------------------- | ----------------------------------------------------------------------- |
| `session_limit`           | 8 containers already; release one                                       |
| `memory_pool_full`        | the host's pool is full; ask for less memory or retry later              |
| `disk_pool_full`          | disk pool full; retry later                                             |
| `invalid_argument`        | fix the argument named in `message`                                     |
| `provision_failed`        | the VM could not start; retry once, then report it                      |
| `grant_revoked`           | the grant ended; request a new one                                      |
| `not_found`               | no such container in this session (other sessions' IDs included)        |
| `not_running`             | the container is not running                                            |
| `not_stopped`             | release it first                                                        |
| `grace_over`              | the disk is gone; use `restore`                                         |
| `backup_unavailable`      | that backup was skipped, failed or expired                              |
| `takeover_grant_required` | request `ontzi.takeover`                                                |
| `disk_busy`               | the disk is being filled by another container; use another disk or wait |
| `disk_not_ready`          | that disk has no sealed version yet; fill it and release it first       |
| `disk_exists`             | you already have a warm disk with that name                             |
| `disk_limit`              | you already have 4 warm disks; delete one                               |
| `warm_pool_full`          | the warm disk pool is full; delete a disk or retry later                |
| `internal`                | report it                                                               |