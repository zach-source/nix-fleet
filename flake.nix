{
  description = "NixFleet - Agentless fleet management with Nix";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    nix-darwin = {
      url = "github:LnL7/nix-darwin";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    nix2container = {
      url = "github:nlewo/nix2container";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    # Pinned in flake.lock. Tests call lib.mkHermetic with this flake's package
    # set. nixpkgs follows ours so the lock keeps a single `nixpkgs` node:
    # cmd/nixfleet/workflows_test.go reads nodes.nixpkgs, and a second copy
    # gets renamed nixpkgs_2.
    nix-hermetic = {
      url = "github:zach-source/nix-hermetic";
      inputs.nixpkgs.follows = "nixpkgs";
    };
  };

  outputs =
    {
      self,
      nixpkgs,
      flake-utils,
      nix-darwin,
      nix2container,
      nix-hermetic,
    }:
    let
      # Supported systems for the CLI/tooling
      supportedSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];

      # Helper to generate outputs for each system
      forAllSystems = nixpkgs.lib.genAttrs supportedSystems;

      # Nixpkgs instantiated for each system
      nixpkgsFor = forAllSystems (
        system:
        import nixpkgs {
          inherit system;
          overlays = [ self.overlays.default ];
        }
      );

      # Create a NixFleet host configuration (for Ubuntu hosts)
      mkNixFleetConfiguration =
        {
          system ? "x86_64-linux",
          modules ? [ ],
          specialArgs ? { },
        }:
        let
          pkgs = nixpkgsFor.${system};
          lib = nixpkgs.lib;

          # Evaluate the modules
          evaluated = lib.evalModules {
            modules = [
              # Core NixFleet module
              ./modules/nixfleet

              # Manage /etc/nix/nix.custom.conf (trusted-users) on all Ubuntu
              # hosts — deploy must be a trusted-user for apply to copy closures.
              ./modules/nix-config.nix

              # Provide pkgs
              { _module.args = { inherit pkgs; }; }
            ]
            ++ modules;
            specialArgs = {
              inherit lib;
            }
            // specialArgs;
          };
        in
        {
          inherit (evaluated) config options;

          # The main system derivation for deployment
          system = evaluated.config.nixfleet.ubuntu.system;

          # Convenience accessors
          manifestHash = evaluated.config.nixfleet.ubuntu.manifestHash;
          hostName = evaluated.config.nixfleet.host.name;
          base = evaluated.config.nixfleet.host.base;

          # Declarative Synology DSM state (Model B) — reconciled by the CLI over
          # the DSM API. Lazy: only forced by `nix eval … .synology`, so ubuntu
          # hosts never build it.
          synology = evaluated.config.nixfleet.synology;

          # Declarative switch state (Model B), compared by `nixfleet network`.
          network = evaluated.config.nixfleet.network;
        };

      # Create a NixOS configuration with NixFleet modules
      mkNixOSFleetConfiguration =
        {
          system ? "x86_64-linux",
          modules ? [ ],
          specialArgs ? { },
        }:
        nixpkgs.lib.nixosSystem {
          inherit system specialArgs;
          modules = [
            # NixFleet options module (for nixfleet.* interface)
            ./modules/nixfleet/options.nix

            # NixOS backend compiler (translates nixfleet.* to NixOS options)
            ./backends/nixos/compile.nix
          ]
          ++ modules;
        };

      # Linux-only. The Go runners and the VM test are built with this system's
      # package set. Darwin keeps the checks it already had.
      hermeticBySystem = forAllSystems (
        system:
        if nixpkgsFor.${system}.stdenv.hostPlatform.isLinux then
          import ./tests/hermetic.nix {
            inherit (nixpkgs) lib;
            pkgs = nixpkgsFor.${system};
            src = ./.;
            nixHermetic = nix-hermetic;
            inherit mkNixOSFleetConfiguration;
          }
        else
          {
            checks = { };
            packages = { };
          }
      );

      # Create a nix-darwin configuration with NixFleet modules
      mkDarwinFleetConfiguration =
        {
          system ? "aarch64-darwin",
          modules ? [ ],
          specialArgs ? { },
        }:
        nix-darwin.lib.darwinSystem {
          inherit system specialArgs;
          modules = [
            # NixFleet options module (for nixfleet.* interface)
            ./modules/nixfleet/options.nix

            # nix-darwin backend compiler (translates nixfleet.* to darwin options)
            ./backends/darwin/compile.nix
          ]
          ++ modules;
        };

    in
    {
      # Overlay for NixFleet packages
      overlays.default = final: prev: {
        nixfleet = final.callPackage ./pkgs/nixfleet {
          gitCommit = self.rev or self.dirtyRev or "";
          gitTag = if self ? rev then "v0.1.5" else "dev";
        };
        spire-agent = final.callPackage ./pkgs/spire-agent { };
        # Override nixpkgs' source-built codex with the upstream prebuilt
        # release, which tracks latest far more closely.
        codex = final.callPackage ./pkgs/codex { };
      };

      # CLI package for each system + netboot images for x86_64-linux
      packages = forAllSystems (
        system:
        let
          pkgs = nixpkgsFor.${system};

          # Helper to build a netboot image package from NixOS modules
          mkNetboot =
            name: modules:
            let
              sys = nixpkgs.lib.nixosSystem {
                system = "x86_64-linux";
                inherit modules;
              };
            in
            pkgs.runCommand "netboot-${name}" { } ''
              mkdir -p $out
              ln -s ${sys.config.system.build.kernel}/bzImage $out/bzImage
              ln -s ${sys.config.system.build.netbootRamdisk}/initrd $out/initrd
              ln -s ${sys.config.system.build.squashfsStore} $out/nix-store.squashfs
              echo "init=${sys.config.system.build.toplevel}/init loglevel=4" > $out/cmdline
            '';
        in
        {
          default = pkgs.nixfleet;
          nixfleet = pkgs.nixfleet;
          spire-agent = pkgs.spire-agent;
        }
        // (
          if system == "x86_64-linux" then
            let
              n2c = nix2container.packages.${system}.nix2container;
            in
            {
              netboot-gtr = mkNetboot "gtr" [ ./netboot/gtr.nix ];
              netboot-gtr-diskless = mkNetboot "gtr-diskless" [ ./netboot/gtr-diskless.nix ];

              # Agent OCI images (Linux only — container targets)
              agent-pm = import ./agents/pm { inherit n2c pkgs; };
              agent-personal = import ./agents/personal { inherit n2c pkgs; };
              agent-coder = import ./agents/coder { inherit n2c pkgs; };
              agent-sre = import ./agents/sre { inherit n2c pkgs; };
              agent-sage = import ./agents/sage { inherit n2c pkgs; };
              agent-orchestrator = import ./agents/orchestrator { inherit n2c pkgs; };

            }
          else
            { }
        )
        // hermeticBySystem.${system}.packages
      );

      # Development shell
      devShells = forAllSystems (
        system:
        let
          pkgs = nixpkgsFor.${system};
        in
        {
          default = pkgs.mkShell {
            name = "nixfleet-dev";
            packages = with pkgs; [
              # Go toolchain (for CLI)
              go
              nodejs # Dashboard security regression tests
              gopls
              golangci-lint
              delve

              # Nix tooling
              nix-prefetch-git
              nix-tree
              nixfmt

              # SPIRE agent (for local identity)
              pkgs.spire-agent

              # SSH/deployment testing
              openssh

              # General utilities
              jq
              yq-go
              age
              ssh-to-age
              sops
            ];

            shellHook = ''
              echo "NixFleet development shell"
              echo "Go version: $(go version)"
              echo ""
              echo "Netboot images (x86_64-linux only):"
              echo "  nix build .#netboot-gtr           # GTR install/recovery image"
              echo "  nix build .#netboot-gtr-diskless  # GTR diskless (NFS persistent)"
            '';
          };
        }
      );

      # Flake checks: backend regression tests over fixture hosts. The real
      # hosts and their evaluation check live in zach-source/nix-fleet-hosts.
      checks = forAllSystems (
        system:
        # Backend regression tests; see tests/.
        import ./tests {
          inherit (nixpkgs) lib;
          pkgs = nixpkgsFor.${system};
          inherit mkNixFleetConfiguration mkDarwinFleetConfiguration mkNixOSFleetConfiguration;
          flakeOutputNames = builtins.attrNames self;
        }
        // hermeticBySystem.${system}.checks
      );

      # `nix run .#hermetic -- run <name>` reads packages.hermetic-manifest.
      apps = forAllSystems (
        system:
        nixpkgs.lib.optionalAttrs (hermeticBySystem.${system}.packages ? hermetic) {
          hermetic = {
            type = "app";
            program = "${hermeticBySystem.${system}.packages.hermetic}/bin/hermetic";
          };
        }
      );

      # NixFleet library functions for host definitions
      lib = (import ./lib { inherit (nixpkgs) lib; }) // {
        inherit mkNixFleetConfiguration mkNixOSFleetConfiguration mkDarwinFleetConfiguration;
      };
    };
}
