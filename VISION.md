# Vision

ontzi gives agents real build power without giving them the host. Any agent
with an approved grant can get a powerful, fully isolated machine in under a
minute, do anything inside it, and hand it back, with nothing left behind but
a short-lived backup.

It replaces per-session host SSH and shared root-equivalent build daemons with
one narrow, auditable path: lease through MCP, connect over one SSH port, and
let the service clean up.

## Non-goals

- A general hosting or preview platform: no inbound ports besides SSH.
- Long-lived machines or durable storage, apart from warm disks: caches an
  agent fills once and copies into later containers (D-05).
- The default place to build: agents use their own machine unless a job is big.
