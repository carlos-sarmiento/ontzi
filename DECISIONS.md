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
