# Backend regression tests.
#
# These are string assertions over the *compiled* output of a backend, not
# tests of a running host — the bugs they pin down were all "the compiler
# silently dropped something", which is exactly what you can catch without a
# machine. Wired into flake `checks`, so `nix flake check` (and CI) runs them.
{
  lib,
  pkgs,
  mkNixFleetConfiguration,
  mkDarwinFleetConfiguration,
  mkNixOSFleetConfiguration,
  # Names of this flake's outputs, to check that no host configuration is here.
  flakeOutputNames,
}:

let
  # Fixture hosts. The real hosts live in stigenai/nix-fleet-hosts; these
  # turn on the same modules so that the compiled units can be checked here.
  fixtures = {
    # The head node (rank 0) of a DGX Spark pair: it gets the service units.
    spark-head = mkNixFleetConfiguration {
      system = "aarch64-linux";
      modules = [
        ../modules/dspark-dsv4.nix
        ../modules/dspark-glm53.nix
        (import ./fixtures/spark-dsv4.nix { nodeRank = 0; })
        (import ./fixtures/spark-glm53.nix { nodeRank = 0; })
        {
          nixfleet.host = {
            name = "spark-head";
            base = "dgx";
            addr = "127.0.0.1";
          };
        }
      ];
    };
  };

  # The text of a unit as a fixture host declares it.
  unitText = host: unit: fixtures.${host}.config.nixfleet.systemd.units.${unit}.text;

  # Compile a throwaway Ubuntu host from `modules`.
  ubuntuConfig =
    modules:
    (mkNixFleetConfiguration {
      modules = [
        {
          nixfleet.host = {
            name = "test-host";
            base = "ubuntu";
            addr = "127.0.0.1";
          };
        }
      ]
      ++ modules;
    }).config.nixfleet;

  # The text of that host's activation script.
  ubuntuActivation = modules: (ubuntuConfig modules).ubuntu.system.activateScript.text;

  # Compile a throwaway Kairos host from `modules`.
  kairosEval =
    modules:
    mkNixFleetConfiguration {
      modules = [
        {
          nixfleet.host = {
            name = "test-kairos";
            base = "kairos";
            addr = "127.0.0.1";
          };
        }
      ]
      ++ modules;
    };

  kairosConfig = modules: (kairosEval modules).config.nixfleet;
  kairosActivation = modules: (kairosConfig modules).ubuntu.system.activateScript.text;
  kairosScript = kairosActivation [ ];

  # A check that passes when every (label, predicate) pair holds. Failures name
  # the labels that did not hold, which is the whole value of doing this in a
  # derivation rather than as a bare `assert`.
  mkCheck =
    name: assertions:
    let
      failures = lib.attrNames (lib.filterAttrs (_: ok: !ok) assertions);
    in
    pkgs.runCommand "check-${name}" { } (
      if failures == [ ] then
        "touch $out"
      else
        ''
          echo "${name}: failed expectations:" >&2
          ${lib.concatMapStringsSep "\n" (f: ''echo "  - ${f}" >&2'') failures}
          exit 1
        ''
    );

  hasSubstring = haystack: needle: lib.hasInfix needle haystack;

  # True when the first `needle` precedes the first `before`. Used for the
  # ordering assertions: "it is in the script" is not the claim, "it runs at
  # the right point" is.
  #
  # Decided by splitting on `needle` and asking whether `before` is already in
  # the prefix. Nothing here needs a character index, and the obvious
  # hand-rolled index search recurses once per character — which overflows the
  # evaluator's stack on an activation script of any real size.
  occursBefore =
    haystack: needle: before:
    hasSubstring haystack needle
    && hasSubstring haystack before
    && !(hasSubstring (lib.head (lib.splitString needle haystack)) before);

  # --- hooks.preActivate (ubuntu) -----------------------------------------
  #
  # The ubuntu backend used to compile hooks.postActivate and silently drop
  # hooks.preActivate, so modules/k0s.nix never installed the k0s binary on
  # any ubuntu worker. nixos and darwin both honoured it.
  preActivateScript = ubuntuActivation [
    {
      nixfleet.hooks = {
        preActivate = "echo PRE_ACTIVATE_MARKER";
        postActivate = "echo POST_ACTIVATE_MARKER";
      };
    }
  ];

  # --- control-plane guard --------------------------------------------------
  guardModules = [
    ../modules/control-plane-guard.nix
    {
      nixfleet.controlPlaneGuard = {
        enable = true;
        members = {
          node-a = "192.0.2.1";
          node-b = "192.0.2.2";
          node-c = "192.0.2.3";
        };
      };
      nixfleet.hooks = {
        preActivate = "echo OTHER_PRE_HOOK";
        postActivate = "echo OTHER_POST_HOOK";
      };
    }
  ];
  guardScript = ubuntuActivation guardModules;
  guardText =
    (mkNixFleetConfiguration {
      modules = [
        {
          nixfleet.host = {
            name = "node-a";
            base = "ubuntu";
            addr = "127.0.0.1";
          };
        }
      ]
      ++ guardModules;
    }).config.nixfleet.files."/usr/local/sbin/nixfleet-cp-guard".text;

  # --- stale unit removal (ubuntu) -----------------------------------------
  #
  # Step 7 only ever installed units. A unit dropped from the config stayed in
  # /etc/systemd/system forever, still enabled — most visibly a pull-mode
  # timer that kept firing every 15 minutes after pullMode was turned off.
  twoUnitsScript = ubuntuActivation [
    {
      nixfleet.systemd.units = {
        "keep-me.service" = {
          enabled = true;
          text = "[Service]\nExecStart=/bin/true";
        };
        "disabled-but-declared.service" = {
          enabled = false;
          text = "[Service]\nExecStart=/bin/true";
        };
      };
    }
  ];

  pullOnScript = ubuntuActivation [
    {
      nixfleet.pullMode = {
        enable = true;
        repoURL = "git@github.com:example/config.git";
        statusServer.enable = true;
      };
    }
  ];

  pullOffScript = ubuntuActivation [ ];

  # --- dolt dataDir ownership (ubuntu) -------------------------------------
  #
  # modules/dolt.nix used to leave its dataDir (/srv/dolt) at owner root:root.
  # The old reason no longer holds: the ubuntu backend used to run Step 4
  # "directories" before Step 2/3 "groups"/"users". A chown to a missing user
  # aborted the whole activation.
  #
  # The backend now runs users before directories. The module can own its
  # directory by declaration. Before this fix, a service-start ExecStartPre
  # chown did the work instead. That chown ran only when dolt-server
  # restarted. Each apply between restarts left /srv/dolt root-owned, so
  # `mkdir` for a new dolt database failed with "permission denied".
  doltHost = mkNixFleetConfiguration {
    system = pkgs.stdenv.hostPlatform.system;
    modules = [
      {
        nixfleet.host = {
          name = "test-host";
          base = "ubuntu";
          addr = "127.0.0.1";
        };
      }
      ../modules/dolt.nix
      { nixfleet.modules.dolt.enable = true; }
    ];
  };

  doltActivation = doltHost.config.nixfleet.ubuntu.system.activateScript.text;
  doltServerUnit = doltHost.config.nixfleet.systemd.units."dolt-server.service".text;

  # The unit list the activation writes to its ledger, parsed back out of the
  # heredoc. Membership, not equality: mkNixFleetConfiguration always imports
  # modules/nix-config.nix, whose two units are in there too and are not this
  # test's business.
  ledgerUnits =
    script:
    let
      afterOpen = lib.last (lib.splitString "cat > \"$MANAGED_UNITS_FILE\" << 'UNITS_EOF'\n" script);
      body = lib.head (lib.splitString "\nUNITS_EOF" afterOpen);
    in
    lib.filter (u: u != "") (lib.splitString "\n" body);

  # --- boot-time DNS wait (dsv4) -------------------------------------------
  #
  # The head node is the host that gets the service units.
  dsv4Unit = unitText "spark-head" "dspark-dsv4.service";
  glm53Unit = unitText "spark-head" "glm53-flash.service";

  dnsWaitFor = host: "until getent hosts ${host} >/dev/null 2>&1; do sleep 2; done";

  # --- darwin ---------------------------------------------------------------
  #
  # Compile a darwin host and hand back the assertion messages that failed.
  # The backend's whole contract now is "refuse the things you cannot do, by
  # name", so the messages are the behaviour under test.
  darwinFailures =
    modules:
    map (a: a.message) (
      lib.filter (a: !a.assertion)
        (mkDarwinFleetConfiguration {
          modules = [
            {
              nixfleet.host = {
                name = "test-mac";
                base = "darwin";
                addr = "127.0.0.1";
              };
              system.stateVersion = 4;
            }
          ]
          ++ modules;
        }).config.assertions
    );

  failsWith = modules: needle: lib.any (m: hasSubstring m needle) (darwinFailures modules);

in
{
  deployment-identity = mkCheck "deployment-identity" {
    "activation records authoritative closure identity" = hasSubstring (ubuntuActivation
      [ ]
    ) ''"deployment_id": "$SYSTEM_PATH"'';
    "activation refreshes store path" = hasSubstring (ubuntuActivation
      [ ]
    ) ''"store_path": "$SYSTEM_PATH"'';
  };

  managed-file-baseline =
    let
      files = {
        "/etc/text" = {
          text = "fixture";
          source = null;
          mode = "0644";
          owner = "root";
          group = "root";
          restartUnits = [ ];
        };
        "/etc/source" = {
          text = null;
          source = pkgs.writeText "source" "immutable";
          mode = "0600";
          owner = "root";
          group = "root";
          restartUnits = [ ];
        };
      };
      baseline = import ../lib/managed-files.nix { inherit lib pkgs files; };
      linkedBaseline = import ../lib/managed-files.nix {
        inherit lib pkgs files;
        modeFromSource = true;
      };
      modules = base: [
        {
          nixfleet.host = {
            name = "baseline";
            inherit base;
            addr = "127.0.0.1";
          };
          nixfleet.state.trackManagedFiles = true;
          nixfleet.files."/etc/text".text = "fixture";
        }
      ];
      darwin = mkDarwinFleetConfiguration {
        modules = modules "darwin" ++ [ { system.stateVersion = 4; } ];
      };
      nixos = mkNixOSFleetConfiguration {
        modules = modules "nixos" ++ [ { system.stateVersion = "24.11"; } ];
      };
      ubuntu = ubuntuActivation [
        {
          nixfleet.state.trackManagedFiles = true;
          nixfleet.files."/etc/text".text = "fixture";
        }
      ];
    in
    assert lib.hasInfix "nixfleet-managed-files.json" darwin.config.system.systemBuilderCommands;
    assert lib.hasInfix "nixfleet-managed-files.json" nixos.config.system.systemBuilderCommands;
    assert lib.hasInfix ".managed_files = $files[0]" ubuntu;
    assert lib.hasInfix "\'.[0] + .[1]\'" ubuntu;
    pkgs.runCommand "check-managed-file-baseline" { nativeBuildInputs = [ pkgs.jq ]; } ''
      jq -e '.["/etc/text"].hash == "${builtins.hashString "sha256" "fixture"}" and .["/etc/text"].mode == "644" and .["/etc/source"].hash == "${builtins.hashString "sha256" "immutable"}"' ${baseline}
      jq -e '.["/etc/text"].mode == "444" and .["/etc/text"].follow_symlink == true' ${linkedBaseline}
      touch $out
    '';

  state-commit = import ./state-commit.nix { inherit lib pkgs mkNixFleetConfiguration; };

  deployment-health = import ./deployment-health.nix { inherit lib pkgs; };

  nixos-translation = import ./nixos-translation.nix { inherit lib pkgs mkNixOSFleetConfiguration; };
  node-status-security = import ./node-status-security.nix {
    inherit pkgs mkNixFleetConfiguration;
  };

  juicefs-private-headers = import ./juicefs-headers.nix {
    inherit pkgs lib mkNixFleetConfiguration;
  };

  pull-retry-and-lock =
    let
      host = mkNixFleetConfiguration {
        system = pkgs.stdenv.hostPlatform.system;
        modules = [
          {
            nixfleet.host = {
              name = "fixture";
              base = "ubuntu";
              addr = "127.0.0.1";
            };
            nixfleet.mutationLockTimeout = 1;
            nixfleet.pullMode = {
              enable = true;
              repoURL = "unused";
              retryFailedApply = true;
              verifyDeployment = true;
            };
          }
        ];
      };
    in
    pkgs.runCommand "check-pull-retry-and-lock" { nativeBuildInputs = [ pkgs.bash ]; } ''
      bash ${../cmd/nixfleet/internal/pullmode/testdata/pull-mode.sh} ${host.config.nixfleet.ubuntu.system.pullMode}/nixfleet-pull verify
      touch $out
    '';

  synology-tls-options = mkCheck "synology-tls-options" (
    let
      dsmConfig =
        settings:
        (lib.evalModules {
          modules = [
            ../modules/nixfleet/synology.nix
            { nixfleet.synology = settings; }
          ];
        }).config.nixfleet.synology;
      defaults = dsmConfig { };
      verified = dsmConfig {
        verifyTLS = true;
        caFile = "/etc/nixfleet/dsm-ca.pem";
      };
    in
    {
      "self-signed compatibility defaults remain" =
        defaults.https && !defaults.verifyTLS && defaults.caFile == "";
      "verified TLS and CLI-local CA are exported" =
        verified.https && verified.verifyTLS && verified.caFile == "/etc/nixfleet/dsm-ca.pem";
    }
  );

  dolt-remote-auth = import ./dolt-grants.nix { inherit pkgs lib mkNixFleetConfiguration; };
  runtime-secrets = import ./runtime-secrets.nix { inherit pkgs lib mkNixFleetConfiguration; };

  # Portable: needs no nix-darwin, so it runs in CI (linux) too.
  darwin-base-is-declarable = mkCheck "darwin-base-is-declarable" {
    # `darwin` was missing from the enum, so a darwin host (mac-1) could not be
    # evaluated by anything — the base the Go side has always had a case for
    # was not expressible in a host config.
    # Reading the option back is the test: the enum rejecting "darwin" is an
    # option-type error raised when the value is forced, not a silent default.
    "host.base accepts darwin" =
      (mkNixFleetConfiguration {
        modules = [
          {
            nixfleet.host = {
              name = "test-mac";
              base = "darwin";
              addr = "127.0.0.1";
            };
          }
        ];
      }).config.nixfleet.host.base == "darwin";
  };
}
// lib.optionalAttrs pkgs.stdenv.isDarwin {
  # These evaluate a real nix-darwin system, which only works on a darwin
  # builder. CI is linux-only, so they run on a dev Mac via `nix flake check`
  # rather than in the pipeline.
  darwin-host-evaluates = mkCheck "darwin-host-evaluates" {
    # The whole darwin path was unreachable: `assertions` collided with
    # nix-darwin's own declaration, `darwin` was not in the base enum, and the
    # etc translation passed a null `source` to an option typed as an absolute
    # path. Each one was a hard eval error, so no darwin host had ever been
    # built.
    "a fixture darwin host evaluates" =
      let
        drv =
          (mkDarwinFleetConfiguration {
            modules = [
              {
                nixfleet.host = {
                  name = "test-mac";
                  base = "darwin";
                  addr = "127.0.0.1";
                };
                system.stateVersion = 4;
              }
            ];
          }).system.drvPath;
      in
      lib.isString drv && drv != "";

    "a minimal darwin host raises no assertions" = darwinFailures [ ] == [ ];
  };

  darwin-refuses-what-it-cannot-do = mkCheck "darwin-refuses-what-it-cannot-do" {
    # Each of these used to be dropped or mistranslated in silence, which on a
    # deployment tool means the apply succeeds and the host is not what the
    # config says.
    #
    # Units are the worst of them: the old translation read `enabled` and threw
    # the unit body away, compiling every declared service to a plist with no
    # program to run.
    "systemd units are refused by name" = failsWith [
      {
        nixfleet.systemd.units."web.service" = {
          enabled = true;
          text = "[Service]\nExecStart=/bin/true";
        };
      }
    ] "web.service";

    "files outside /etc are refused by name" = failsWith [
      { nixfleet.files."/opt/app/config.json".text = "{}"; }
    ] "/opt/app/config.json";

    # environment.etc deploys store symlinks, so a declared mode or owner is
    # not what lands on disk.
    "a file asking for a mode it cannot get is refused" =
      let
        modules = [
          {
            nixfleet.files."/etc/app.conf" = {
              text = "x";
              mode = "0600";
            };
          }
        ];
      in
      failsWith modules "cannot set mode/owner/group" && failsWith modules "/etc/app.conf";

    "apt is refused" = failsWith [ { nixfleet.apt.packages = [ "nginx" ]; } ] "macOS has no apt";

    # A plain /etc file with default permissions is the supported case and must
    # still go through.
    "an ordinary /etc file is accepted" =
      darwinFailures [
        { nixfleet.files."/etc/app.conf".text = "x"; }
      ] == [ ];
  };
}
// {
  safe-activation-paths = import ./safe-activation-paths.nix { inherit lib pkgs ubuntuActivation; };

  activation-permissions = import ./activation-paths.nix { inherit lib pkgs ubuntuActivation; };

  dsv4-waits-for-dns = mkCheck "dsv4-waits-for-dns" {
    # network-online.target does not imply name resolution: on DGX OS
    # NetworkManager-wait-online is disabled, so the target is reached
    # immediately. glm53-flash has waited since the 2026-09-02 reboot, where it
    # asked for ghcr.io two seconds before resolved had its server list; dsv4
    # is the boot-enabled one of the pair now, so it is the exposed one.
    "dsv4 waits for the registry to resolve" = hasSubstring dsv4Unit (dnsWaitFor "ghcr.io");

    # Bounded by timeout(1) rather than a shell loop counter, because systemd
    # expands $NAME in Exec lines before sh ever sees it.
    "the wait is bounded" = hasSubstring dsv4Unit "/usr/bin/timeout 120 /bin/sh -c";

    # Ordered ahead of the GLM eviction: the other way round stops GLM and then
    # fails on DNS, leaving both models down.
    "the DNS wait precedes the GLM eviction" =
      occursBefore dsv4Unit (dnsWaitFor "ghcr.io")
        "systemctl stop glm53-flash.service";

    "the DNS wait precedes ExecStart" = occursBefore dsv4Unit (dnsWaitFor "ghcr.io") "ExecStart=/opt";

    # The module this was modelled on must keep its own wait.
    "compose validation precedes the GLM eviction" =
      occursBefore dsv4Unit "apply --check"
        "systemctl stop glm53-flash.service";

    "glm53 still waits too" = hasSubstring glm53Unit (dnsWaitFor "ghcr.io");
  };

  dsv4-cuda-data-loading =
    let
      line = lib.findFirst (lib.hasPrefix "ExecStartPre=/bin/sh -c 'git -C") "" (
        lib.splitString "\n" dsv4Unit
      );
      command = builtins.replaceStrings [ "/opt/dspark" ] [ "$PWD/recipe" ] (
        lib.removePrefix "ExecStartPre=" line
      );
    in
    assert line != "";
    pkgs.runCommand "check-dsv4-cuda-data-loading" { nativeBuildInputs = [ pkgs.git ]; } ''
      mkdir recipe
      git -C recipe init -q
      cat > recipe/docker-compose.dspark.yml <<'EOF'
      services:
        vllm-dspark:
          image: pinned
          environment:
            HF_HOME: /cache/huggingface
            UNRELATED: retained
      EOF
      ${command}
      cp recipe/docker-compose.dspark.yml once
      ${command}
      cmp once recipe/docker-compose.dspark.yml
      grep -qx '      CUDA_MODULE_DATA_LOADING: EAGER' once
      grep -qx '      UNRELATED: retained' once
      sed -i 's/CUDA_MODULE_DATA_LOADING: EAGER/CUDA_MODULE_DATA_LOADING: LAZY/' recipe/docker-compose.dspark.yml
      cp recipe/docker-compose.dspark.yml conflict
      if ${command}; then
        echo 'conflicting CUDA setting was accepted' >&2
        exit 1
      fi
      cmp conflict recipe/docker-compose.dspark.yml
      touch $out
    '';

  dsv4-sparse-mla-barrier =
    assert occursBefore dsv4Unit "hotfix-sparse-mla-barrier.py" "ExecStart=/opt";
    assert occursBefore dsv4Unit "flashinfer-4732.patch" "ExecStart=/opt";
    pkgs.runCommand "check-dsv4-sparse-mla-barrier" { nativeBuildInputs = [ pkgs.python3 ]; } ''
      mkdir patches tests
      cp ${../patches/hotfix-sparse-mla-barrier.py} patches/hotfix-sparse-mla-barrier.py
      cp ${../patches/flashinfer-4732.patch} patches/flashinfer-4732.patch
      cp ${./test_sparse_mla_barrier.py} tests/test_sparse_mla_barrier.py
      python3 tests/test_sparse_mla_barrier.py
      touch $out
    '';

  dsv4-dns-wait-follows-image = mkCheck "dsv4-dns-wait-follows-image" {
    # The host waited on is derived from `image`, not hardcoded. That option
    # exists so the image can be repointed at a mirror, and waiting on ghcr.io
    # on a host configured not to use it would be the wrong gate.
    "a repointed image moves the wait to that registry" =
      let
        unit =
          (mkNixFleetConfiguration {
            modules = [
              ../modules/dspark-dsv4.nix
              (import ./fixtures/spark-dsv4.nix { nodeRank = 0; })
              {
                nixfleet.host = {
                  name = "mirror-host";
                  base = "dgx";
                  addr = "127.0.0.1";
                };
                nixfleet.modules.dsparkDsv4.image = "registry.example.com/x/y:1@sha256:deadbeef";
              }
            ];
          }).config.nixfleet.systemd.units."dspark-dsv4.service".text;
      in
      hasSubstring unit (dnsWaitFor "registry.example.com")
      && !(hasSubstring unit (dnsWaitFor "ghcr.io"));
  };

  stale-units-removed = mkCheck "stale-units-removed" {
    # The ledger is the mechanism: without a record of what the previous
    # generation installed there is nothing safe to diff against.
    "the previous generation's unit ledger is read" =
      hasSubstring twoUnitsScript ''MANAGED_UNITS_FILE="$NIXFLEET_STATE/managed-units"'';

    "units absent from the config are disabled and deleted" =
      hasSubstring twoUnitsScript "Removing stale unit"
      && hasSubstring twoUnitsScript ''rm -f "/etc/systemd/system/$unit"'';

    # Scanning /etc/systemd/system instead of the ledger would delete units
    # NixFleet does not own. That is the one failure mode worse than the bug.
    "removal never scans /etc/systemd/system" =
      !(hasSubstring twoUnitsScript "ls /etc/systemd/system")
      && !(hasSubstring twoUnitsScript "/etc/systemd/system/*");

    # Both declared units must survive, including the one declared
    # `enabled = false` — that is "installed and disabled", not "retired".
    "declared units are in the new ledger" =
      lib.elem "keep-me.service" (ledgerUnits twoUnitsScript)
      && lib.elem "disabled-but-declared.service" (ledgerUnits twoUnitsScript);

    "the ledger is removal's only input, and is rewritten after" =
      occursBefore twoUnitsScript "Removing stale unit"
        ''cat > "$MANAGED_UNITS_FILE"'';

    # Removal has to precede the daemon-reload, or systemd keeps serving the
    # unit it was just told to forget.
    "stale removal happens before daemon-reload" =
      occursBefore twoUnitsScript "Removing stale unit"
        "Reloading systemd daemon...";

    "a removal alone triggers the daemon-reload" =
      hasSubstring twoUnitsScript ''[ -n "$CHANGED_UNITS$REMOVED_UNITS" ]'';
  };

  stale-units-cover-pullmode = mkCheck "stale-units-cover-pullmode" {
    # pullMode's units are installed outside nixfleet.systemd.units, so they
    # have to be listed in the ledger explicitly or disabling pullMode leaves
    # the timer behind — the symptom that motivated this.
    "pull mode units are in the ledger while pull mode is on" =
      lib.subtractLists (ledgerUnits pullOnScript) [
        "nixfleet-pull.service"
        "nixfleet-pull.timer"
        "nixfleet-status.service"
      ] == [ ];

    "the status server unit is dropped from the ledger when it is off" =
      !(lib.elem "nixfleet-status.service" (
        ledgerUnits (ubuntuActivation [
          {
            nixfleet.pullMode = {
              enable = true;
              repoURL = "git@github.com:example/config.git";
            };
          }
        ])
      ));

    # The point of the whole change: with pullMode off these are absent from
    # the new ledger, so the previous generation's copy makes them stale and
    # step 7b deletes them.
    "no pull units in the ledger once pull mode is off" =
      lib.intersectLists (ledgerUnits pullOffScript) [
        "nixfleet-pull.service"
        "nixfleet-pull.timer"
        "nixfleet-status.service"
      ] == [ ];

    # The ledger starts empty, so a host that already carries orphaned pull
    # units has nothing to diff against. Their names are NixFleet's own, so
    # they are swept without the ledger — otherwise the hosts that actually
    # have the bug today would keep it.
    "retired pull units are candidates without a ledger" =
      hasSubstring pullOffScript ''STALE_CANDIDATES="nixfleet-pull.service nixfleet-pull.timer nixfleet-status.service"'';

    # ...and are not swept while pull mode is on, which would uninstall the
    # units step 10 just installed.
    "pull units are not candidates while pull mode is on" =
      hasSubstring pullOnScript ''STALE_CANDIDATES=""'';

    # Pull mode applies from inside nixfleet-pull.service, so a blanket
    # `disable --now` over stale units would have the script stop itself
    # halfway through turning pull mode off.
    "the unit this activation runs under is not stopped" =
      hasSubstring pullOffScript "SELF_UNIT=" && hasSubstring pullOffScript ''"$unit" = "$SELF_UNIT"'';
  };

  # Host configurations live in stigenai/nix-fleet-hosts (gti moved in
  # nix-fleet-hosts#295, all other hosts on 2026-12-20). This repo is the
  # program and must not grow host outputs again. Two repos applying one
  # host's config would race: whichever runs last wins.
  hosts-owned-by-nix-fleet-hosts = mkCheck "hosts-owned-by-nix-fleet-hosts" {
    "no nixfleetConfigurations here" = !(lib.elem "nixfleetConfigurations" flakeOutputNames);
    "no darwinConfigurations here" = !(lib.elem "darwinConfigurations" flakeOutputNames);
    "no installerConfigs here" = !(lib.elem "installerConfigs" flakeOutputNames);
  };

  hooks-preactivate-runs = mkCheck "hooks-preactivate-runs" {
    "preActivate body is compiled into the activation script" =
      hasSubstring preActivateScript "echo PRE_ACTIVATE_MARKER";

    "preActivate runs before the system profile is installed" =
      occursBefore preActivateScript "echo PRE_ACTIVATE_MARKER"
        ''nix-env --profile "$SYSTEM_LINK"'';

    "preActivate runs before systemd units are deployed" =
      occursBefore preActivateScript "echo PRE_ACTIVATE_MARKER"
        "Deploying systemd units...";

    "postActivate still runs, and after preActivate" =
      occursBefore preActivateScript "echo PRE_ACTIVATE_MARKER"
        "echo POST_ACTIVATE_MARKER";
  };

  control-plane-guard-takes-lock-first = mkCheck "control-plane-guard-takes-lock-first" {
    "the lock is taken before any other pre-activate hook" =
      occursBefore guardScript "nixfleet-cp-guard acquire"
        "echo OTHER_PRE_HOOK";

    "the lock is dropped after every other post-activate hook" =
      occursBefore guardScript "echo OTHER_POST_HOOK"
        "nixfleet-cp-guard release";

    "the member list is in the script" =
      !(hasSubstring guardText "@members@")
      && hasSubstring guardText "node-a=192.0.2.1 node-b=192.0.2.2 node-c=192.0.2.3";
  };

  control-plane-guard-behaviour = pkgs.runCommand "control-plane-guard-behaviour" { } ''
    bash ${../modules/control-plane-guard}/guard_test.sh
    touch $out
  '';

  profile-directory-before-profile = mkCheck "profile-directory-before-profile" {
    # nix-env --set fails when the directory is absent (first apply on a host).
    "the profile directory exists before nix-env sets the profile" = occursBefore (ubuntuActivation
      [ ]
    ) ''mkdir -p "$NIXFLEET_ROOT"'' ''nix-env --profile "$SYSTEM_LINK" --set'';
  };

  k0s-backup-behaviour =
    pkgs.runCommand "k0s-backup-behaviour"
      {
        nativeBuildInputs = [
          pkgs.age
          pkgs.hostname
        ];
      }
      ''
        bash ${../modules/k0s-backup}/backup_test.sh
        touch $out
      '';

  hyperscale-zfs-panic-halt = mkCheck "hyperscale-zfs-panic-halt" (
    let
      host = ubuntuConfig [
        ../modules/hyperscale.nix
        ../modules/k0s.nix
        { nixfleet.modules.hyperscale.enable = true; }
      ];
    in
    {
      "a ZFS assertion panics the kernel, from the boot and from the activation" =
        hasSubstring host.files."/etc/tmpfiles.d/nixfleet-spl-panic-halt.conf".text
          "spl_panic_halt - - - - 1"
        && hasSubstring host.hooks.postActivate "/sys/module/spl/parameters/spl_panic_halt";
    }
  );

  hyperscale-zfs-fix = mkCheck "hyperscale-zfs-fix" (
    let
      host =
        fix:
        (ubuntuConfig [
          ../modules/hyperscale.nix
          ../modules/k0s.nix
          {
            nixfleet.modules.hyperscale = {
              enable = true;
              zfsFix = fix;
            };
          }
        ]);
      unit = "nixfleet-zfs-fix.service";
    in
    {
      "off by default" = !((host false).systemd.units ? ${unit});
      "the service uses the installed script and patch" =
        hasSubstring (host true).systemd.units.${unit}.text
          "/usr/local/bin/nixfleet-zfs-fix /etc/nixfleet/zfs-free-children.patch"
        && (host true).files ? "/usr/local/bin/nixfleet-zfs-fix"
        && (host true).files ? "/etc/nixfleet/zfs-free-children.patch";
    }
  );

  hyperscale-scratch-controller = mkCheck "hyperscale-scratch-controller" (
    let
      host = hostWith 0;
      hostWith =
        ext4: forController:
        ubuntuConfig [
          ../modules/hyperscale.nix
          ../modules/k0s.nix
          {
            nixfleet.modules.hyperscale = {
              enable = true;
              scratchForController = forController;
              podsExt4GiB = ext4;
              scratchMirrors = [
                [
                  "/dev/disk/by-id/wwn-0xA"
                  "/dev/disk/by-id/wwn-0xB"
                ]
              ];
            };
          }
        ];
      pool = h: h.systemd.units."nixfleet-hyperscale-zpool.service".text;
      controller = pool (host true);
      dropIn = "/etc/systemd/system/k0scontroller.service.d/10-hyperscale-zpool.conf";
      dropInText = (host true).files.${dropIn}.text;
    in
    {
      "a controller never mounts scratch over /var/lib/k0s, which holds etcd" =
        hasSubstring controller "scratch none mirror" && !(hasSubstring controller "scratch /var/lib/k0s ");
      "a controller gets containerd on scratch, and refuses a directory with data" =
        hasSubstring controller "test ! -e /var/lib/k0s/containerd && zfs create -o mountpoint=/var/lib/k0s/containerd";
      "a controller gets the pod volumes on scratch, away from etcd" =
        hasSubstring controller "zfs create -o mountpoint=/var/lib/k0s/kubelet/pods scratch/pods";
      "scratch gets TRIM" = hasSubstring controller "zpool set autotrim=on scratch";
      "only throwaway data skips disk flushes" =
        hasSubstring controller "zfs set sync=disabled scratch/pods"
        && hasSubstring controller "zfs set sync=disabled scratch/containerd"
        && hasSubstring (pool (host false)) "zfs set sync=disabled scratch/pods\n"
        && !(hasSubstring (pool (host false)) "sync=disabled scratch\n");
      "podsExt4GiB puts the pod volumes on the ext4 volume and not on a dataset" =
        lib.all
          (
            c:
            hasSubstring (pool (hostWith 600 c)) "ExecStart=-/usr/local/bin/nixfleet-hyperscale-pods 600\n"
            && !(hasSubstring (pool (hostWith 600 c)) "scratch/pods")
            && !((host c).files ? "/usr/local/bin/nixfleet-hyperscale-pods")
          )
          [
            true
            false
          ];
      "a worker with pods in the top dataset still starts" =
        hasSubstring (pool (host false)) "ExecStart=-/bin/sh -c 'zfs list -H scratch/pods";
      "journald opens its files after the mount of /var/log" =
        hasSubstring
          (host false).files."/etc/systemd/system/systemd-journal-flush.service.d/10-zfs-mount.conf".text
          "After=zfs-mount.service";
      "a failed scratch pool does not stop etcd" =
        hasSubstring dropInText "Wants=nixfleet-hyperscale-zpool" && !(hasSubstring dropInText "Requires=");
      "a worker keeps scratch on /var/lib/k0s" =
        hasSubstring (pool (host false)) "scratch /var/lib/k0s mirror" && !((host false).files ? ${dropIn});
    }
  );

  hyperscale-linstor-luks = mkCheck "hyperscale-linstor-luks" (
    let
      host =
        encrypted:
        ubuntuConfig [
          ../modules/hyperscale.nix
          ../modules/k0s.nix
          {
            nixfleet.modules.hyperscale = {
              enable = true;
              linstorEncrypted = encrypted;
              linstorMirrors = [
                [
                  "/dev/disk/by-id/wwn-0xA"
                  "/dev/disk/by-id/wwn-0xB"
                ]
              ];
              scratchMirrors = [
                [
                  "/dev/disk/by-id/wwn-0xC"
                  "/dev/disk/by-id/wwn-0xD"
                ]
              ];
            };
          }
        ];
      pool = h: h.systemd.units."nixfleet-hyperscale-zpool.service".text;
      encrypted = pool (host true);
    in
    {
      "an encrypted pool uses only the LUKS devices" =
        hasSubstring encrypted "linstor none mirror /dev/mapper/linstor-wwn-0xA /dev/mapper/linstor-wwn-0xB"
        && !(hasSubstring encrypted "mirror /dev/disk/by-id/wwn-0xA");
      "the LUKS devices open before the pool, and scratch does not wait for them" =
        occursBefore encrypted "nixfleet-hyperscale-luks /dev/disk/by-id/wwn-0xA" "linstor none mirror"
        && occursBefore encrypted "scratch /var/lib/k0s mirror" "nixfleet-hyperscale-luks";
      "a blank partition is not refused because of its partition entry" =
        let
          inherit (host true) files;
          check = "blkid -p -o value -s TYPE -s PTTYPE";
        in
        hasSubstring files."/usr/local/bin/nixfleet-hyperscale-zpool".text check
        && hasSubstring files."/usr/local/bin/nixfleet-hyperscale-luks".text check;
      "the disks use AES-256 and SHA-512, not the cryptsetup defaults" =
        hasSubstring (host true).files."/usr/local/bin/nixfleet-hyperscale-luks".text
          "--cipher aes-xts-plain64 --key-size 512 --hash sha512";
      "the pool check knows both pools and runs from a timer" =
        hasSubstring (host true).systemd.units."nixfleet-zpool-health.service".text
          "nixfleet-zpool-health scratch linstor\n"
        && (host true).systemd.units."nixfleet-zpool-health.timer".enabled;
      "without the option, nothing changes for the disks" =
        hasSubstring (pool (host false)) "linstor none mirror /dev/disk/by-id/wwn-0xA"
        && !(hasSubstring (pool (host false)) "nixfleet-hyperscale-luks");
    }
  );

  kata-runtime = mkCheck "kata-runtime" (
    let
      modules = [
        ../modules/kata.nix
        { nixfleet.modules.kata.enable = true; }
      ];
      dropIn = (ubuntuConfig modules).files."/etc/k0s/containerd.d/kata.toml".text;
    in
    {
      "a privileged pod gets no host devices" =
        hasSubstring dropIn "privileged_without_host_devices = true";
      "/opt/kata exists before k0s reads the runtime file" =
        occursBefore (ubuntuActivation modules) "/opt/kata\n"
          "/etc/k0s/containerd.d/kata.toml";
    }
  );

  k0s-backup-units = mkCheck "k0s-backup-units" (
    let
      units =
        (ubuntuConfig [
          ../modules/k0s-backup.nix
          {
            nixfleet.k0sBackup = {
              enable = true;
              nfs = "192.0.2.10:/backup";
              recipients = [ "age1example" ];
              onCalendar = "*-*-* 10:00:00 UTC";
            };
          }
        ]).systemd.units;
    in
    {
      "the timer has the schedule and is enabled" =
        units."nixfleet-k0s-backup.timer".enabled
        && hasSubstring units."nixfleet-k0s-backup.timer".text "OnCalendar=*-*-* 10:00:00 UTC";
      "an apply does not start the backup itself" = !units."nixfleet-k0s-backup.service".enabled;
      "the NAS mount and the plain archive are private to the service" =
        hasSubstring units."nixfleet-k0s-backup.service".text "PrivateMounts=yes"
        && hasSubstring units."nixfleet-k0s-backup.service".text "PrivateTmp=yes";
    }
  );

  hooks-empty-by-default = mkCheck "hooks-empty-by-default" {
    # An unset hook must not emit a hook block at all. Guards against a fix
    # that logs "Running pre-activate hook..." on every host whether or not
    # one is declared. Matches the log line, not the step comment, which is
    # unconditional by design.
    "no pre-activate block when the hook is unset" =
      !(hasSubstring (ubuntuActivation [ ]) ''log "Running pre-activate hook..."'');

    "the pre-activate block is emitted when a hook is declared" =
      hasSubstring preActivateScript ''log "Running pre-activate hook..."'';
  };

  dolt-datadir-is-dolt-owned = mkCheck "dolt-datadir-is-dolt-owned" {
    # The declared directory chown/chmod must land on dolt:dolt 0750, not
    # root:root. This is Step 4; it runs on every apply, not just when
    # dolt-server restarts.
    "the directories step chowns dataDir to dolt:dolt" =
      hasSubstring doltActivation "chown dolt:dolt /srv/dolt";

    "the directories step chmods dataDir to 0750" = hasSubstring doltActivation "chmod 0750 /srv/dolt";

    "the directories step never leaves dataDir root:root" =
      !(hasSubstring doltActivation "chown root:root /srv/dolt");

    # useradd for "dolt" must run before Step 4 chowns to it, or the chown
    # targets a user that does not exist yet.
    "the dolt user is created before dataDir is chowned to it" =
      occursBefore doltActivation "Creating user: dolt"
        "chown dolt:dolt /srv/dolt";

    # The service-start repair stays: it fixes ownership of subdirectories
    # dolt itself creates under dataDir (each dolt database), which Step 4's
    # top-level chown does not reach.
    "dolt-server.service still repairs ownership on start" =
      occursBefore doltServerUnit "ExecStartPre=+/bin/chown -R dolt:dolt /srv/dolt"
        "sql-server --config /etc/dolt/server.yaml";
  };

  deepseek-v41-groups = mkCheck "deepseek-v41-groups" (
    let
      node = name: index: {
        inherit name index;
        hostname = "${name}-hw";
      };
      host =
        name: variant: nodes:
        (mkNixFleetConfiguration {
          system = "aarch64-linux";
          modules = [
            ../modules/deepseek-v41.nix
            {
              nixfleet.host = {
                inherit name;
                base = "dgx";
                addr = "192.0.2.10";
              };
              nixfleet.modules.deepseekV41 = {
                enable = true;
                inherit variant nodes;
              };
            }
          ];
        }).config.nixfleet;
      four = [
        (node "a" 13)
        (node "b" 11)
        (node "c" 14)
        (node "d" 12)
      ];
      two = [
        (node "e" 15)
        (node "f" 16)
      ];
      tp4 = host "a" "tp4" four;
      tp2 = host "e" "tp2" two;
      worker = host "f" "tp2" two;
      fleet = tp4.files."/home/deploy/fleet.conf".text;
      tp4Local = tp4.files."/home/deploy/src/ds41f-4x/scripts/local.sh".text;
      # The recipe stops if the two files do not name the same workers.
      sameWorker =
        key: rank: ip:
        hasSubstring tp4Local "${key}=deploy@${ip}\n"
        && hasSubstring fleet "RANK${rank}_SSH=deploy@${ip}\n";
    in
    {
      "local.sh and the fleet file have the same rank order" =
        sameWorker "WORKER" "1" "192.168.80.11"
        && sameWorker "WORKER2" "2" "192.168.80.14"
        && sameWorker "WORKER3" "3" "192.168.80.12";
      "rank 0 has no SSH line" = !(hasSubstring fleet "RANK0_SSH");
      "the tp4 unit waits for the LAN of the host" =
        hasSubstring tp4.systemd.units."dsv41-tp4.service".text
          ''" 192.0.2."'';
      "the tp2 head starts the model and has a watchdog" =
        tp2.systemd.units."dsv41-tp2.service".enabled && tp2.modules.modelWatchdog.probes ? dsv41-tp2;
      "a tp2 worker has docker access but no service" =
        worker.users.deploy.extraGroups == [ "docker" ]
        && !(lib.any (lib.hasPrefix "dsv41") (lib.attrNames worker.systemd.units));
    }
  );

  kairos-base-and-assertions = mkCheck "kairos-base-and-assertions" (
    let
      clean = kairosEval [ ];
      withPackages = kairosEval [ { nixfleet.apt.packages = [ "htop" ]; } ];
      withAbsent = kairosEval [ { nixfleet.apt.absent = [ "snapd" ]; } ];
      withHold = kairosEval [ { nixfleet.apt.hold = [ "linux-image-generic" ]; } ];
      failsAptAssertion =
        eval:
        lib.any (a: !a.assertion && hasSubstring a.message "nixfleet.apt") eval.config.assertions
        && !(builtins.tryEval (builtins.deepSeq eval.system.drvPath true)).success;
    in
    {
      "host.base accepts kairos" = clean.config.nixfleet.host.base == "kairos";
      "minimal kairos host passes all assertions and builds a system drv" =
        lib.all (a: a.assertion) clean.config.assertions
        && (builtins.tryEval (builtins.deepSeq clean.system.drvPath true)).success;
      "kairos rejects nixfleet.apt.packages" = failsAptAssertion withPackages;
      "kairos rejects nixfleet.apt.absent" = failsAptAssertion withAbsent;
      "kairos rejects nixfleet.apt.hold" = failsAptAssertion withHold;
    }
  );

  kairos-state-and-skip-apt = mkCheck "kairos-state-and-skip-apt" (
    let
      ubuntuWithApt = ubuntuActivation [ { nixfleet.apt.packages = [ "htop" ]; } ];
    in
    {
      "kairos activation records base = kairos in state.json" =
        hasSubstring kairosScript ''"base": "kairos"'' && !(hasSubstring kairosScript ''"base": "ubuntu"'');
      "ubuntu activation keeps base = ubuntu in state.json" = hasSubstring (ubuntuActivation
        [ ]
      ) ''"base": "ubuntu"'';
      "kairos activation skips Step 9b apt reconciliation" =
        !(hasSubstring kairosScript "Reconciling declarative apt packages...")
        && !(hasSubstring kairosScript "apt-get")
        && !(hasSubstring kairosScript "apt-mark");
      "ubuntu activation still reconciles declarative apt packages" =
        hasSubstring ubuntuWithApt "Reconciling declarative apt packages...";
    }
  );

  kairos-boot-secrets-unit = mkCheck "kairos-boot-secrets-unit" (
    let
      kairosUnits = (kairosConfig [ ]).systemd.units;
      ubuntuUnits = (ubuntuConfig [ ]).systemd.units;
      bootUnit = kairosUnits."nixfleet-boot-secrets.service";
    in
    {
      "kairos emits nixfleet-boot-secrets.service enabled by default" =
        kairosUnits ? "nixfleet-boot-secrets.service" && bootUnit.enabled;
      "kairos boot-secrets unit orders after local-fs and before k0s units" =
        hasSubstring bootUnit.text "After=local-fs.target"
        && hasSubstring bootUnit.text "Before=k0sworker.service k0scontroller.service"
        && hasSubstring bootUnit.text "WantedBy=multi-user.target"
        && hasSubstring bootUnit.text "Type=oneshot"
        && hasSubstring bootUnit.text "RemainAfterExit=yes";
      "kairos boot-secrets unit is recorded in the managed-units ledger" =
        lib.elem "nixfleet-boot-secrets.service" (ledgerUnits kairosScript);
      "ubuntu hosts do not emit nixfleet-boot-secrets.service or alter ledger" =
        !(ubuntuUnits ? "nixfleet-boot-secrets.service")
        && !(lib.elem "nixfleet-boot-secrets.service" (ledgerUnits (ubuntuActivation [ ])));
    }
  );

  kairos-boot-secrets-script =
    let
      mkScriptHost =
        mode:
        mkNixFleetConfiguration {
          system = pkgs.stdenv.hostPlatform.system;
          modules = [
            {
              nixfleet.host = {
                name = "test-kairos";
                base = "kairos";
                addr = "127.0.0.1";
              };
              nixfleet.secrets.mode = mode;
            }
          ];
        };
      sshScript = (mkScriptHost "ssh-host-key").config.nixfleet.ubuntu.system.bootSecretsScript;
      ageScript = (mkScriptHost "age-key").config.nixfleet.ubuntu.system.bootSecretsScript;
    in
    assert sshScript != null && ageScript != null;
    pkgs.runCommand "check-kairos-boot-secrets-script"
      {
        nativeBuildInputs = [
          pkgs.age
          pkgs.bash
          pkgs.coreutils
          pkgs.jq
          pkgs.openssh
          pkgs.ssh-to-age
        ];
      }
      ''
        bash -n ${sshScript}
        bash -n ${ageScript}
        grep -q 'chmod 0711' ${sshScript}
        if grep -q 'chmod 0700' ${sshScript}; then
          echo "unexpected 0700 secrets dir mode in bootSecretsScript" >&2
          exit 1
        fi

        mkdir -p sys-age/secrets sys-ssh/secrets bin
        cat > bin/chown <<'EOF'
        #!/bin/sh
        exit 0
        EOF
        chmod +x bin/chown

        # Exercise age-key mode
        age-keygen -o key.txt 2>pub.txt
        PUB_AGE=$(grep -oE 'age1[0-9a-z]+' pub.txt)
        printf 'top-secret-token\n' | age -r "$PUB_AGE" -o sys-age/secrets/api-token.age
        cat > sys-age/secrets.json <<EOF
        {
          "api-token": {
            "path": "$PWD/run-age/api-token",
            "mode": "0400",
            "owner": "root",
            "group": "root"
          }
        }
        EOF

        PATH="$PWD/bin:$PATH" \
          NIXFLEET_SYSTEM_LINK="$PWD/sys-age" \
          NIXFLEET_SECRETS_DIR="$PWD/run-age" \
          NIXFLEET_AGE_KEY="$PWD/key.txt" \
          ${ageScript}

        test "$(stat -c '%a' "$PWD/run-age")" = "711"
        test "$(stat -c '%a' "$PWD/run-age/api-token")" = "400"
        test "$(cat "$PWD/run-age/api-token")" = "top-secret-token"
        test -z "$(find "$PWD/run-age" -name '.*' -print)"

        # Exercise ssh-host-key mode
        ssh-keygen -t ed25519 -N "" -f ssh_host_ed25519_key -q
        PUB_SSH=$(ssh-to-age < ssh_host_ed25519_key.pub)
        printf 'ssh-derived-secret\n' | age -r "$PUB_SSH" -o sys-ssh/secrets/node-key.age
        cat > sys-ssh/secrets.json <<EOF
        {
          "node-key": {
            "path": "$PWD/run-ssh/node-key",
            "mode": "0440",
            "owner": "root",
            "group": "root"
          }
        }
        EOF

        PATH="$PWD/bin:$PATH" \
          NIXFLEET_SYSTEM_LINK="$PWD/sys-ssh" \
          NIXFLEET_SECRETS_DIR="$PWD/run-ssh" \
          NIXFLEET_SSH_HOST_KEY="$PWD/ssh_host_ed25519_key" \
          ${sshScript}

        test "$(stat -c '%a' "$PWD/run-ssh")" = "711"
        test "$(stat -c '%a' "$PWD/run-ssh/node-key")" = "440"
        test "$(cat "$PWD/run-ssh/node-key")" = "ssh-derived-secret"
        test -z "$(find "$PWD/run-ssh" -name '.*' -print)"

        touch "$out"
      '';
}
