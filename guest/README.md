# Ontzi guest image

`ghcr.io/carlos-sarmiento/ontzi-guest:latest`: the root filesystem of every
Ontzi build VM. Built and pushed by CI on
changes under `guest/`, weekly (Fedora updates), and on demand.

Fedora with sshd, Docker (`moby-engine`, iptables-nft backend), Go, Rust,
uv, Node.js and pnpm (corepack, prepared at build), git, make and gcc. Login
is `root` by key only.

## Boot order (`entrypoint.sh`, under tini)

1. Mount cgroup2 at `/sys/fs/cgroup` (Kata gives the container none),
   move its processes into `/sys/fs/cgroup/init` and enable every
   controller in `cgroup.subtree_control`, so containers with memory and
   CPU limits start.
2. Raise `kernel.threads-max` to 4194304 and `nf_conntrack_max` to 262144
   (hash size 65536); the guest sizes both from its 512 MiB boot memory.
3. Mount `/dev/ontzi-data` (ext4) at `/data`; bind `/data/work` to
   `/work` and `/data/docker` to `/var/lib/docker`.
4. Start `dockerd` and wait for it.
5. `exec sshd -D`.

## Files ontzi bind-mounts

| Guest path                       | Source                                        |
| -------------------------------- | --------------------------------------------- |
| `/etc/ssh/ssh_host_ed25519_key` | `containers/<id>/ssh_host_ed25519_key`       |
| `/root/.ssh/authorized_keys`    | `containers/<id>/authorized_keys` (hop key)  |
| `/etc/resolv.conf`              | `containers/<id>/resolv.conf`                |

## Gotchas

- Fedora's `moby-engine` pulls `iptables-legacy`; the guest kernel has no
  legacy `nat` table, so `dockerd` fails. The image installs
  `iptables-nft` and selects it.
- Root's password field must not start with `!`: with `UsePAM no`, sshd
  refuses a locked account even for key login. It is `*` (no password).
- Tool caches (`GOPATH`, `GOCACHE`, `CARGO_HOME`, `UV_CACHE_DIR`) are
  under `/work` through sshd `SetEnv`, so they land on the data disk.
