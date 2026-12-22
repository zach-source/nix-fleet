#!/bin/bash
# Managed by NixFleet: modules/deepseek-v41.nix (do not edit on the host).
#
# Installs what is too large for the Nix config: weights, binaries and images.
# Run it on rank 0 as the model user. It is safe to run again: each step keeps
# finished work. The variables come from the module (/etc/nixfleet/dsv41.env).
set -euo pipefail
source "${DSV41_ENV:-/etc/nixfleet/dsv41.env}"
export PATH=$HOME/.local/bin:/usr/local/cuda/bin:$PATH
[[ -d /usr/lib/rust-1.97/bin ]] && export PATH=/usr/lib/rust-1.97/bin:$PATH
die() { echo "ERROR: $*" >&2; exit 1; }

[[ $(id -un) == "$MODEL_USER" ]] || die "run this as $MODEL_USER"
[[ $(git -C "$RECIPE_DIR" rev-parse HEAD) == "$RECIPE_REV" ]] ||
  die "$RECIPE_DIR is not at $RECIPE_REV: check dsv41-recipe.service"

missing=()
for tool in "${TOOLS[@]}"; do command -v "$tool" >/dev/null || missing+=("$tool"); done
((${#missing[@]} == 0)) || die "missing: ${missing[*]}. Run: sudo apt-get install -y ${APT_PACKAGES[*]}"

if ! command -v hf >/dev/null; then
  python3 -m venv "$HOME/.venvs/hf"
  "$HOME/.venvs/hf/bin/pip" install -q huggingface_hub
  mkdir -p "$HOME/.local/bin"
  ln -sf "$HOME/.venvs/hf/bin/hf" "$HOME/.local/bin/hf"
fi

# start.sh starts the other ranks over SSH.
unreachable=()
for worker in "${WORKERS[@]}"; do
  ssh -n -o BatchMode=yes -o ConnectTimeout=8 -o StrictHostKeyChecking=accept-new "$worker" true || unreachable+=("$worker")
done
if ((${#unreachable[@]})); then
  key=$HOME/.ssh/dsv41-peer
  [[ -e $key ]] || ssh-keygen -q -t ed25519 -N "" -C "dsv41-peer@$(hostname)" -f "$key"
  for worker in "${unreachable[@]}"; do
    grep -qsF "Host ${worker#*@} # dsv41" "$HOME/.ssh/config" ||
      printf 'Host %s # dsv41\n  IdentityFile %s\n' "${worker#*@}" "$key" >>"$HOME/.ssh/config"
  done
  chmod 600 "$HOME/.ssh/config"
  echo "Add this line to ~/.ssh/authorized_keys on: ${unreachable[*]}" >&2
  cat "$key.pub" >&2
  die "then run this command again"
fi

! systemctl is-active --quiet "$UNIT" || die "$UNIT is active. Stop it first."

cd "$RECIPE_DIR"
if [[ $VARIANT == tp4 ]]; then
  # Builds the engine, downloads 510 GB, converts it and copies it to each rank.
  ./scripts/prepare-weights.sh
else
  hf download "$MODEL_REPO" --revision "$MODEL_REVISION" --local-dir "$MODEL_DIR"
  # Builds the image, packs Engram and copies all of it to rank 1.
  ./scripts/prepare.sh
fi
echo "Installed. Start the model with: sudo systemctl start $UNIT"
