# ontzi

Disposable, isolated build machines for agents. An agent leases a
[Kata Containers](https://katacontainers.io/) microVM on a KVM host through an
MCP server, gets a one-time SSH key as a file, and reaches the VM over one
shared SSH port (422). Inside it is a regular user with passwordless sudo and
has its own Docker daemon. Machines stop when the lease or grant ends, are kept
one hour for recovery, then destroyed; a small `/work` backup is kept 48 hours.

Use it for big jobs only. Agents build on their own machine by default.

- [Vision](VISION.md) and [decisions](DECISIONS.md)
- [Warm disks](docs/warm-disks.md): caches an agent fills once and copies into
  later machines
- [Guest image](guest/README.md)
- [Example configuration](docs/examples/config.yaml)

## How it fits together

- `ontzi` is one Go binary. It serves the MCP API and key downloads on
  `listen_mcp`, the SSH proxy on `listen_ssh`, and drives a dedicated
  containerd with the Kata runtime and CNI networking.
- Callers are agents verified by
  [Nebartva](https://github.com/carlos-sarmiento/nebartva). Each lease needs a
  Nebartva grant, and a machine stops when its grant ends.
- `ontzi-gate` is an acceptance check: it leases a machine through the MCP API
  and verifies the guest (kernel, user, Docker, disks, limits, egress,
  toolchains).

## Requirements

- Linux with KVM, Kata Containers 3, containerd 2 and the CNI plugins
- A Nebartva authority for agent identity and grants
- The guest image, `ghcr.io/carlos-sarmiento/ontzi-guest`, or your own build
  of [`guest/`](guest/)

## Development

```sh
make check   # gofmt, vet, race tests
make build   # bin/ontzi
```

## Security

See [SECURITY.md](SECURITY.md).

## License

[AGPL-3.0-or-later](LICENSE).
