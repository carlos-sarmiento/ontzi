# Decisions

Decisions on questions the plan left open.

## D-01: takeover checks only `ontzi.takeover`

A Nebartva request attestation is single-use, so one `tools/call` can
prove only one capability. `takeover` authorizes `ontzi.takeover`
(session scope, never standing), and the row takes that grant's ID and
expiry. `resume` still requires `ontzi.use` and puts that grant on the row
before any VM boots, so no VM runs on a takeover grant.

## D-02: capability payload is `{}`

Neither `ontzi.use` nor `ontzi.takeover` names a container or resource.

## D-03: the guest login is a regular user with sudo

Agents must not test in an environment that runs everything as root,
only for their code to fail where it runs as a regular user. The proxy
logs in as `build` (uid 2000), with passwordless sudo and the `docker`
group; `/work` belongs to it. Root remains reachable through `sudo`.

## D-04: guest Docker drops I/O weights, uses the mirror

The guest kernel has no `io.weight` (no BFQ, no iocost), and a VM shares
its disk with nothing, so the guest's default runtime `runc-noweight`
drops the weights rather than refusing the container; no custom kernel.
The guest's dockerd pulls through `registry-mirror.example.com`, as the host does.

## D-05: warm disks are generic and owned by the agent

Ontzi stays project-agnostic: nothing a project caches goes into the
guest image or the service. An agent creates a warm disk, names the path
the guest mounts it at, fills it by attaching it to a VM of its own, and
later containers get a private copy of the sealed result. The disk
belongs to the agent identity, so any of its sessions can use it. This
amends project-spec (Out of Scope, FR-2b, Decisions) and VISION's
durable-storage non-goal for warm disks only. Design:
`docs/warm-disks.md`, part of the implementation plan.
