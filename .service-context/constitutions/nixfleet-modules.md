---
service: nixfleet-modules
version: 1.0.0
---
# nixfleet Modules Constitution

## Core Principles
- Modules define the `nixfleet.*` options and their translation. They are generic for all fleets.
- `lib.mkNixFleetConfiguration` is the interface that nix-fleet-hosts uses. A change to its outputs is a change to that interface.

## Boundaries
- A module default must not contain a value for one specific host.
- `flake.nix` exports the library, packages and dev shells. It does not define fleet hosts.

## Agent Behavior Rules
- After a change to a module or to `mkNixFleetConfiguration`, evaluate at least one nix-fleet-hosts host against this branch with `--override-input`.
