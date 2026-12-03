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

              # Ubuntu installer artifacts (autoinstall configs + scripts)
              installer = pkgs.runCommand "nixfleet-installer" { } ''
                mkdir -p $out/common
                ${nixpkgs.lib.concatStringsSep "\n" (
                  nixpkgs.lib.mapAttrsToList (name: cfg: ''
                    mkdir -p $out/${name}
                    cp ${cfg}/user-data $out/${name}/
                    cp ${cfg}/meta-data $out/${name}/
                  '') self.installerConfigs
                )}
                cp ${./installer/zfs-partition.sh} $out/common/zfs-partition.sh
                cp ${./installer/nixfleet-late-commands.sh} $out/common/nixfleet-late-commands.sh
              '';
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

      # Flake checks. `nix flake check` already runs in CI, so hanging the
      # host-evaluation gate here means no extra workflow step.
      checks = forAllSystems (
        system:
        # Backend regression tests; see tests/.
        import ./tests {
          inherit (nixpkgs) lib;
          pkgs = nixpkgsFor.${system};
          inherit mkNixFleetConfiguration mkDarwinFleetConfiguration mkNixOSFleetConfiguration;
          hostConfigs = self.nixfleetConfigurations;
          hostConfigsDarwin = self.darwinConfigurations;
        }
        // {
          # Every host in nixfleetConfigurations must still evaluate. Without
          # this, a module rename or a bad option only surfaces when someone
          # runs `nixfleet apply` against a real box.
          #
          # Reading `.drvPath` is what does the work: it instantiates each
          # host's system derivation, which forces the whole module tree.
          # The context is discarded on purpose — instantiating every host is
          # the check, building their closures (the aarch64 Sparks especially)
          # is not, and a build-time dependency would make CI do exactly that.
          host-eval = nixpkgsFor.${system}.runCommand "nixfleet-host-eval" { } (
            nixpkgs.lib.concatStringsSep "\n" (
              nixpkgs.lib.mapAttrsToList (
                name: cfg: "echo '${name} -> ${builtins.unsafeDiscardStringContext cfg.system.drvPath}'"
              ) self.nixfleetConfigurations
            )
            + "\ntouch $out\n"
          );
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

      # NixFleet host configurations (Ubuntu hosts managed by NixFleet CLI)
      nixfleetConfigurations = {
        gtr = mkNixFleetConfiguration {
          modules = [ ./hosts/gtr.nix ];
        };
        gtr-150 = mkNixFleetConfiguration {
          modules = [ ./hosts/gtr-150.nix ];
        };
        gtr-151 = mkNixFleetConfiguration {
          modules = [ ./hosts/gtr-151.nix ];
        };
        gtr-152 = mkNixFleetConfiguration {
          modules = [ ./hosts/gtr-152.nix ];
        };
        hs-1 = mkNixFleetConfiguration {
          modules = [ ./hosts/hs-1.nix ];
        };
        hs-2 = mkNixFleetConfiguration {
          modules = [ ./hosts/hs-2.nix ];
        };
        # DGX Sparks are aarch64 (GB10 Grace Blackwell), so they must be
        # evaluated for aarch64-linux — the default x86_64-linux would resolve
        # the wrong nixpkgs and produce a closure the box cannot run.
        dgx-spark-1 = mkNixFleetConfiguration {
          system = "aarch64-linux";
          modules = [ ./hosts/dgx-spark-1.nix ];
        };
        dgx-spark-2 = mkNixFleetConfiguration {
          system = "aarch64-linux";
          modules = [ ./hosts/dgx-spark-2.nix ];
        };
        # Synology NAS — managed via the DSM API (Model B), not SSH.
        znas = mkNixFleetConfiguration {
          modules = [ ./hosts/znas.nix ];
        };
      };

      # macOS hosts. `nixfleet apply` resolves a darwin host as
      # darwinConfigurations.<name>.system, so a host missing from here cannot
      # be deployed at all — which is what used to be true of every one of
      # them, mac-1 included.
      #
      # Support is narrower than ubuntu's: packages, /etc files, users, groups,
      # directories and hooks translate; nixfleet.systemd.units, secrets and
      # apt do not, and the backend now asserts rather than dropping them. See
      # docs/darwin.md.
      darwinConfigurations = {
        mac-1 = mkDarwinFleetConfiguration {
          modules = [ ./hosts/mac-1.nix ];
        };
      };

      # Per-host autoinstall configs for Ubuntu installer
      installerConfigs =
        let
          pkgs = nixpkgsFor.x86_64-linux;
        in
        {
          gtr = import ./installer/autoinstall.nix {
            inherit (nixpkgs) lib;
            inherit pkgs;
            hostConfig = self.nixfleetConfigurations.gtr.config;
            sshPubKey = ./secrets/deploy.pub;
          };
          hs-1 = import ./installer/autoinstall.nix {
            inherit (nixpkgs) lib;
            inherit pkgs;
            hostConfig = self.nixfleetConfigurations.hs-1.config;
            sshPubKey = ./secrets/deploy.pub;
            # No TPM in the DL380 Gen9: plain ZFS root, no LUKS keystore.
            encrypt = false;
            # PLACEHOLDER: /dev/sda is a guess. Set the boot disk's
            # /dev/disk/by-id path once the box has booted the installer.
            targetDisk = "/dev/sda";
          };
          hs-2 = import ./installer/autoinstall.nix {
            inherit (nixpkgs) lib;
            inherit pkgs;
            hostConfig = self.nixfleetConfigurations.hs-2.config;
            sshPubKey = ./secrets/deploy.pub;
            # No TPM in the DL380 Gen9: plain ZFS root, no LUKS keystore.
            encrypt = false;
            # PLACEHOLDER: /dev/sda is a guess. Set the boot disk's
            # /dev/disk/by-id path once the box has booted the installer.
            targetDisk = "/dev/sda";
          };
        };
    };
}
