---
service: host-configs
version: 1.0.0
---
# Host Configurations Constitution (not owned here)

## Core Principles
- This repository does not own host configurations. They live in `zach-source/nix-fleet-hosts`.

## Boundaries
- Do not add a file under `hosts/`, `inventory/`, `secrets/` or `pki/` in this repository.
- Do not add a host entry to `nixfleetConfigurations`, `darwinConfigurations` or `nixosConfigurations` in this `flake.nix`.
- Do not put a host-specific value (IP address, MAC address, disk ID, certificate, secret) in a module default.

## Agent Behavior Rules
- If a task needs a new or changed host, stop work in this repository. Make the change in a nix-fleet-hosts worktree from `origin/main`.
- If the host needs a module or CLI change, make that change here first, on its own branch. Then follow the two-step order in `_platform.md`.
- If you find a host file in this repository, report it as drift. Do not extend it.
