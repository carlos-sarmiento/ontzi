# Ontzi guest image

`ghcr.io/carlos-sarmiento/ontzi-guest:latest`: the root filesystem of every
Ontzi build VM. Built and pushed by CI on
pushes to main that change `guest/` and weekly on Monday. The weekly run
picks up Fedora updates: the dnf layer is keyed to the ISO week, so the shared
layer cache cannot hold it longer. A manual dispatch builds without
publishing (a cross-host cache test); to republish, push to main or wait for
Monday.

Fedora with sshd, Docker (`moby-engine`, iptables-nft backend), Go, Rust,
uv, Node.js and pnpm (corepack, prepared at build), git, make and gcc. Login
is `build` (uid 2000) by key only: a regular user with passwordless sudo
and the `docker` group, which owns `/work`. Its init runs as root.

## Boot order (`entrypoint.sh`, under tini)

1. Mount cgroup2 at `/sys/fs/cgroup` (Kata gives the container none),
   move its processes into `/sys/fs/cgroup/init` and enable every
   controller in `cgroup.subtree_control`, so containers with memory and
   CPU limits start.
2. Raise `kernel.threads-max` to 4194304 and `nf_conntrack_max` to 262144
   (hash size 65536); the guest sizes both from its 512 MiB boot memory.
3. Mount `/dev/ontzi-data` (ext4) at `/data`; bind `/data/work` to
   `/work` and `/data/docker` to `/var/lib/docker`.
4. Mount each warm disk listed in `/etc/ontzi/disks` (one line per disk:
   guest device and mount path, tab separated) at its path, and give the
   mount point to `build` except under `/var/lib/docker`, where Docker owns
   the store. This runs after the binds above and before `dockerd`, so a
   disk may legitimately replace `/var/lib/docker`. A disk that will not
   mount fails the boot: an agent that asked for its cache at a path must
   not get a silently empty directory there.
5. Start `dockerd` and wait for it. `/etc/docker/daemon.json` makes
   `runc-noweight` the default runtime and pulls through the mirror
   `registry-mirror.example.com`, as the host's Docker does.
6. `exec sshd -D`.

## Files ontzi bind-mounts

| Guest path                      | Source                                      |
| ------------------------------- | ------------------------------------------- |
| `/etc/ssh/ssh_host_ed25519_key` | `containers/<id>/ssh_host_ed25519_key`      |
| `/etc/ontzi/authorized_keys`    | `containers/<id>/authorized_keys` (hop key) |
| `/etc/resolv.conf`              | `containers/<id>/resolv.conf`               |
| `/etc/ontzi/disks`              | `containers/<id>/disks` (warm disk list)    |

Warm disks are also passed as their own block devices, `/dev/ontzi-disk-1`
through `/dev/ontzi-disk-4`, next to `/dev/ontzi-data`.

## Gotchas

- Fedora's `moby-engine` pulls `iptables-legacy`; the guest kernel has no
  legacy `nat` table, so `dockerd` fails. The image installs
  `iptables-nft` and selects it.
- Root's and build's password fields must not start with `!`: with
  `UsePAM no`, sshd refuses a locked account even for key login. Both are
  `*` (no password).
- sshd reads `/etc/ontzi/authorized_keys` first, then
  `~/.ssh/authorized_keys`, and root login stays allowed, so ontzi
  releases before 2026.11.11.4 (root, key at `/root/.ssh`) still work
  with this image. Remove both once those are gone.
- A disk first booted by this image (a new one, a restored one, or one
  resumed from before the switch to `build`, with root-owned checkouts
  and caches) has everything under `/work` given to `build` once; the
  marker `/data/.ontzi-work-owner` stops it repeating, so files made
  root-owned later with `sudo` stay so.
- The guest kernel (Kata's) has neither BFQ nor iocost, so cgroup v2 has
  no `io.weight` and runc refuses any container with a block-I/O weight
  (`docker run --blkio-weight`, compose `blkio_config.weight`).
  `runc-noweight` drops the weights from the bundle's `config.json` and
  runs runc: a VM shares its disk with nothing, so a weight changes
  nothing there. `io.max` limits (`--device-read-bps` and the like) are
  kept. A container started with `--runtime runc` still gets the refusal.
- Tool caches (`GOPATH`, `GOCACHE`, `CARGO_HOME`, `UV_CACHE_DIR`) are
  under `/work` through sshd `SetEnv`, so they land on the data disk.
