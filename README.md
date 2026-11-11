# ontzi

Disposable, isolated build machines for agents. An agent leases a Kata
Containers microVM on a KVM host through an MCP server, gets a one-time SSH key as
a file, and reaches the VM over one shared SSH port (422). Inside it is a
regular user with passwordless sudo and has its own Docker daemon. Machines
stop when the lease or grant ends, are kept one hour for recovery, then
destroyed; a small `/work` backup is kept 48 hours.

Use it for big jobs only. Agents build on their own machine by default.

- [Specification](docs/project-spec.md)
- [Implementation plan](docs/implementation-plan.md)
- [Name research](docs/naming.md)

Status: specification reviewed; implementation not started.

## Operating

Deployment, releases, rollback and the `status`/`events` commands are in
[docs/operations.md](docs/operations.md).
