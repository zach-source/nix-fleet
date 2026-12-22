---
service: _platform
version: 1.0.0
---
# nixfleet Platform Constitution

## Platform-Wide Principles
- Two repositories make the fleet. Each has one job:
  - `zach-source/nix-fleet` (local `~/repos/workspaces/nixfleet`) is the **program**: the Go CLI, the API server, the `nixfleet.*` Nix modules and `lib.mkNixFleetConfiguration`.
  - `zach-source/nix-fleet-hosts` (local `~/repos/workspaces/nix-fleet-hosts`) holds the **host information**: host files, inventory, host secrets, host certificates and Flux manifests. Its flake takes `nixfleet` as an input.
- A host never goes into this repository. This includes servers, Sparks, Macs, NAS and switches (Model-B hosts).

## Cross-Repository Rules
- A new feature that a host needs comes in two steps:
  1. Merge the module or the CLI change here.
  2. In nix-fleet-hosts, update the `nixfleet` input in `flake.lock`, then add or change the host.
- To test a host against an unmerged nixfleet branch, use `nix flake lock --override-input nixfleet git+file:///<path-to-nixfleet>?ref=<branch>` in nix-fleet-hosts. Restore `flake.lock` after the test.
- Run the CLI against the hosts with `--flake <path-to-nix-fleet-hosts>`.
- Tests and examples here use fixture hosts in test code, not real hosts.

## Shared Conventions
- Use nixfmt for Nix, gofmt for Go.
- Write prose in ASD-STE100.
