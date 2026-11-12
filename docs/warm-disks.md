# Warm Disks: Design

A warm disk is a disk image an agent fills once and then attaches, as a
private copy, to later containers, so that a build starts with its caches
in place. Ontzi knows nothing about what is on it: the agent chooses the
size and the path the guest mounts it at, and fills it with its own job.
Decision D-05 records the design decisions; project-spec.md (FR-2b, Storage)
and VISION.md carry the exception to ephemeral, session-owned storage.

## Model

- A warm disk belongs to the verified agent identity that created it
  (`Caller.Agent`), not to a session: any session of that agent can fill
  it or attach copies of it. Another agent gets `not_found`. This is the
  one resource not owned by a session (FR-2b).
- It has a `name` (unique per agent), a size, a `mount_path` and one
  sealed version at most. Copies are taken from the sealed version only.
- A **fill** attaches a working image to one container. The fill ends when
  that container stops, whatever the reason: a `released` stop seals the
  working image as the next version; any other stop discards it. A fill
  never outlives the VM that filled it, so it never survives into resume
  or takeover.
- A **copy** is a per-container image, cloned from the sealed version when
  the container is created. It is part of the container, like its data
  disk: written to freely, kept while the container is stopped,
  reattached on resume, moved with the container on takeover, and
  deleted at destroy. It never writes back to the warm disk. The sealed
  version is never attached writable.

## Data Model

`disks`: `id` (ULID, prefix `dsk_`), `agent`, `name`, `size_gib`,
`mount_path`, `state`, `version` (integer, 0 until the first seal),
`filling_container_id` (nullable), `created_at`, `sealed_at`,
`last_used_at` (set by every fill and copy).

`container_disks`: `container_id`, `disk_id`, `mode` (`fill` or `copy`),
`version` (the copied version; null for `fill`), `slot` (1–4, the guest
device `/dev/ontzi-disk-<slot>`), `mount_path` (copied from the disk at
attach), `ended_at` (set when a fill ends).

Files under `/var/lib/ontzi/`: `disks/<id>/v<version>.img` (sealed),
`disks/<id>/fill-<container id>.img` (working),
`containers/<id>/disk-<slot>.img` (copies).

### Disk States

| State | Meaning | Next |
| --- | --- | --- |
| `empty` | created, never sealed (`version` 0) | `filling`; `deleted` |
| `filling` | a working image is attached to one VM | `ready` (sealed); back to `empty` or `ready` (discarded) |
| `ready` | a sealed version exists | `filling` (refill); `deleted` |
| `deleted` | sealed and working images removed; row kept | none |

A discarded fill returns the disk to the state its `version` implies:
`empty` at version 0, else `ready`. `filling_container_id` is cleared in
the same transaction as any change out of `filling`.

New event kinds: `disk_create`, `disk_fill`, `disk_seal`,
`disk_fill_discarded` (detail: `reason`), `disk_copy`, `disk_delete`,
`disk_expired`.

## MCP Tools

All require `ontzi.use`.

| Tool | Input | Output | Errors |
| --- | --- | --- | --- |
| `disk_create` | `name`, `size_gib` (1–200), `mount_path` | the disk | `invalid_argument`, `disk_exists`, `disk_limit`, `warm_pool_full` |
| `disk_list` | none | the agent's disks, with state and version | none |
| `disk_delete` | `id` | `state` (`deleted`) | `not_found`, `disk_busy` (filling) |
| `create` | as today, plus `disks`: list of `{id, mode}` (at most 4) | as today, plus each disk's `mount_path` | as today, plus `not_found`, `disk_busy`, `disk_not_ready`, `warm_pool_full` |

`restore` takes `disks` as `create` does. `resume` takes no `disks`: it
reattaches the container's copies and no fill (a fill ended at stop).
`mode: fill` on a `filling` disk returns `disk_busy`. `mode: copy` needs a
sealed version (`version` ≥ 1), else `disk_not_ready`; a disk being
refilled can still be copied, from its current sealed version. One
container may fill at most one disk.

`mount_path` must be absolute, normalized, and not `/`, `/data`, `/work`,
or under `/proc`, `/sys`, `/dev`, `/run`, `/etc`, `/usr`, `/boot`. Two
disks on one container may not share or nest mount paths.
`/var/lib/docker` is allowed: the guest mounts warm disks after its own
binds, so a warm disk there replaces the data disk's `/data/docker`.

## Behaviour

### Create With Disks

Within the plan's create steps:

1. Step 1 also checks each disk: owned by the caller's agent, state as the
   mode needs, and room in the warm pool (below) for a working image.
2. After step 3, for each `fill`: first, in one transaction, claim the
   disk with a conditional update, `SET state = 'filling',
   filling_container_id = <this container> WHERE id = <disk> AND state IN
   ('empty', 'ready')`, and insert the fill row. If the update matches no
   row, another create claimed it after step 1: return `disk_busy`. The
   create's failure path runs the destroy steps, whose discard uses the
   seal's `WHERE` and so leaves the other create's fill alone. The claim
   comes first so the
   orphan sweep (Reconciler rule 3) never sees an unnamed working image;
   then clone the sealed version (or create an empty sparse ext4 image of
   `size_gib` at version 0) to `disks/<id>/fill-<container id>.img`. A
   failure here runs the destroy steps, which discard the fill. For each
   `copy`: clone the sealed version to
   `containers/<id>/disk-<slot>.img`. Cloning is `ioctl(FICLONE)`, instant
   on XFS with reflink; if the file system refuses it, fall back to a
   sparse copy and record that in the `disk_copy` event.
3. Attach each image with `losetup` and pass it as OCI device
   `/dev/ontzi-disk-<slot>`. Write `containers/<id>/disks` (one line per
   disk: device and mount path, mode 0644) and bind it read-only at
   `/etc/ontzi/disks`.
4. The guest entrypoint, after its `/data` binds and before dockerd,
   mounts each listed device at its path (ext4, `noatime`), creating the
   path.

A failed create runs the destroy steps, which discard any fill.

### Stop

The plan's stop steps run unchanged, under the container lock, as stop
already does. The fill ends after the VM is gone:
after the teardown step, which may SIGKILL the task after 30 s, so the
guest may not have unmounted the file system.

1. Detach the fill image's loop device.
2. If the stop reason is `released`, run `e2fsck -p` on the working image,
   which replays the journal. On exit 0 or 1 (clean or fixed), seal: in
   one transaction, only `WHERE state = 'filling' AND
   filling_container_id = <this container>`, set `version = version + 1`,
   `state = ready`,
   `sealed_at`, clear `filling_container_id`, set the fill row's
   `ended_at`, log `disk_seal`; then rename `fill-<container id>.img` to
   `v<version>.img` and delete `v<version-1>.img` (copies are independent
   clones, so nothing depends on the old version). If the update matches
   no row, the fill is no longer this container's: delete the working
   image and log nothing. On any other `e2fsck` exit, discard with reason
   `fsck_failed` and send the ntfy alert.
3. Any other stop reason: discard with that reason. In one transaction,
   with the same `WHERE` as the seal, restore the state from `version`,
   clear `filling_container_id`, set `ended_at`, log
   `disk_fill_discarded`; then delete the working image.
4. Copies stay with the container, as its data disk does; the destroy
   steps detach and delete them.

The row is updated before the file is renamed or deleted, so a crash
leaves a state the reconciler can finish from the row alone.

### Reconciler

Rules run in this order, each disk under the lock of the container that
filled it (the `container_disks` row with mode `fill` and the latest
`ended_at`, or the `filling_container_id`):

1. A `ready` disk whose `v<version>.img` is missing while
   `fill-<container id>.img` of its last fill row exists: finish the
   rename (crash between the row update and the rename).
2. A `filling` disk whose container is `stopped` or `destroyed`: discard
   with reason `interrupted` (the service died during the fill's stop).
   `provisioning`, `running` and `stopping` are left alone: a live VM or a
   stop in progress owns the fill, and stop's own seal or discard ends it.
   At startup, the plan's recovery re-runs Stop for every `stopping` row
   (resuming from its step 2), and that Stop seals or discards the fill
   itself; a `provisioning` row's recovery runs the destroy steps, which
   discard it. This rule catches what remains: a container that reached
   `stopped` or `destroyed` while its disk row still says `filling`.
3. After rules 1 and 2: any `fill-*.img` that no `filling` disk or rule-1
   case names, and any `v<n>.img` with n below `version`: delete it.

- `empty` and `ready` disks with `last_used_at` older than
  `disk_idle`: delete their images, mark `deleted`, log
  `disk_expired`.

## Pools and Limits

- **Warm pool** (`limits.warm_pool_bytes`, default 300 GiB): the allocated bytes
  of every sealed and working image. A budget of its own, apart from the
  600 GiB container disk pool, so a large cache cannot starve containers.
  `disk_create` and fills check it.
- **Copies** count against the container disk pool by their **unshared**
  bytes: the extents FIEMAP does not flag `FIEMAP_EXTENT_SHARED`. A fresh
  copy of a 150 GiB cache counts near 0 and grows with what its VM writes.
  Admission uses this count. The reconciler only alerts (once per crossing)
  when it reaches the pool: stopped containers keep their disks, so stopping
  one would not shrink it. The real free space of `/var/lib` stays the
  only reason the reconciler stops a container.
- `limits.disks_per_agent` (default 4), `limits.disk_max_bytes` (200 GiB),
  `limits.disks_per_container` (4), `limits.disk_idle` (`30d`).

## Verification

- Unit: state transitions; mount path validation; ownership across an
  agent's sessions and refusal to other agents; refusal codes; seal only
  on `released` and only after a clean `e2fsck`; discard on every other
  reason; resume reattaches copies and no fill; takeover moves copies;
  each reconciler case, including a crash between row update and rename.
- Gate on the build host: `xfs_info /var/lib` shows `reflink=1`; a 200 GiB
  sealed image clones in under a second and counts near 0 unshared bytes;
  a fill VM writes a marker, is released, and a copy VM sees it at the
  chosen path while its own write does not reach the sealed version; two
  copies run at once; a fill whose VM is killed is discarded.
- A large project: a fill run of `make e2e` with `/var/lib/docker` warm, then the
  timing of a copy run against a cold one.

## Not Included

Sharing a disk with other agents, read-only multi-attach of one image, and
uploading a disk image from outside a VM.
