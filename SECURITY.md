# Security policy

## Reporting a vulnerability

Please report security problems privately through GitHub's private
vulnerability reporting:

<https://github.com/carlos-sarmiento/ontzi/security/advisories/new>

Do not open a public issue for a vulnerability. Include the affected version
or commit, a description of the problem, and steps to reproduce it if you have
them. You will get an acknowledgement, and a fix will be published as a new
release.

## Isolation model

The Kata microVM is the isolation boundary: an agent is root-equivalent inside
its VM by design. Reports about escaping the VM, reaching another agent's
machine, disks or keys, or bypassing Nebartva grant checks are in scope.

## Supported versions

Only the latest commit on `main` and the most recent release receive security
fixes.
