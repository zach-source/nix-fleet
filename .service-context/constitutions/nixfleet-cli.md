---
service: nixfleet-cli
version: 1.0.0
---
# nixfleet CLI Constitution

## Core Principles
- The Go module root is `cmd/nixfleet`. Run every go command from there.
- The CLI reads host configuration from the flake that `--flake` names. Do not hard-code host names, addresses or credentials.

## Boundaries
- Model-B backends (synology, network) read their config from `nixfleetConfigurations.<host>.<backend>` of the host flake.
- Secrets come from `--password-command` or an environment variable, never from Nix and never from argv.

## Agent Behavior Rules
- Tests use fixture hosts and fake servers. A test must not need a real host or a real network.
