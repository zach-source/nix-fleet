# DeepSeek-V4.1-Flash-1214 on DGX Sparks, from the MiaAI-Lab recipes.
#
#   tp4   four Sparks, native FP8/FP4 weights, dsgx10 engine
#   tp2   two Sparks, EXL3 2.92 bpw weights, TensorFold in Docker
#
# Declare the same `nodes` list on each Spark of the group. The first node is
# rank 0: it gets the recipe, the settings, the service and `dsv41-install`,
# and it serves :8888. start.sh starts the other ranks over SSH.
#
# Weights, binaries and images are too large for the Nix store. Run
# `dsv41-install` one time on rank 0 to get them (docs/deepseek-v41.md).
{
  config,
  lib,
  ...
}:

let
  cfg = config.nixfleet.modules.deepseekV41;
  home = "/home/${cfg.user}";
  isTp4 = cfg.variant == "tp4";
  unit = "dsv41-${cfg.variant}.service";

  # Pinned together: a recipe, its weights and the settings that work with it.
  # The tp4 recipe pins its own weight revision, and both pin Engram.
  recipe =
    {
      tp4 = {
        url = "https://github.com/MiaAI-Lab/DeepSeek-V4.1-Flash-1214-4x-DGX-Sparks.git";
        rev = "b338f887fa36a5d562d135f04c4b956a63e9d636"; # v1.6
        dir = "${home}/src/ds41f-4x";
      };
      tp2 = {
        url = "https://github.com/MiaAI-Lab/DeepSeek-V4.1-Flash-1214-2x-DGX-Sparks.git";
        rev = "f0e2a372bf9687d762f57b947834fbf6ce3ebeba";
        dir = "${home}/src/dsv41";
      };
    }
    .${cfg.variant};

  modelRepo = "Mia-AiLab/DeepSeek-V4.1-Flash-1214-EXL3-v3-2.9bpw";
  modelRevision = "deadcf390b3057d7d4b359ba26dc42fb9a071635";
  modelDir = "${home}/models/hf/${baseNameOf modelRepo}";

  head = lib.head cfg.nodes;
  workers = lib.tail cfg.nodes;
  isHead = config.nixfleet.host.name == head.name;
  ip = rail: node: "${lib.elemAt cfg.fabricSubnets rail}.${toString node.index}";
  ssh = node: "${cfg.user}@${ip 0 node}";

  defaults =
    if isTp4 then
      {
        WORKER = ssh (lib.elemAt workers 0);
        WORKER2 = ssh (lib.elemAt workers 1);
        WORKER3 = ssh (lib.elemAt workers 2);
        PORT = "8888";
        API_KEY_FILE = "none";
        LISTEN_ADDRS = "auto";
        MAX_CTX = "1048576";
        SLOTS = "16";
        BIG_SLOTS = "16";
        VISION = "0"; # The host has no PyTorch with CUDA.
      }
    else
      {
        WORKER = ssh (lib.head workers);
        MODEL_DIR = modelDir;
        WORKER_MODEL_DIR = modelDir;
        HF_CACHE = "${home}/.cache/huggingface";
        VISION = "0"; # Vision on rank 0 leaves the KV pool 0.5 GiB short.
      };

  # One cable for each Spark, so the next and the previous rank use one port.
  fleetFile = lib.concatStringsSep "\n" (
    [
      "# Managed by NixFleet: modules/deepseek-v41.nix (do not edit)."
      "NEXT_DEV0=rocep1s0f0"
      "NEXT_DEV1=roceP2p1s0f0"
      "PREV_DEV0=rocep1s0f0"
      "PREV_DEV1=roceP2p1s0f0"
      "GID_INDEX=3"
      "BIN_DIR=~/dsgb10/bin"
      "LOG_DIR=~/dsgb10/logs"
      "SERVICE_DIR=~/dsgb10/service"
      "RING_LOCK=${home}/dsgb10/ring.lock"
    ]
    ++ lib.concatLists (
      lib.imap0 (
        rank: node:
        map (line: "RANK${toString rank}_${line}") (
          [
            "NAME=${node.name}"
            "HOSTNAME=${node.hostname}"
          ]
          ++ lib.optional (rank != 0) "SSH=${ssh node}"
          ++ [
            "NEXT_IP0=${ip 0 node}"
            "NEXT_IP1=${ip 1 node}"
            "PREV_IP0=${ip 0 node}"
            "PREV_IP1=${ip 1 node}"
            "WEIGHTS=~/dsgb10/weights/rank${toString rank}.dsw"
            "HASHMAP=~/dsgb10/engram/engram_hashmap.bin"
            "ENGRAM=~/dsgb10/engram"
            "ENGRAM_READ_BATCH=1"
            "SPILL=~/dsgb10/spill"
          ]
        )
      ) cfg.nodes
    )
    ++ [ "" ]
  );

  installEnv = ''
    # Managed by NixFleet: modules/deepseek-v41.nix (do not edit).
    ${lib.toShellVars {
      VARIANT = cfg.variant;
      MODEL_USER = cfg.user;
      RECIPE_DIR = recipe.dir;
      RECIPE_REV = recipe.rev;
      UNIT = unit;
      WORKERS = map ssh workers;
      TOOLS = [
        "git"
        "python3"
        "rsync"
      ]
      ++ (
        if isTp4 then
          [
            "cargo"
            "cmake"
            "g++"
            "nvcc"
          ]
        else
          [ "docker" ]
      );
      APT_PACKAGES = [
        "git"
        "python3-venv"
        "rsync"
      ]
      ++ lib.optionals isTp4 [
        "cargo-1.97"
        "rustc-1.97"
        "cmake"
        "g++"
        "libibverbs-dev"
        "ibverbs-utils"
      ];
      MODEL_REPO = modelRepo;
      MODEL_REVISION = modelRevision;
      MODEL_DIR = modelDir;
    }}
  '';

  owned = text: {
    mode = "0644";
    owner = cfg.user;
    group = cfg.user;
    inherit text;
  };
  script = path: {
    mode = "0755";
    owner = "root";
    group = "root";
    text = builtins.readFile path;
  };

  lanPrefix = lib.concatStringsSep "." (lib.take 3 (lib.splitString "." config.nixfleet.host.addr));

  tp4Unit = ''
    [Unit]
    Description=DeepSeek-V4.1-Flash-1214, TP=4 (:8888)
    After=network-online.target gpu-clock-lock.service dsv41-recipe.service
    Wants=network-online.target gpu-clock-lock.service dsv41-recipe.service
    # Skip the start until dsv41-install made the rank 0 weights.
    ConditionPathExists=${home}/dsgb10/weights/ds41f-1214/rank0.manifest
    # TP=4 needs all four Sparks. Try again until the last one is back.
    StartLimitIntervalSec=0

    [Service]
    Type=exec
    User=${cfg.user}
    Group=${cfg.user}
    WorkingDirectory=${recipe.dir}
    Environment=HOME=${home}
    Environment=PATH=/usr/lib/rust-1.97/bin:${home}/.local/bin:/usr/local/cuda/bin:/usr/local/bin:/usr/bin:/bin
    Environment=AUTO_DOWNLOAD=0
    Environment=RECIPE=${recipe.dir}
    # RoCE registers all GPU memory.
    LimitMEMLOCK=infinity
    # start.sh leaves a detached supervisor in this cgroup. On SIGTERM,
    # dsv41-tp4-run stops it and the worker ranks with stop.sh.
    KillMode=process
    # network-online.target does not wait for DHCP on DGX OS. start.sh picks its
    # listen addresses at start (LISTEN_ADDRS=auto), so without this wait it
    # misses the LAN address and the gateway cannot connect.
    ExecStartPre=/usr/bin/timeout 180 /bin/sh -c 'until ip -4 -o addr show scope global | grep -qF " ${lanPrefix}."; do sleep 2; done'
    # Runs start.sh, then follows /health.
    ExecStart=/usr/local/bin/dsv41-tp4-run
    Restart=on-failure
    RestartSec=60
    # The address wait above, at most 180 s. dsv41-tp4-run limits start.sh.
    TimeoutStartSec=240
    TimeoutStopSec=180

    [Install]
    WantedBy=multi-user.target
  '';

  tp2Unit = ''
    [Unit]
    Description=DeepSeek-V4.1-Flash-1214 EXL3, TP=2 (:8888)
    After=docker.service network-online.target dsv41-recipe.service
    Requires=docker.service
    Wants=network-online.target dsv41-recipe.service
    # Skip the start until dsv41-install made the runtime assets.
    ConditionPathExistsGlob=${home}/.cache/dsv41-tensorfold/assets-*
    # TP=2 needs both Sparks. Try again until rank 1 is back.
    StartLimitIntervalSec=0

    [Service]
    Type=simple
    User=${cfg.user}
    Group=${cfg.user}
    WorkingDirectory=${recipe.dir}
    Environment=HOME=${home}
    Environment=PATH=${home}/.local/bin:/usr/local/bin:/usr/bin:/bin
    # FOREGROUND=1 keeps start.sh on the rank 0 logs. Thus systemd sees a crash.
    Environment=FOREGROUND=1 PREPARE=0
    LimitMEMLOCK=infinity
    ExecStart=${recipe.dir}/start.sh
    ExecStop=${recipe.dir}/stop.sh
    Restart=on-failure
    RestartSec=60
    TimeoutStopSec=120

    [Install]
    WantedBy=multi-user.target
  '';
in
{
  imports = [ ./model-watchdog.nix ];

  options.nixfleet.modules.deepseekV41 = {
    enable = lib.mkEnableOption "DeepSeek-V4.1-Flash-1214 on a group of DGX Sparks";

    variant = lib.mkOption {
      type = lib.types.enum [
        "tp4"
        "tp2"
      ];
      description = "tp4 uses four Sparks, tp2 uses two.";
    };

    nodes = lib.mkOption {
      type = lib.types.listOf (
        lib.types.submodule {
          options = {
            name = lib.mkOption {
              type = lib.types.str;
              description = "The nixfleet.host.name of the Spark.";
            };
            hostname = lib.mkOption {
              type = lib.types.str;
              description = "The output of `hostname` on the Spark. The tp4 recipe compares it.";
            };
            index = lib.mkOption {
              type = lib.types.int;
              description = "Last octet on the fabric (nixfleet.modules.dgxSparkCluster.nodeIndex).";
            };
          };
        }
      );
      description = ''
        The Sparks of the group in rank order. In a tp4 group, a Spark needs the
        weight file of its rank: run dsv41-install again after a new order.
      '';
    };

    fabricSubnets = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [
        "192.168.80"
        "192.168.81"
      ];
      description = "The /24 prefixes of the two RoCE rails (rocep1s0f0, roceP2p1s0f0).";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "deploy";
      description = "User that owns the recipe and the weights and runs the model.";
    };

    autoStart = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = "Start the model at boot.";
    };

    settings = lib.mkOption {
      type = lib.types.attrsOf lib.types.str;
      default = { };
      description = ''
        Changes to the recipe's scripts/local.sh. scripts/config.sh in the recipe
        lists the keys. A change here does not restart the model, because a load
        takes 5 to 15 minutes. Restart ${"dsv41-<variant>.service"} yourself.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = lib.length cfg.nodes == (if isTp4 then 4 else 2);
        message = "nixfleet.modules.deepseekV41: ${cfg.variant} needs exactly ${if isTp4 then "4" else "2"} nodes.";
      }
      {
        assertion = lib.any (n: n.name == config.nixfleet.host.name) cfg.nodes;
        message = "nixfleet.modules.deepseekV41: ${config.nixfleet.host.name} is not in nodes.";
      }
    ];

    # The tp2 start.sh runs docker on both ranks as this user.
    nixfleet.users.${cfg.user}.extraGroups = lib.optional (!isTp4) "docker";

    nixfleet.directories = lib.optionalAttrs isHead (
      lib.genAttrs
        [
          "${home}/src"
          recipe.dir
          "${recipe.dir}/scripts"
        ]
        (_: {
          mode = "0755";
          owner = cfg.user;
          group = cfg.user;
        })
    );

    nixfleet.files = lib.optionalAttrs isHead (
      {
        # In the recipe's .gitignore, so the checkout stays clean.
        "${recipe.dir}/scripts/local.sh" = owned ''
          # Managed by NixFleet: modules/deepseek-v41.nix (do not edit).
          ${lib.toShellVars (defaults // cfg.settings)}
        '';
        "/etc/nixfleet/dsv41.env" = owned installEnv;
        "/usr/local/bin/dsv41-install" = script ./deepseek-v41/install.sh;
      }
      // lib.optionalAttrs isTp4 {
        "${home}/fleet.conf" = owned fleetFile;
        "/usr/local/bin/dsv41-tp4-run" = script ./deepseek-v41/tp4-run.sh;
      }
    );

    nixfleet.systemd.units = lib.optionalAttrs isHead {
      # Not a clone: the folder already holds scripts/local.sh. If the commit is
      # there, this does not use the network.
      "dsv41-recipe.service" = {
        enabled = true;
        text = ''
          [Unit]
          Description=Check out the DeepSeek-V4.1 recipe at ${recipe.rev}
          After=network-online.target
          Wants=network-online.target

          [Service]
          Type=oneshot
          RemainAfterExit=yes
          User=${cfg.user}
          WorkingDirectory=${recipe.dir}
          ExecStart=/bin/bash -euc '\
            test -d .git || git init -q; \
            if [ "$(git rev-parse HEAD 2>/dev/null || true)" != ${recipe.rev} ]; then \
              git fetch -q --depth 1 ${recipe.url} ${recipe.rev}; \
              git checkout -q --detach ${recipe.rev}; \
            fi'

          [Install]
          WantedBy=multi-user.target
        '';
      };
      ${unit} = {
        enabled = cfg.autoStart;
        text = if isTp4 then tp4Unit else tp2Unit;
      };
    };

    # tp4 has its own check: dsv41-tp4-run follows /health.
    nixfleet.modules.modelWatchdog.probes = lib.optionalAttrs (isHead && !isTp4) {
      dsv41-tp2 = {
        url = "http://127.0.0.1:8888/health";
        inherit unit;
        graceSec = 2400;
      };
    };

    nixfleet.healthChecks = lib.optionalAttrs isHead {
      dsv41-recipe-pinned = {
        type = "command";
        command = "test \"$(git -c safe.directory=${recipe.dir} -C ${recipe.dir} rev-parse HEAD)\" = ${recipe.rev}";
        timeout = 10;
      };
    };
  };
}
