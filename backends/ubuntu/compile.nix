# Ubuntu Backend Compiler
# Transforms NixFleet intent modules into deployable Ubuntu artifacts
{
  pkgs,
  lib,
  config,
  ...
}:

with lib;

let
  cfg = config.nixfleet;

  # Collect failed assertions
  failedAssertions = filter (a: !a.assertion) config.assertions;

  # Build assertion error message
  assertionMessage = concatMapStringsSep "\n" (a: "- ${a.message}") failedAssertions;

  # Check assertions - this will fail evaluation if any assertions fail
  assertionsCheck =
    if failedAssertions != [ ] then
      throw ''

        NixFleet configuration failed with ${toString (length failedAssertions)} assertion(s):

        ${assertionMessage}

        Fix the above issues and try again.
      ''
    else
      true;

  # Emit warnings during evaluation
  warningsCheck =
    if config.warnings != [ ] then
      builtins.trace ''

        NixFleet configuration warnings:
        ${concatMapStringsSep "\n" (w: "- ${w}") config.warnings}
      '' true
    else
      true;

  # Force evaluation of assertions and warnings
  checksPass = assertionsCheck && warningsCheck;

  # Build the packages profile
  packagesProfile = pkgs.buildEnv {
    name = "nixfleet-packages";
    paths = cfg.packages;
    extraOutputsToInstall = [
      "man"
      "doc"
      "info"
    ];
  };

  # Generate /etc payload
  etcPayload = pkgs.runCommand "nixfleet-etc" { } ''
    mkdir -p $out

    ${concatStringsSep "\n" (
      mapAttrsToList (
        path: fileCfg:
        let
          # Determine content source
          content =
            if fileCfg.text != null then
              pkgs.writeText (baseNameOf path) fileCfg.text
            else if fileCfg.source != null then
              fileCfg.source
            else
              throw "File ${path} must have either 'text' or 'source'";

          # Create directory structure and copy file
          dir = dirOf path;
        in
        ''
          mkdir -p $out${dir}
          cp ${content} $out${path}
        ''
      ) cfg.files
    )}
  '';

  # Generate file metadata JSON for activation script
  fileMetadata = builtins.toJSON (
    mapAttrs (path: fileCfg: {
      mode = fileCfg.mode;
      owner = fileCfg.owner;
      group = fileCfg.group;
      restartUnits = fileCfg.restartUnits;
    }) cfg.files
  );

  managedFiles = import ../../lib/managed-files.nix {
    inherit lib pkgs;
    files = cfg.files;
  };

  # Generate systemd units
  unitsDir = pkgs.runCommand "nixfleet-units" { } ''
    mkdir -p $out

    ${concatStringsSep "\n" (
      mapAttrsToList (name: unitCfg: ''
        cat > $out/${name} << 'UNIT_EOF'
        ${unitCfg.text}
        UNIT_EOF
      '') cfg.systemd.units
    )}
  '';

  # Generate units metadata JSON
  unitsMetadata = builtins.toJSON (
    mapAttrs (name: unitCfg: { enabled = unitCfg.enabled; }) cfg.systemd.units
  );

  # Generate users JSON
  usersData = builtins.toJSON (
    mapAttrs (name: userCfg: {
      system = userCfg.system;
      uid = userCfg.uid;
      group = userCfg.group;
      extraGroups = userCfg.extraGroups;
      home = userCfg.home;
      createHome = userCfg.createHome;
      shell = userCfg.shell;
      description = userCfg.description;
    }) cfg.users
  );

  # Generate groups JSON
  groupsData = builtins.toJSON (
    mapAttrs (name: groupCfg: {
      gid = groupCfg.gid;
      system = groupCfg.system;
    }) cfg.groups
  );

  # Generate directories JSON
  directoriesData = builtins.toJSON (
    mapAttrs (path: dirCfg: {
      mode = dirCfg.mode;
      owner = dirCfg.owner;
      group = dirCfg.group;
    }) cfg.directories
  );

  # Generate health checks JSON
  # Write a JSON blob to the store rather than interpolating it into the
  # builder script.
  #
  # These were `echo '<json>' > $out/x.json`, which breaks the moment any value
  # contains a single quote: it closes the shell string early and the remainder
  # is parsed as code. A DGX health check of the form
  #
  #   test "$(ibdev2netdev | grep -c '(Up)')" -ge 2
  #
  # produced `syntax error near unexpected token '('` at build time — the config
  # was fine, the quoting was not. writeJSON sidesteps shell quoting entirely.
  writeJSON = name: data: pkgs.writeText name data;

  healthChecksData = builtins.toJSON cfg.healthChecks;

  # Declarative apt package state (Ubuntu native packages; skipped on immutable Kairos)
  isKairos = cfg.host.base == "kairos";
  aptData = builtins.toJSON {
    inherit (cfg.apt) packages absent hold;
  };
  aptManaged = !isKairos && (cfg.apt.packages != [ ] || cfg.apt.absent != [ ] || cfg.apt.hold != [ ]);

  # Generate secrets payload (encrypted .age files)
  secretsPayload = pkgs.runCommand "nixfleet-secrets" { } ''
    mkdir -p $out

    ${concatStringsSep "\n" (
      mapAttrsToList (name: secretCfg: ''
        cp ${secretCfg.source} $out/${name}.age
      '') cfg.secrets.items
    )}
  '';

  # Generate secrets metadata JSON
  secretsMetadata = builtins.toJSON (
    mapAttrs (name: secretCfg: {
      path = secretCfg.path;
      owner = secretCfg.owner;
      group = secretCfg.group;
      mode = secretCfg.mode;
      restartUnits = secretCfg.restartUnits;
    }) cfg.secrets.items
  );

  # Pull mode configuration
  pullCfg = cfg.pullMode;
  pullModeEnabled = pullCfg.enable;
  statusServerEnabled = pullModeEnabled && pullCfg.statusServer.enable;

  # Every unit this generation puts in /etc/systemd/system, declared and
  # otherwise. Activation writes this list to $NIXFLEET_STATE/managed-units and
  # diffs the previous generation's copy against it to find units to remove.
  #
  # Pull mode's units have to be listed here explicitly: they are installed in
  # step 10 rather than declared in nixfleet.systemd.units, so without them
  # turning pullMode off would leave nixfleet-pull.timer behind, firing every
  # 15 minutes against a config that no longer wants it.
  managedUnits =
    attrNames cfg.systemd.units
    ++ optionals pullModeEnabled [
      "nixfleet-pull.service"
      "nixfleet-pull.timer"
    ]
    ++ optional statusServerEnabled "nixfleet-status.service";

  # Units NixFleet installs under fixed names of its own choosing. Any of these
  # that this generation does not declare can be removed without consulting the
  # ledger: nothing else on the host can plausibly own a file called
  # nixfleet-pull.timer, so there is no third-party unit to delete by mistake.
  #
  # Worth special-casing because the ledger necessarily starts empty. Hosts
  # that already carry orphaned pull units — the ones that were failing every
  # 15 minutes — have no previous ledger to diff against, so without this they
  # would keep them.
  nixfleetOwnedUnits = [
    "nixfleet-pull.service"
    "nixfleet-pull.timer"
    "nixfleet-status.service"
  ];

  # Generate pull script (only when pull mode is enabled)
  pullScript = pkgs.writeShellScript "nixfleet-pull" ''
    #!/bin/bash
    # NixFleet Pull Mode Script - Self-Updating
    # Generated by nixfleet nix module
    # Version: ${manifestHash}

    set -euo pipefail

    # Ensure nix is in PATH (for manual runs outside systemd)
    export PATH="/nix/var/nix/profiles/default/bin:/nix/var/nix/profiles/nixfleet/system/bin:$PATH"

    REPO_PATH="${pullCfg.repoPath}"
    HOST_NAME="${cfg.host.name}"
    BRANCH="${pullCfg.branch}"
    LOG_FILE="/var/log/nixfleet/pull.log"
    LOCK_FILE="/var/run/nixfleet-pull.lock"
    SCRIPT_PATH="/usr/local/bin/nixfleet-pull"
    ${optionalString (pullCfg.webhook.url != null) ''WEBHOOK_URL="${pullCfg.webhook.url}"''}
    ${optionalString (pullCfg.webhook.secret != null) ''WEBHOOK_SECRET="${pullCfg.webhook.secret}"''}
    ${optionalString pullCfg.homeManager.enable ''
      # Home-manager configuration
      HM_ENABLED=true
      HM_USER="${pullCfg.homeManager.user}"
      HM_DOTFILES_PATH="${pullCfg.homeManager.dotfilesPath}"
      HM_BRANCH="${pullCfg.homeManager.branch}"
      HM_SSH_KEY="${pullCfg.homeManager.sshKeyPath}"
      HM_CONFIG_NAME="${pullCfg.homeManager.configName}"
    ''}
    ${optionalString (!pullCfg.homeManager.enable) ''
      HM_ENABLED=false
    ''}

    log() {
        echo "$(date -Iseconds) $*" | tee -a "$LOG_FILE"
    }

    notify() {
        local status="$1"
        local message="$2"
        ${optionalString (pullCfg.webhook.url != null) ''
          local payload="{\"host\":\"$HOST_NAME\",\"status\":\"$status\",\"message\":\"$message\",\"timestamp\":\"$(date -Iseconds)\"}"
          ${optionalString (pullCfg.webhook.secret != null || pullCfg.webhook.secretFile != null) ''
            ${
              if pullCfg.webhook.secretFile != null then
                ''
                  local signature
                  signature=$(printf '%s' "$payload" | nixfleet pull-mode webhook-signature --secret-file ${escapeShellArg pullCfg.webhook.secretFile}) || return 1
                ''
              else
                ''
                  local signature=$(echo -n "$payload" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" | awk '{print $2}')
                ''
            }
            curl -s -X POST "$WEBHOOK_URL" \
                -H "Content-Type: application/json" \
                -H "X-NixFleet-Signature: sha256=$signature" \
                -d "$payload" || true
          ''}
          ${optionalString (pullCfg.webhook.secret == null && pullCfg.webhook.secretFile == null) ''
            curl -s -X POST "$WEBHOOK_URL" \
                -H "Content-Type: application/json" \
                -d "$payload" || true
          ''}
        ''}
    }

    # Keep the lock inode stable; closing fd 200 releases flock.

    # Acquire lock
    exec 200>"$LOCK_FILE"
    if ! flock -n 200; then
        log "ERROR: Another pull operation is in progress"
        exit 1
    fi

    log "Starting NixFleet pull for $HOST_NAME"
    notify "started" "Pull operation started"

    # Track what changed
    NIXFLEET_CHANGED=false
    DOTFILES_CHANGED=false

    # Check NixFleet repo for changes
    cd "$REPO_PATH"
    OLD_COMMIT=$(git rev-parse HEAD)
    log "NixFleet current commit: $OLD_COMMIT"

    git fetch origin "$BRANCH" 2>&1 | tee -a "$LOG_FILE"
    NEW_COMMIT=$(git rev-parse "origin/$BRANCH")

    APPLIED_COMMIT="$OLD_COMMIT"
    ${optionalString pullCfg.retryFailedApply ''
      APPLIED_FILE="$REPO_PATH/.git/nixfleet-last-applied-$HOST_NAME"
      APPLIED_COMMIT=$(cat "$APPLIED_FILE" 2>/dev/null || true)
    ''}
    if [ "$APPLIED_COMMIT" != "$NEW_COMMIT" ]; then
        log "NixFleet: new commit available: $NEW_COMMIT"
        NIXFLEET_CHANGED=true
    fi

    # Check dotfiles repo for changes (if home-manager enabled)
    if [ "$HM_ENABLED" = "true" ] && [ -d "$HM_DOTFILES_PATH/.git" ]; then
        log "Checking dotfiles for changes..."
        OLD_DOTFILES=$(cd "$HM_DOTFILES_PATH" && git rev-parse HEAD)
        log "Dotfiles current commit: $OLD_DOTFILES"

        # Fetch as root with deploy key, then compare
        if [ -n "$HM_SSH_KEY" ] && [ -f "$HM_SSH_KEY" ]; then
            GIT_SSH_COMMAND="ssh -i $HM_SSH_KEY -o IdentitiesOnly=yes -o ControlPath=none -o StrictHostKeyChecking=accept-new" \
                git -C "$HM_DOTFILES_PATH" fetch origin "$HM_BRANCH" 2>&1 | tee -a "$LOG_FILE"
        else
            sudo -u "$HM_USER" git -C "$HM_DOTFILES_PATH" fetch origin "$HM_BRANCH" 2>&1 | tee -a "$LOG_FILE"
        fi

        NEW_DOTFILES=$(cd "$HM_DOTFILES_PATH" && git rev-parse "origin/$HM_BRANCH")

        if [ "$OLD_DOTFILES" != "$NEW_DOTFILES" ]; then
            log "Dotfiles: new commit available: $NEW_DOTFILES"
            DOTFILES_CHANGED=true
        fi
    fi

    # Exit early if nothing changed
    if [ "$NIXFLEET_CHANGED" = "false" ] && [ "$DOTFILES_CHANGED" = "false" ]; then
        log "No changes detected in any repo, skipping apply"
        notify "success" "No changes detected"
        exit 0
    fi

    # Apply NixFleet changes if needed
    if [ "$NIXFLEET_CHANGED" = "true" ]; then
        log "Updating NixFleet repo..."
        git reset --hard "origin/$BRANCH" 2>&1 | tee -a "$LOG_FILE"

        # Build and apply configuration
        log "Building configuration for $HOST_NAME..."
        if ! NIXPKGS_ALLOW_UNFREE=1 nix build ".#nixfleetConfigurations.$HOST_NAME.system" --no-link --impure 2>&1 | tee -a "$LOG_FILE"; then
            log "ERROR: Build failed"
            notify "failed" "Build failed for commit $NEW_COMMIT"
            git reset --hard "$OLD_COMMIT"
            exit 1
        fi

        SYSTEM_PATH=$(NIXPKGS_ALLOW_UNFREE=1 nix path-info ".#nixfleetConfigurations.$HOST_NAME.system" --impure)
        log "System path: $SYSTEM_PATH"

        # Self-update: Check if pull script changed
        if [ -f "$SYSTEM_PATH/bin/nixfleet-pull" ]; then
            if ! cmp -s "$SYSTEM_PATH/bin/nixfleet-pull" "$SCRIPT_PATH" 2>/dev/null; then
                log "Self-update: Installing new version of nixfleet-pull script"
                cp "$SYSTEM_PATH/bin/nixfleet-pull" "$SCRIPT_PATH"
                chmod +x "$SCRIPT_PATH"
            fi
        fi

        # Self-update: Check if systemd units changed
        for unit in nixfleet-pull.service nixfleet-pull.timer; do
            if [ -f "$SYSTEM_PATH/pull-mode/$unit" ]; then
                if ! cmp -s "$SYSTEM_PATH/pull-mode/$unit" "/etc/systemd/system/$unit" 2>/dev/null; then
                    log "Self-update: Installing new $unit"
                    cp "$SYSTEM_PATH/pull-mode/$unit" "/etc/systemd/system/$unit"
                    systemctl daemon-reload
                fi
            fi
        done

        # Activate the configuration
        log "Activating configuration..."
        (
        ${mutationLock}
        ${optionalString pullCfg.verifyDeployment (
          builtins.readFile ../../cmd/nixfleet/internal/pullmode/preflight.sh
        )}
        if ! "$SYSTEM_PATH/activate" 2>&1 | tee -a "$LOG_FILE"; then
            log "ERROR: Activation failed"
            notify "failed" "Activation failed for commit $NEW_COMMIT"
            exit 1
        fi

        # Update profile
        nix-env --profile /nix/var/nix/profiles/nixfleet/system --set "$SYSTEM_PATH"
        ${optionalString pullCfg.verifyDeployment ''"$SYSTEM_PATH/bin/nixfleet-verify-health" 2>&1 | tee -a "$LOG_FILE"''}

        )
        ${optionalString pullCfg.retryFailedApply ''
          printf '%s\n' "$NEW_COMMIT" > "$APPLIED_FILE.tmp"
          mv "$APPLIED_FILE.tmp" "$APPLIED_FILE"
        ''}
        log "Successfully applied NixFleet commit $NEW_COMMIT"
    fi

    # Apply dotfiles changes if needed (home-manager)
    if [ "$HM_ENABLED" = "true" ] && [ "$DOTFILES_CHANGED" = "true" ]; then
        log "Updating dotfiles for $HM_USER..."

        # Reset dotfiles repo
        if [ -n "$HM_SSH_KEY" ] && [ -f "$HM_SSH_KEY" ]; then
            git -C "$HM_DOTFILES_PATH" reset --hard "origin/$HM_BRANCH" 2>&1 | tee -a "$LOG_FILE"
        else
            sudo -u "$HM_USER" git -C "$HM_DOTFILES_PATH" reset --hard "origin/$HM_BRANCH" 2>&1 | tee -a "$LOG_FILE"
        fi

        # Fix ownership after root git operations
        chown -R "$HM_USER:$HM_USER" "$HM_DOTFILES_PATH"

        log "Running home-manager switch for $HM_USER..."
        if sudo -u "$HM_USER" bash -c "
            export PATH=/nix/var/nix/profiles/default/bin:\$PATH
            export HOME=/home/$HM_USER
            export NIX_PATH=nixpkgs=flake:nixpkgs
            cd '$HM_DOTFILES_PATH'
            nix run home-manager -- switch --flake '.#$HM_CONFIG_NAME' 2>&1
        " | tee -a "$LOG_FILE"; then
            log "Successfully applied dotfiles for $HM_USER"
        else
            log "WARNING: home-manager switch failed for $HM_USER"
            notify "warning" "home-manager switch failed for $HM_USER"
        fi
    fi

    # Summary
    if [ "$NIXFLEET_CHANGED" = "true" ] && [ "$DOTFILES_CHANGED" = "true" ]; then
        notify "success" "Applied NixFleet ($NEW_COMMIT) and dotfiles changes"
    elif [ "$NIXFLEET_CHANGED" = "true" ]; then
        notify "success" "Applied NixFleet commit $NEW_COMMIT"
    elif [ "$DOTFILES_CHANGED" = "true" ]; then
        notify "success" "Applied dotfiles changes for $HM_USER"
    fi

    # Run health checks if available
    SYSTEM_PATH=$(nix-env --profile /nix/var/nix/profiles/nixfleet/system -q --out-path 2>/dev/null | awk '{print $2}' || echo "")
    if [ -n "$SYSTEM_PATH" ] && [ -x "$SYSTEM_PATH/bin/nixfleet-health-check" ]; then
        log "Running health checks..."
        if ! "$SYSTEM_PATH/bin/nixfleet-health-check" 2>&1 | tee -a "$LOG_FILE"; then
            log "WARNING: Health checks failed"
            notify "warning" "Health checks failed"
        fi
    fi

    log "Pull operation completed successfully"
  '';

  # Generate pull mode systemd service
  pullModeService = ''
    [Unit]
    Description=NixFleet Pull Mode - Fetch and apply configuration
    After=network-online.target nss-lookup.target
    Wants=network-online.target
    Documentation=https://github.com/stigenai/nix-fleet
    StartLimitBurst=3
    StartLimitIntervalSec=300

    [Service]
    Type=oneshot
    ExecStart=/usr/local/bin/nixfleet-pull
    Environment=HOME=/root
    Environment=PATH=/nix/var/nix/profiles/default/bin:/nix/var/nix/profiles/nixfleet/system/bin:/usr/local/bin:/usr/bin:/bin
    StandardOutput=journal
    StandardError=journal
    TimeoutStartSec=600
    Restart=on-failure
    RestartSec=60

    [Install]
    WantedBy=multi-user.target
  '';

  # Generate pull mode systemd timer
  pullModeTimer = ''
    [Unit]
    Description=NixFleet Pull Mode Timer
    Documentation=https://github.com/stigenai/nix-fleet

    [Timer]
    OnUnitInactiveSec=${pullCfg.interval}
    ${optionalString pullCfg.applyOnBoot "OnBootSec=2min"}
    RandomizedDelaySec=30
    Persistent=true

    [Install]
    WantedBy=timers.target
  '';

  # Generate status server systemd service
  homeManagerFlag = lib.optionalString pullCfg.homeManager.enable " --home-manager-path ${pullCfg.homeManager.dotfilesPath}";
  statusExecArg =
    (import "${pkgs.path}/nixos/lib/utils.nix" { inherit lib config pkgs; }).escapeSystemdExecArg;
  statusSecurityFlags =
    optionalString (
      pullCfg.statusServer.apiTokenFile != null
    ) " --api-token-file ${statusExecArg pullCfg.statusServer.apiTokenFile}"
    + optionalString (
      pullCfg.statusServer.tlsCertFile != null
    ) " --tls-cert ${statusExecArg pullCfg.statusServer.tlsCertFile}"
    + optionalString (
      pullCfg.statusServer.tlsKeyFile != null
    ) " --tls-key ${statusExecArg pullCfg.statusServer.tlsKeyFile}";
  statusServerService = ''
    [Unit]
    Description=NixFleet Node Status Server
    After=network-online.target
    Wants=network-online.target
    Documentation=https://github.com/stigenai/nix-fleet

    [Service]
    Type=simple
    Environment=PATH=/nix/var/nix/profiles/default/bin:/usr/local/bin:/usr/bin:/bin
    ExecStart=/usr/local/bin/nixfleet node-status --port ${toString pullCfg.statusServer.port} --bind ${pullCfg.statusServer.bindAddress}${homeManagerFlag}${statusSecurityFlags}${optionalString pullCfg.verifyDeployment " --report-unchecked-health"}
    Restart=always
    RestartSec=10
    StandardOutput=journal
    StandardError=journal

    [Install]
    WantedBy=multi-user.target
  '';

  # Pull mode artifacts directory
  pullModeDir = pkgs.runCommand "nixfleet-pull-mode" { } ''
    mkdir -p $out
    cp ${pullScript} $out/nixfleet-pull
    chmod +x $out/nixfleet-pull

    cat > $out/nixfleet-pull.service << 'EOF'
    ${pullModeService}
    EOF

    cat > $out/nixfleet-pull.timer << 'EOF'
    ${pullModeTimer}
    EOF

    ${optionalString statusServerEnabled ''
      cat > $out/nixfleet-status.service << 'EOF'
      ${statusServerService}
      EOF
    ''}
  '';

  # Calculate manifest hash for change detection
  manifestInputs = builtins.toJSON {
    safeActivationPaths = cfg.safeActivationPaths;
    packages = map (p: p.outPath) cfg.packages;
    files = mapAttrs (path: fileCfg: {
      text = fileCfg.text;
      source = if fileCfg.source != null then builtins.hashFile "sha256" fileCfg.source else null;
      mode = fileCfg.mode;
      owner = fileCfg.owner;
      group = fileCfg.group;
    }) cfg.files;
    units = mapAttrs (name: unitCfg: {
      text = unitCfg.text;
      enabled = unitCfg.enabled;
    }) cfg.systemd.units;
    users = cfg.users;
    groups = cfg.groups;
    directories = cfg.directories;
    secrets = mapAttrs (name: secretCfg: {
      source = builtins.hashFile "sha256" secretCfg.source;
      path = secretCfg.path;
      owner = secretCfg.owner;
      group = secretCfg.group;
      mode = secretCfg.mode;
    }) cfg.secrets.items;
    secretsMode = cfg.secrets.mode;
    apt = {
      inherit (cfg.apt) packages absent hold;
    };
  };

  manifestHash = builtins.hashString "sha256" manifestInputs;

  # Boot-time secret re-decryption script for Kairos hosts (where /run is tmpfs on every boot)
  bootSecretsScript = pkgs.writeShellScript "nixfleet-boot-secrets" ''
    set -euo pipefail

    export PATH="$PATH:${pkgs.coreutils}/bin"

    SYSTEM_LINK="''${NIXFLEET_SYSTEM_LINK:-/nix/var/nix/profiles/nixfleet/system}"
    SECRETS_JSON="''${SYSTEM_LINK}/secrets.json"
    SECRETS_SRC_DIR="''${SYSTEM_LINK}/secrets"
    DEFAULT_SECRETS_DIR=${escapeShellArg (toString cfg.secrets.secretsDir)}
    DEFAULT_SSH_HOST_KEY=${escapeShellArg (toString cfg.secrets.sshHostKeyPath)}
    DEFAULT_AGE_KEY=${
      escapeShellArg (
        if cfg.secrets.ageKeyPath != null then
          toString cfg.secrets.ageKeyPath
        else if cfg.ageKeyPath != null then
          toString cfg.ageKeyPath
        else
          "/root/.config/age/key.txt"
      )
    }
    SECRETS_DIR="''${NIXFLEET_SECRETS_DIR:-$DEFAULT_SECRETS_DIR}"
    SECRETS_MODE=${escapeShellArg cfg.secrets.mode}
    SSH_HOST_KEY="''${NIXFLEET_SSH_HOST_KEY:-$DEFAULT_SSH_HOST_KEY}"
    AGE_KEY="''${NIXFLEET_AGE_KEY:-$DEFAULT_AGE_KEY}"

    mkdir -p "$SECRETS_DIR"
    chmod 0711 "$SECRETS_DIR"

    if [ ! -f "$SECRETS_JSON" ] || [ ! -d "$SECRETS_SRC_DIR" ]; then
      exit 0
    fi

    SECRET_NAMES="$("${pkgs.jq}/bin/jq" -r 'keys[]' "$SECRETS_JSON")"
    if [ -z "$SECRET_NAMES" ]; then
      exit 0
    fi

    AGE_IDENTITY=""
    CLEANUP_IDENTITY=false
    TMP_SECRET=""
    cleanup() {
      if [ -n "$TMP_SECRET" ]; then
        rm -f "$TMP_SECRET"
      fi
      if [ "$CLEANUP_IDENTITY" = "true" ] && [ -n "$AGE_IDENTITY" ]; then
        rm -f "$AGE_IDENTITY"
      fi
    }
    trap cleanup EXIT

    case "$SECRETS_MODE" in
      ssh-host-key)
        if [ ! -r "$SSH_HOST_KEY" ]; then
          echo "[nixfleet-boot-secrets] SSH host key not readable: $SSH_HOST_KEY" >&2
          exit 1
        fi
        AGE_IDENTITY="$(mktemp "$SECRETS_DIR/.age-identity.XXXXXX")"
        chmod 0600 "$AGE_IDENTITY"
        CLEANUP_IDENTITY=true
        "${pkgs.ssh-to-age}/bin/ssh-to-age" -private-key -i "$SSH_HOST_KEY" > "$AGE_IDENTITY"
        ;;
      age-key)
        if [ ! -r "$AGE_KEY" ]; then
          echo "[nixfleet-boot-secrets] age key not readable: $AGE_KEY" >&2
          exit 1
        fi
        AGE_IDENTITY="$AGE_KEY"
        ;;
      *)
        echo "[nixfleet-boot-secrets] unsupported secrets mode: $SECRETS_MODE" >&2
        exit 1
        ;;
    esac

    while IFS= read -r name; do
      [ -n "$name" ] || continue
      src="$SECRETS_SRC_DIR/$name.age"
      if [ ! -f "$src" ]; then
        echo "[nixfleet-boot-secrets] missing encrypted secret: $src" >&2
        exit 1
      fi

      dst="$("${pkgs.jq}/bin/jq" -r --arg n "$name" '.[$n].path' "$SECRETS_JSON")"
      mode="$("${pkgs.jq}/bin/jq" -r --arg n "$name" '.[$n].mode // "0400"' "$SECRETS_JSON")"
      owner="$("${pkgs.jq}/bin/jq" -r --arg n "$name" '.[$n].owner // "root"' "$SECRETS_JSON")"
      group="$("${pkgs.jq}/bin/jq" -r --arg n "$name" '.[$n].group // "root"' "$SECRETS_JSON")"

      dst_dir="$(dirname "$dst")"
      mkdir -p "$dst_dir"
      TMP_SECRET="$(mktemp "$dst_dir/.nixfleet-secret.XXXXXX")"
      "${pkgs.age}/bin/age" -d -i "$AGE_IDENTITY" -o "$TMP_SECRET" "$src"
      chmod "$mode" "$TMP_SECRET"
      chown "$owner:$group" "$TMP_SECRET"
      mv -f "$TMP_SECRET" "$dst"
      TMP_SECRET=""
    done <<< "$SECRET_NAMES"
  '';

  # Main activation script
  mutationLock = optionalString (cfg.mutationLockTimeout > 0) ''
    ${builtins.readFile ../../cmd/nixfleet/internal/hostlock/lock.sh}
    nixfleet_lock_enter /var/lib/nixfleet/mutation.lock ${toString cfg.mutationLockTimeout}
  '';

  activateScript = pkgs.writeShellScript "nixfleet-activate" ''
    set -euo pipefail
    ${mutationLock}

    # Ensure Nix is in PATH
    if [ -e '/nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh' ]; then
      . '/nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh'
    fi

    NIXFLEET_ROOT="/nix/var/nix/profiles/nixfleet"
    NIXFLEET_STATE="/var/lib/nixfleet"
    STAGING_DIR="/etc/.nixfleet/staging"
    SYSTEM_LINK="$NIXFLEET_ROOT/system"

    # Substituted with this system derivation's own store path when the system
    # is built. It cannot be a Nix interpolation: this script is an input to
    # that derivation, so referring to it here is a cycle.
    SYSTEM_PATH="@systemPath@"

    log() {
      echo "[nixfleet] $*"
    }

    log "Starting NixFleet activation..."
    log "Manifest hash: ${manifestHash}"

    # Step 0: Run pre-activate hook
    #
    # Ordered ahead of everything else because that is what the option
    # promises, and because the one in-tree caller depends on it:
    # modules/k0s.nix installs the pinned k0s binary here, and
    # k0sworker.service (deployed in step 7, started in step 9) carries
    # ConditionFileIsExecutable=/usr/local/bin/k0s. Running the hook later —
    # or, as this backend used to, not at all — leaves the unit skipped on
    # every fresh worker. nixos and darwin have always honoured it.
    ${optionalString (cfg.hooks.preActivate != "") ''
      log "Running pre-activate hook..."
      ${cfg.hooks.preActivate}
    ''}

    # Step 1: Create/update the system profile
    #
    # The profile points at the system, not at the packages closure. Pointing
    # it at the packages closure is what `nixfleet rollback` used to trip over:
    # `activate` lives in the system derivation, so
    # $NIXFLEET_ROOT/system/activate did not exist and neither rollback path
    # could run. Pull mode always set the system here, so the two modes now
    # agree. $SYSTEM_LINK/bin is unchanged either way — the system derivation
    # symlinks every packages binary into its own bin/.
    log "Installing system profile..."
    # nix-env does not create this directory, so the first apply on a host that
    # no NixFleet installer prepared failed here. Explicitly set 0755 so
    # non-root deploy users can read generation symlinks even under strict root
    # umasks (e.g. Kairos umask 0027).
    mkdir -p -m 0755 "$NIXFLEET_ROOT"
    chmod 0755 "$NIXFLEET_ROOT"
    nix-env --profile "$SYSTEM_LINK" --set "$SYSTEM_PATH"
    ${optionalString isKairos ''
      # On Kairos, /etc is an ephemeral overlay so /etc/bash.bashrc and
      # /etc/profile.d/nix.sh reset on reboot. Symlink Nix binaries into
      # persistent /usr/local/bin (which is on sshd's compiled-in PATH) so
      # `nix copy --to ssh://...` (`nix-store --serve --write`) keeps working
      # across reboots and A/B upgrades.
      mkdir -p -m 0755 /usr/local/bin
      for nix_bin in nix nix-store nix-env nix-daemon; do
        if [ -x "/nix/var/nix/profiles/default/bin/$nix_bin" ] && { [ ! -e "/usr/local/bin/$nix_bin" ] || [ -L "/usr/local/bin/$nix_bin" ]; }; then
          ln -sfn "/nix/var/nix/profiles/default/bin/$nix_bin" "/usr/local/bin/$nix_bin"
        fi
      done
    ''}

    # Step 2: Create groups
    #
    # Groups and users precede directories because a directory's owner/group
    # may be one this activation is about to create. The reverse order chowns
    # to a principal that does not exist yet, and `chown` fails the whole
    # activation — there is no `|| true` on it, by design.
    log "Managing groups..."
    ${concatStringsSep "\n" (
      mapAttrsToList (
        name: groupCfg:
        let
          gidArg = if groupCfg.gid != null then "--gid ${toString groupCfg.gid}" else "";
          systemArg = if groupCfg.system then "--system" else "";
        in
        ''
          if ! getent group "${name}" > /dev/null 2>&1; then
            log "  Creating group: ${name}"
            groupadd ${systemArg} ${gidArg} "${name}" || true
          fi
        ''
      ) cfg.groups
    )}

    # Step 3: Create users
    log "Managing users..."
    ${concatStringsSep "\n" (
      mapAttrsToList (
        name: userCfg:
        let
          uidArg = if userCfg.uid != null then "--uid ${toString userCfg.uid}" else "";
          systemArg = if userCfg.system then "--system" else "";
          homeArg = if userCfg.home != null then "--home-dir ${userCfg.home}" else "";
          createHomeArg = if userCfg.createHome then "--create-home" else "";
          shellArg = if userCfg.shell != null then "--shell ${userCfg.shell}" else "";
          groupArg = "--gid ${userCfg.group}";
          extraGroupsArg =
            if userCfg.extraGroups != [ ] then "--groups ${concatStringsSep "," userCfg.extraGroups}" else "";
          commentArg = if userCfg.description != "" then "--comment '${userCfg.description}'" else "";
        in
        ''
          if ! id "${name}" > /dev/null 2>&1; then
            log "  Creating user: ${name}"
            useradd ${systemArg} ${uidArg} ${groupArg} ${homeArg} ${createHomeArg} ${shellArg} ${extraGroupsArg} ${commentArg} "${name}" || true
          ${optionalString (userCfg.extraGroups != [ ]) ''
            else
              # useradd only runs for users that don't exist yet, so without this
              # branch declaring extraGroups on an already-present user (deploy is
              # always already present) silently does nothing. -a so we only add;
              # never take away groups this config doesn't know about.
              for g in ${concatStringsSep " " userCfg.extraGroups}; do
                if ! id -nG "${name}" | tr ' ' '\n' | grep -qx "$g"; then
                  log "  Adding ${name} to group: $g"
                  usermod -aG "$g" "${name}" || true
                fi
              done
          ''}
          fi
        ''
      ) cfg.users
    )}

    ${optionalString cfg.safeActivationPaths (
      builtins.replaceStrings [ "@stat@" ] [ "${pkgs.coreutils}/bin/stat" ] (
        builtins.readFile ../../lib/activation-paths.sh
      )
    )}

    # Step 4: Create directories
    log "Creating directories..."
    ${concatStringsSep "\n" (
      mapAttrsToList (path: dirCfg: ''
        ${optionalString cfg.safeActivationPaths "nixfleet_check_path ${escapeShellArg path}"}
        ${
          if cfg.safeActivationPaths then
            "(umask 077; mkdir -p ${escapeShellArg path})"
          else
            "mkdir -p ${escapeShellArg path}"
        }
        chmod ${escapeShellArg dirCfg.mode} ${escapeShellArg path}
        chown ${escapeShellArg "${dirCfg.owner}:${dirCfg.group}"} ${escapeShellArg path}
      '') cfg.directories
    )}

    # Step 5: Decrypt and deploy secrets
    log "Deploying secrets..."
    SECRETS_DIR="${cfg.secrets.secretsDir}"
    CHANGED_SECRETS=""

    # Create secrets directory.
    #
    # Mode 0711 (not 0700): owner=root has full access; group/others get
    # execute-only (traverse) but NOT read (no directory listing). This lets
    # secret files that are *owned by another user* (e.g. ztaylor's
    # dotfiles-deploy-key, perm 0400 ztaylor:ztaylor) actually be readable
    # by that user — they can access by exact path but can't enumerate
    # the directory. With 0700 root-only, non-root processes couldn't even
    # traverse to their own secrets, which silently broke things like the
    # home-manager git pull (it ran as ztaylor and got "Permission denied"
    # on the deploy key, so the dotfiles repo never updated and
    # nixfleet-hm kept failing with stale pnpm/lockfile hashes).
    # Individual secret files keep their own restrictive perms (0400 etc.).
    mkdir -p "$SECRETS_DIR"
    chmod 0711 "$SECRETS_DIR"

    # Determine decryption identity based on mode
    SECRETS_MODE="${cfg.secrets.mode}"
    DECRYPT_READY=false

    case "$SECRETS_MODE" in
      ssh-host-key)
        SSH_HOST_KEY="${cfg.secrets.sshHostKeyPath}"
        if [ -f "$SSH_HOST_KEY" ]; then
          log "  Using SSH host key for decryption: $SSH_HOST_KEY"
          # Convert SSH key to age identity (stored in temp file, deleted after use)
          AGE_IDENTITY_FILE=$(mktemp)
          if ${pkgs.ssh-to-age}/bin/ssh-to-age -private-key -i "$SSH_HOST_KEY" > "$AGE_IDENTITY_FILE" 2>/dev/null; then
            DECRYPT_READY=true
          else
            log "  Error: Failed to convert SSH host key to age identity"
            rm -f "$AGE_IDENTITY_FILE"
          fi
        else
          log "  Error: SSH host key not found at $SSH_HOST_KEY"
        fi
        ;;
      age-key)
        AGE_KEY="${
          if cfg.secrets.ageKeyPath != null then
            cfg.secrets.ageKeyPath
          else if cfg.ageKeyPath != null then
            cfg.ageKeyPath
          else
            "/root/.config/age/key.txt"
        }"
        if [ -f "$AGE_KEY" ]; then
          log "  Using age key for decryption: $AGE_KEY"
          AGE_IDENTITY_FILE="$AGE_KEY"
          DECRYPT_READY=true
        else
          log "  Warning: Age key not found at $AGE_KEY"
        fi
        ;;
      *)
        log "  Error: Unknown secrets mode: $SECRETS_MODE"
        ;;
    esac

    if [ "$DECRYPT_READY" = "true" ]; then
      ${concatStringsSep "\n" (
        mapAttrsToList (name: secretCfg: ''
          SECRET_SRC="${secretsPayload}/${name}.age"
          SECRET_DST="${secretCfg.path}"

          if [ -f "$SECRET_SRC" ]; then
            # Create parent directory if needed
            mkdir -p "$(dirname "$SECRET_DST")"

            # Decrypt secret to temporary file first
            TEMP_SECRET=$(mktemp)
            if ${pkgs.age}/bin/age -d -i "$AGE_IDENTITY_FILE" -o "$TEMP_SECRET" "$SECRET_SRC" 2>/dev/null; then
              # Check if secret changed
              if ! cmp -s "$TEMP_SECRET" "$SECRET_DST" 2>/dev/null; then
                log "  Updating secret: ${name}"
                mv "$TEMP_SECRET" "$SECRET_DST"
                chmod ${secretCfg.mode} "$SECRET_DST"
                chown ${secretCfg.owner}:${secretCfg.group} "$SECRET_DST"
                CHANGED_SECRETS="$CHANGED_SECRETS ${name}"
              else
                rm -f "$TEMP_SECRET"
              fi
            else
              log "  Warning: Failed to decrypt secret ${name}"
              rm -f "$TEMP_SECRET"
            fi
          fi
        '') cfg.secrets.items
      )}

      # Clean up temporary identity file if we created one
      if [ "$SECRETS_MODE" = "ssh-host-key" ]; then
        rm -f "$AGE_IDENTITY_FILE"
      fi
    else
      log "  Warning: No valid decryption identity available - skipping secrets"
    fi

    # Step 6: Stage and deploy /etc files
    log "Deploying managed files..."
    CHANGED_FILES=""
    ${concatStringsSep "\n" (
      mapAttrsToList (
        path: fileCfg:
        let
          stagedPath = "${etcPayload}${path}";
        in
        ''
          if [ -f "${stagedPath}" ]; then
            ${optionalString cfg.safeActivationPaths "nixfleet_check_path ${escapeShellArg path}"}
            # Check if file changed
            if ! cmp -s "${stagedPath}" ${escapeShellArg path} 2>/dev/null; then
              log ${escapeShellArg "  Updating: ${path}"}
              ${
                if cfg.safeActivationPaths then
                  "(umask 077; mkdir -p ${escapeShellArg (dirOf path)})"
                else
                  "mkdir -p ${escapeShellArg (dirOf path)}"
              }
              cp "${stagedPath}" ${escapeShellArg path}
              CHANGED_FILES+=" "${escapeShellArg path}
            fi
            # Ownership and mode can change without changing file contents.
            chmod ${escapeShellArg fileCfg.mode} ${escapeShellArg path}
            chown ${escapeShellArg "${fileCfg.owner}:${fileCfg.group}"} ${escapeShellArg path}
          fi
        ''
      ) cfg.files
    )}

    # Step 7: Deploy systemd units
    log "Deploying systemd units..."
    CHANGED_UNITS=""
    ${concatStringsSep "\n" (
      mapAttrsToList (name: unitCfg: ''
        UNIT_SRC="${unitsDir}/${name}"
        UNIT_DST="/etc/systemd/system/${name}"

        if [ -f "$UNIT_SRC" ]; then
          if ! cmp -s "$UNIT_SRC" "$UNIT_DST" 2>/dev/null; then
            log "  Installing: ${name}"
            cp "$UNIT_SRC" "$UNIT_DST"
            chmod 0644 "$UNIT_DST"
            CHANGED_UNITS="$CHANGED_UNITS ${name}"
          fi

          ${
            if unitCfg.enabled then
              ''
                systemctl enable "${name}" 2>/dev/null || true
              ''
            else
              ''
                systemctl disable "${name}" 2>/dev/null || true
              ''
          }
        fi
      '') cfg.systemd.units
    )}

    # Step 7b: Remove units the config no longer declares
    #
    # Step 7 only ever installs. A unit dropped from the config used to stay in
    # /etc/systemd/system forever, still enabled, which is how a retired
    # pull-mode timer went on firing every 15 minutes after pullMode was turned
    # off.
    #
    # The ledger written at the end of this activation is the input for
    # anything the config names: /etc/systemd/system is full of units NixFleet
    # does not own, so scanning it and deleting the difference would be far
    # worse than the bug.
    MANAGED_UNITS_FILE="$NIXFLEET_STATE/managed-units"
    DECLARED_UNITS="${concatStringsSep " " managedUnits}"
    REMOVED_UNITS=""

    # Candidates are NixFleet's own retired fixed-name units plus whatever the
    # previous generation recorded. The first group needs no ledger, so a host
    # whose orphans predate it still gets them cleaned.
    STALE_CANDIDATES="${concatStringsSep " " (subtractLists managedUnits nixfleetOwnedUnits)}"
    if [ -f "$MANAGED_UNITS_FILE" ]; then
      # Read the ledger up front rather than looping over a redirect: systemctl
      # inherits stdin and would eat the rest of the list. Unit names cannot
      # contain whitespace, so word splitting is the whole parser.
      STALE_CANDIDATES="$STALE_CANDIDATES $(cat "$MANAGED_UNITS_FILE")"
    fi

    # The unit this activation is itself running under, if any. Pull mode
    # applies from inside nixfleet-pull.service, so turning pull mode off would
    # otherwise have this script stop itself midway through. Disabling without
    # stopping is enough: the run finishes and nothing starts it again.
    SELF_UNIT="$(grep -oE '[a-zA-Z0-9@:._-]+\.service' /proc/self/cgroup 2>/dev/null | tail -1 || true)"

    for unit in $STALE_CANDIDATES; do
      case " $DECLARED_UNITS " in
      *" $unit "*)
        continue
        ;;
      esac
      # The two candidate sources overlap, and a unit already gone is not news.
      case " $REMOVED_UNITS " in
      *" $unit "*)
        continue
        ;;
      esac
      [ -f "/etc/systemd/system/$unit" ] || continue

      log "  Removing stale unit: $unit"
      if [ "$unit" = "$SELF_UNIT" ]; then
        systemctl disable "$unit" 2>/dev/null || true
      else
        systemctl disable --now "$unit" 2>/dev/null || true
      fi
      rm -f "/etc/systemd/system/$unit"
      REMOVED_UNITS="$REMOVED_UNITS $unit"
    done

    # Step 8: Reload systemd if units changed
    if [ -n "$CHANGED_UNITS$REMOVED_UNITS" ]; then
      log "Reloading systemd daemon..."
      systemctl daemon-reload
    fi

    # Step 9: Restart units that depend on changed files or secrets
    UNITS_TO_RESTART=""
    ${concatStringsSep "\n" (
      mapAttrsToList (
        path: fileCfg:
        concatStringsSep "\n" (
          map (unit: ''
            if echo "$CHANGED_FILES" | grep -q "${path}"; then
              if ! echo "$UNITS_TO_RESTART" | grep -q "${unit}"; then
                UNITS_TO_RESTART="$UNITS_TO_RESTART ${unit}"
              fi
            fi
          '') fileCfg.restartUnits
        )
      ) cfg.files
    )}

    # Check for units that depend on changed secrets
    ${concatStringsSep "\n" (
      mapAttrsToList (
        name: secretCfg:
        concatStringsSep "\n" (
          map (unit: ''
            if echo "$CHANGED_SECRETS" | grep -q "${name}"; then
              if ! echo "$UNITS_TO_RESTART" | grep -q "${unit}"; then
                UNITS_TO_RESTART="$UNITS_TO_RESTART ${unit}"
              fi
            fi
          '') secretCfg.restartUnits
        )
      ) cfg.secrets.items
    )}

    # Also restart changed units
    for unit in $CHANGED_UNITS; do
      if ! echo "$UNITS_TO_RESTART" | grep -q "$unit"; then
        UNITS_TO_RESTART="$UNITS_TO_RESTART $unit"
      fi
    done

    # Units declared `enabled = false` are installed and disabled, never
    # started. Without this they still land in CHANGED_UNITS whenever their
    # file differs, and the restart below would start the very services the
    # config retired — on gtr-150 that is two GPU models on the fleet's
    # tightest node. The file still gets installed, so flipping enable back on
    # is one apply away.
    DISABLED_UNITS="${
      concatStringsSep " " (attrNames (filterAttrs (_: u: !u.enabled) cfg.systemd.units))
    }"

    if [ -n "$UNITS_TO_RESTART" ]; then
      log "Restarting affected units:$UNITS_TO_RESTART"
      for unit in $UNITS_TO_RESTART; do
        case " $DISABLED_UNITS " in
        *" $unit "*)
          log "  Skipping $unit (declared disabled)"
          continue
          ;;
        esac
        # --no-block: queue the restart and move on instead of waiting for the
        # unit to become active. GPU inference units carry a startup-stagger
        # sleep in ExecStartPre, so a blocking restart serialized across many of
        # them (e.g. gtr-150's 9 services) holds the activation SSH session open
        # for minutes until it times out ("remote command exited without exit
        # status"). Async restart lets the stagger do its job without stalling
        # activation; post-apply health checks verify the units came up.
        systemctl restart --no-block "$unit" 2>/dev/null || log "  Warning: Failed to queue restart of $unit"
      done
    fi

    # Step 9b: Reconcile declarative apt packages
    #
    # Drift-only: we never run a blanket upgrade here (that's `nixfleet
    # os-update`). We only act when a declared package is missing, present but
    # should be absent, or not yet held. Holds are applied first so any install
    # that follows respects them.
    ${optionalString aptManaged ''
      log "Reconciling declarative apt packages..."
      export DEBIAN_FRONTEND=noninteractive

      ${concatMapStringsSep "\n" (p: ''
        if ! apt-mark showhold 2>/dev/null | grep -qx "${p}"; then
          log "  Holding apt package: ${p}"
          apt-mark hold "${p}" >/dev/null 2>&1 || log "    Warning: failed to hold ${p}"
        fi
      '') cfg.apt.hold}

      APT_MISSING=""
      ${concatMapStringsSep "\n" (p: ''
        if ! dpkg -s "${p}" 2>/dev/null | grep -q "^Status: install ok installed"; then
          APT_MISSING="$APT_MISSING ${p}"
        fi
      '') cfg.apt.packages}
      if [ -n "$APT_MISSING" ]; then
        log "  Installing missing apt packages:$APT_MISSING"
        apt-get update -qq 2>/dev/null || log "    Warning: apt-get update failed; trying cached lists"
        # shellcheck disable=SC2086
        apt-get install -y --no-install-recommends $APT_MISSING \
          || log "    Warning: apt-get install failed for:$APT_MISSING"
      fi

      ${concatMapStringsSep "\n" (p: ''
        if dpkg -s "${p}" 2>/dev/null | grep -q "^Status: install ok installed"; then
          log "  Removing apt package: ${p}"
          apt-get remove -y "${p}" || log "    Warning: apt-get remove failed for ${p}"
        fi
      '') cfg.apt.absent}
    ''}

    # Step 10: Install/update pull mode (if enabled)
    ${optionalString pullModeEnabled ''
      log "Installing pull mode..."

      # Create directories
      mkdir -p /var/lib/nixfleet
      mkdir -p /var/log/nixfleet
      mkdir -p /usr/local/bin

      # Install pull script
      PULL_SCRIPT_SRC="${pullModeDir}/nixfleet-pull"
      PULL_SCRIPT_DST="/usr/local/bin/nixfleet-pull"
      if [ -f "$PULL_SCRIPT_SRC" ]; then
        if ! cmp -s "$PULL_SCRIPT_SRC" "$PULL_SCRIPT_DST" 2>/dev/null; then
          log "  Installing nixfleet-pull script"
          cp "$PULL_SCRIPT_SRC" "$PULL_SCRIPT_DST"
          chmod +x "$PULL_SCRIPT_DST"
        fi
      fi

      # Install systemd units
      PULL_UNITS_CHANGED=""
      for unit in nixfleet-pull.service nixfleet-pull.timer; do
        UNIT_SRC="${pullModeDir}/$unit"
        UNIT_DST="/etc/systemd/system/$unit"
        if [ -f "$UNIT_SRC" ]; then
          if ! cmp -s "$UNIT_SRC" "$UNIT_DST" 2>/dev/null; then
            log "  Installing $unit"
            cp "$UNIT_SRC" "$UNIT_DST"
            chmod 0644 "$UNIT_DST"
            PULL_UNITS_CHANGED="$PULL_UNITS_CHANGED $unit"
          fi
        fi
      done

      # Reload systemd if units changed
      if [ -n "$PULL_UNITS_CHANGED" ]; then
        systemctl daemon-reload
      fi

      # Enable and start timer
      systemctl enable nixfleet-pull.timer 2>/dev/null || true
      systemctl start nixfleet-pull.timer 2>/dev/null || true

      log "  Pull mode installed (timer: ${pullCfg.interval})"

      ${optionalString statusServerEnabled ''
        # Install status server service
        STATUS_SVC_SRC="${pullModeDir}/nixfleet-status.service"
        STATUS_SVC_DST="/etc/systemd/system/nixfleet-status.service"
        if [ -f "$STATUS_SVC_SRC" ]; then
          if ! cmp -s "$STATUS_SVC_SRC" "$STATUS_SVC_DST" 2>/dev/null; then
            log "  Installing nixfleet-status.service"
            cp "$STATUS_SVC_SRC" "$STATUS_SVC_DST"
            chmod 0644 "$STATUS_SVC_DST"
            systemctl daemon-reload
          fi
        fi

        # Enable and start status server
        systemctl enable nixfleet-status.service 2>/dev/null || true
        systemctl restart nixfleet-status.service 2>/dev/null || true
        log "  Status server installed (port: ${toString pullCfg.statusServer.port})"
      ''}
    ''}

    # Step 11: Run post-activate hook
    ${optionalString (cfg.hooks.postActivate != "") ''
      log "Running post-activate hook..."
      ${cfg.hooks.postActivate}
    ''}

    # Step 12: Update state file
    #
    # Keys match the Go schema in cmd/nixfleet/internal/state (HostState), which
    # is the single schema for this file.
    #
    # Merge into the existing state instead of overwriting it. The controller
    # writes the same file with the managed-file hashes drift detection compares
    # against, the k0s resource inventory orphan cleanup needs, and gathered OS
    # info. Overwriting dropped all of it on every activation, so `state adopt`'s
    # baseline and the k0s inventory survived only until the next apply.
    log "Updating state..."
    (
    ${builtins.readFile ../../cmd/nixfleet/internal/hostlock/lock.sh}
    nixfleet_lock_enter "$NIXFLEET_STATE/.state.lock" 5
    (
    STATE_FILE="$NIXFLEET_STATE/state.json"
    JQ="${pkgs.jq}/bin/jq"
    if [ -e "$STATE_FILE" ]; then
      "$JQ" -e 'type == "object" and ((.state_version // 0) == 0 or .state_version == 1)' "$STATE_FILE" > /dev/null
    fi
    STATE_NEW=$(mktemp "$NIXFLEET_STATE/.state-new.XXXXXX")
    STATE_MERGED=$(mktemp "$NIXFLEET_STATE/.state-merged.XXXXXX")
    trap 'rm -f "$STATE_NEW" "$STATE_MERGED"' EXIT
    GENERATION=$(readlink "$SYSTEM_LINK" | grep -oE '[0-9]+' | tail -1 || echo 0)
    APPLY_TIME=$(date -Iseconds)
    cat > "$STATE_NEW" << STATE_EOF
    {
      "hostname": "${cfg.host.name}",
      "base": "${cfg.host.base}",
      "current_generation": $GENERATION,
      "manifest_hash": "${manifestHash}",
      "deployment_id": "$SYSTEM_PATH",
      "deployment_generation": $GENERATION,
      "deployment_manifest_hash": "${manifestHash}",
      "store_path": "$SYSTEM_PATH",
      "last_apply": "$APPLY_TIME",
      "state_version": 1,
      "updated_at": "$APPLY_TIME"
    }
    STATE_EOF
    ${optionalString cfg.state.trackManagedFiles ''
      "$JQ" --slurpfile files "${managedFiles}" '.managed_files = $files[0]' "$STATE_NEW" > "$STATE_MERGED"
      mv "$STATE_MERGED" "$STATE_NEW"
    ''}
    if [ -e "$STATE_FILE" ]; then
      cp -p "$STATE_FILE" "$STATE_MERGED"
      "$JQ" -s '.[0] + .[1]' "$STATE_FILE" "$STATE_NEW" > "$STATE_MERGED"
    else
      cp "$STATE_NEW" "$STATE_MERGED"
      chmod 0644 "$STATE_MERGED"
    fi
    mv -f "$STATE_MERGED" "$STATE_FILE"
    )
    )

    # Record what this generation installed, for step 7b of the next
    # activation. Separate from state.json on purpose: that file has more than
    # one writer and a schema the CLI parses, whereas this is a plain list
    # read by shell on a host that may not have jq.
    #
    # Written last, so a failed activation leaves the previous generation's
    # ledger in place and the next run retries the same removals. Those are
    # idempotent (`rm -f`, `disable || true`), so repeating them is free.
    cat > "$MANAGED_UNITS_FILE" << 'UNITS_EOF'
    ${concatStringsSep "\n" managedUnits}
    UNITS_EOF

    log "Activation complete!"
  '';

in
{
  # On Kairos hosts, /run is tmpfs and wiped across A/B reboots, so ensure
  # secrets are re-decrypted before k0s units start. Use mkDefault so an external
  # Kairos module (e.g. k0s-kairos nixfleetModules.kairos) can override cleanly.
  config = {
    nixfleet.systemd.units = lib.mkIf isKairos {
      "nixfleet-boot-secrets.service" = lib.mkDefault {
        enabled = true;
        text = ''
          [Unit]
          Description=Re-decrypt NixFleet age secrets into tmpfs on Kairos boot
          After=local-fs.target
          Before=k0sworker.service k0scontroller.service

          [Service]
          Type=oneshot
          RemainAfterExit=yes
          ExecStart=${bootSecretsScript}

          [Install]
          WantedBy=multi-user.target
        '';
      };
    };

    # The compiled Ubuntu/Kairos system
    nixfleet.ubuntu = {
      # Main system derivation
      # Note: checksPass is evaluated to ensure assertions pass before building
      system =
        assert checksPass;
        pkgs.runCommand "nixfleet-ubuntu-system-${cfg.host.name}"
          {
            passthru = {
              inherit
                packagesProfile
                etcPayload
                unitsDir
                secretsPayload
                activateScript
                manifestHash
                ;
              inherit (cfg) files;
              inherit (cfg.systemd) units;
              inherit (cfg)
                users
                groups
                directories
                ;
              secrets = cfg.secrets.items;
              pullMode = if pullModeEnabled then pullModeDir else null;
              bootSecretsScript = if isKairos then bootSecretsScript else null;
            };
          }
          ''
            mkdir -p $out/bin
            ln -s ${
              import ../../lib/health-check.nix {
                inherit lib pkgs;
                checks = cfg.healthChecks;
              }
            } $out/bin/nixfleet-verify-health

            # Link the packages profile
            ln -s ${packagesProfile} $out/packages

            # Link the etc payload
            ln -s ${etcPayload} $out/etc

            # Link the units
            ln -s ${unitsDir} $out/units

            # Link the secrets (encrypted)
            ln -s ${secretsPayload} $out/secrets

            # Install the activation script, resolving @systemPath@ to this
            # derivation so activation can root the profile at itself.
            substitute ${activateScript} $out/activate --subst-var-by systemPath "$out"
            chmod +x $out/activate

            ${optionalString cfg.state.trackManagedFiles ''
              cp ${managedFiles} $out/nixfleet-managed-files.json
            ''}

            # Write metadata. These go through writeJSON, not an inline echo —
            # see its definition for why.
            cp ${writeJSON "files.json" fileMetadata} $out/files.json
            cp ${writeJSON "units.json" unitsMetadata} $out/units.json
            cp ${writeJSON "users.json" usersData} $out/users.json
            cp ${writeJSON "groups.json" groupsData} $out/groups.json
            cp ${writeJSON "directories.json" directoriesData} $out/directories.json
            cp ${writeJSON "health-checks.json" healthChecksData} $out/health-checks.json
            cp ${writeJSON "secrets.json" secretsMetadata} $out/secrets.json
            cp ${writeJSON "apt.json" aptData} $out/apt.json

            # Safe as an echo: a manifest hash is hex, so it has no metacharacters.
            echo '${manifestHash}' > $out/manifest-hash

            # Create bin symlinks for convenience
            for bin in ${packagesProfile}/bin/*; do
              ln -s "$bin" $out/bin/ 2>/dev/null || true
            done

            ${optionalString pullModeEnabled ''
              # Include pull mode artifacts for self-update
              mkdir -p $out/pull-mode
              cp ${pullModeDir}/nixfleet-pull $out/bin/nixfleet-pull
              chmod +x $out/bin/nixfleet-pull
              cp ${pullModeDir}/nixfleet-pull.service $out/pull-mode/
              cp ${pullModeDir}/nixfleet-pull.timer $out/pull-mode/
            ''}
          '';

      # Manifest hash for change detection
      inherit manifestHash;
    };
  };
}
