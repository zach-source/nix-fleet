# Research: How to Use `bootc` with NixFleet

This document gives primary-source research on `bootc` (bootable containers).
It also shows how NixFleet can use `bootc` to keep fleet nodes up to date.
All upstream facts match `bootc` `v1.17.7` (published 2026-12-21) and the official documentation at [bootc.dev/bootc](https://bootc.dev/bootc/).

## 1. Summary and Recommendation

`bootc` is a CNCF Sandbox project ([cncf.io/projects/bootc](https://www.cncf.io/projects/bootc/)).
It deploys and upgrades a full Linux host OS from standard OCI container images.
After the host boots, Podman and Docker do not run the host OS.
`bootc` keeps OS deployments in storage that is independent from `/var/lib/containers` ([bootc-relationships.7](https://bootc.dev/bootc/bootc-relationships.7.html)).

**Recommendation for NixFleet:**

- **Strong fit for x86_64 bare-metal Linux nodes** (hyperscale k0s nodes, AMD ROCm inference nodes, and the PXE utility node) if those nodes move from Ubuntu to a Tier-1 `bootc` base image (CentOS Stream 10, Fedora, or AlmaLinux) with an `ext4` or `btrfs` OS root and ZFS data pools.
- **Not applicable to NVIDIA DGX Spark nodes (`base: dgx`), macOS (`darwin`), or Synology NAS (`synology`).** Canonical and NVIDIA do not supply official Ubuntu or DGX OS `bootc` images.
- **Start with Hybrid Mode.** `bootc` owns the immutable OS, kernel, out-of-tree kernel modules, and atomic OS rollback. NixFleet owns digest-pinned `bootc switch` rollouts, rolling reboots through `control-plane-guard`, Nix closures under `/nix`, age-encrypted secrets, and drop-in configuration files.

## 2. Core `bootc` Architecture

### 2.1 Dual Storage Backends: OSTree and Native Composefs

`bootc` supports two stable storage backends ([bootc-composefs.7](https://bootc.dev/bootc/bootc-composefs.7.html), [bootc-container-storage.7](https://bootc.dev/bootc/bootc-container-storage.7.html)):

| Function | OSTree Backend (Default) | Native `composefs` Backend (`composefs-rs`) |
| --- | --- | --- |
| Stability | Mature default | Stable in-place upgrades since `v1.16.0` ([RELEASES.md](https://github.com/bootc-dev/bootc/blob/main/RELEASES.md#stability-guarantees)) |
| Selection rule | `/ostree -> sysroot/ostree` and `/usr/lib/ostree/prepare-root.conf` | UKI (`/boot/EFI/Linux/$kver.efi`) or `/usr/lib/composefs/setup-root-conf.toml` without OSTree config ([bootc-installation.7](https://bootc.dev/bootc/bootc-installation.7.html)) |
| `fs-verity` and sealed UKIs | Optional composefs mount (`enabled = true` or `verity` in `prepare-root.conf`) | Native `composefs.digest=v1-sha512-12:<digest>` and Secure Boot-signed UKI trust chain ([bootc-security.7](https://bootc.dev/bootc/bootc-security.7.html)) |
| Bootloader support | `bootupd` (GRUB + shim), `zipl`, `--bootloader=none` | `systemd-boot` (composefs only), `bootupd`, experimental `grub-cc` and `ukiboot` ([bootc-bootloaders.7](https://bootc.dev/bootc/bootc-bootloaders.7.html)) |
| `bootc edit` and `bootc install reset` | Supported | Not available in `v1.17.7` |
| Boot count and `boot-complete` | Supported (`ostree-boot-complete.service`, BLS boot count) | Not available in `v1.17.7` |
| Logically Bound Images (LBI) | Supported | Not available ([bootc#2540](https://github.com/bootc-dev/bootc/issues/2540)) |
| Known limits | Sets file timestamps to zero ([bootc#20](https://github.com/bootc-dev/bootc/issues/20)); hardlink limits on a large `/nix/store` | No OSTree-to-composefs in-place migration; open issues [#2535](https://github.com/bootc-dev/bootc/issues/2535), [#2542](https://github.com/bootc-dev/bootc/issues/2542), [#2511](https://github.com/bootc-dev/bootc/issues/2511) |

**Choice for NixFleet:** Use the **OSTree backend with `composefs` enabled** (`[composefs] enabled = true` in `/usr/lib/ostree/prepare-root.conf`) until native `composefs` gets boot entry count support and `bootc-boot-complete.service`.

### 2.2 Bootloaders and BLS

- `bootc` installs GRUB and shim through `bootupd` (`bootupctl backend install`). Each image must run `bootupctl backend generate-update-metadata` at build time ([bootc-bootloaders.7](https://bootc.dev/bootc/bootc-bootloaders.7.html)).
- `bootc` does **not** run `bootupctl update` during OS upgrades. Fleet automation must update bootloaders in a different step.
- `systemd-boot` works only on the native `composefs` backend, not on OSTree ([bootc-bootloaders.7](https://bootc.dev/bootc/bootc-bootloaders.7.html)).
- The two backends use Boot Loader Specification (BLS) Type 1 entries in `/boot/loader/entries/*.conf` or Type 2 UKIs in `/boot/EFI/Linux/$kver.efi` ([UAPI BLS](https://uapi-group.org/specifications/specs/boot_loader_specification/)).

### 2.3 Filesystem Layout (with `/nix`)

Each `bootc` image needs `/sysroot` (`0755`), `LABEL containers.bootc=1`, and one kernel that passes `bootc container lint` ([bootc-compatible-images.7](https://bootc.dev/bootc/bootc-compatible-images.7.html)).
Runtime path behavior follows [bootc-filesystem.7](https://bootc.dev/bootc/bootc-filesystem.7.html) and [bootc-building-images.7](https://bootc.dev/bootc/building/bootc-building-images.7.html):

| Path | Runtime Behavior | Effect on NixFleet |
| --- | --- | --- |
| `/` and `/usr` | Read-only and owned by the OCI image through composefs. Physical root is `/sysroot`. | Hosts cannot run `apt`, `dnf`, or `mkdir` at `/`. |
| `/usr/local` | Read-only directory in base images; derived images can symlink `/usr/local -> /var/usrlocal`. | NixFleet writes `/usr/local/bin/k0s`, `/usr/local/bin/nixfleet-pull`, and `/usr/local/sbin/nixfleet-cp-guard`. See the symlink guard limit in Section 7.3. |
| `/etc` | Writable and persistent through an OSTree 3-way merge at shutdown (`ostree-finalize-staged.service`). | Keeps `/etc/ssh/ssh_host_ed25519_key` for `ssh-to-age` decryption. Review the 3-way merge and rollback rules in Section 6.1. |
| `/var` | One persistent mount shared across all deployments; `bootc rollback` does not roll it back. | Holds `/var/lib/nixfleet/state.json`, `/var/lib/k0s`, `/var/lib/containerd`, and `/var/nix`. Image content in `/var` installs once on initial setup; use `tmpfiles.d` or `StateDirectory=`. |
| `/opt` | Read-only under composefs; frequently symlinked to `/var/opt` on Fedora and CentOS images. | Affects `/opt/kata`, `/opt/llama-rocm-rdna`, and `/opt/rocm-*`. Put binaries in `/opt` inside the image or mount them from `/var`. |
| `/home`, `/root`, `/srv` | Frequently symlinked to `/var/home`, `/var/roothome`, and `/var/srv`. | `/srv/models` and `/srv/installer` stay across upgrades. Note: `systemd-gpt-auto-generator` fails for `Type=home` if `/home` is a symlink ([bootc-installation.7](https://bootc.dev/bootc/bootc-installation.7.html)). |
| `/nix` | Supported only as a baked top-level mountpoint (`RUN mkdir -p /nix` in the Containerfile). | Runtime `mkdir /nix` and `chattr -i /` fail under composefs ([nix-installer#1445](https://github.com/DeterminateSystems/nix-installer/issues/1445)). Mount `/var/nix` or a different dataset onto `/nix` with `nix.mount`, and add SELinux `fcontext` rules because unknown root directories get `default_t`. |

### 2.4 Kernel, Initramfs, and `kargs.d`

- Put the kernel and initramfs at `/usr/lib/modules/$kver/vmlinuz` and `/usr/lib/modules/$kver/initramfs.img` (or `/boot/EFI/Linux/$kver.efi` for UKIs). Do not put split kernels in `/boot` ([bootc-initramfs.7](https://bootc.dev/bootc/bootc-initramfs.7.html)).
- To build the initramfs during an image build, give `$kver` directly: `env DRACUT_NO_XATTR=1 dracut -vf "/usr/lib/modules/${kver}/initramfs.img" "$kver"`.
- **Caution:** Do not run `rpm-ostree initramfs --enable` on a `bootc` host. It marks the deployment `incompatible`, and `bootc upgrade` refuses future updates ([bootc-initramfs.7](https://bootc.dev/bootc/bootc-initramfs.7.html)).
- Declare image-owned kernel arguments in `/usr/lib/bootc/kargs.d/*.toml`. Use Rust `std::env::consts::ARCH` names (`x86_64`, `aarch64`) ([bootc-kernel-arguments.7](https://bootc.dev/bootc/building/bootc-kernel-arguments.7.html)):

```toml
# /usr/lib/bootc/kargs.d/10-console.toml
kargs = ["console=ttyS0,115200n8"]
match-architectures = ["x86_64"]
```

- Set per-host kernel arguments at install time with `bootc install --karg=...`. On OSTree hosts, `rpm-ostree kargs` can change machine-local kargs. On composefs UKI hosts, use `bootc uki-addon` ([bootc-composefs.7](https://bootc.dev/bootc/bootc-composefs.7.html)).

## 3. Lifecycle, Verification, and Updates

### 3.1 Machine-Readable CLI API

`bootc` gives a Kubernetes-style `org.containers.bootc/v1` JSON and YAML API ([bootc-api.7](https://bootc.dev/bootc/bootc-api.7.html), [host-v1.schema.json](https://github.com/bootc-dev/bootc/blob/main/docs/src/host-v1.schema.json)):

- **`bootc status --format=json --format-version=1`** ([bootc-status.8](https://bootc.dev/bootc/man/bootc-status.8.html)): Always pass the two flags in automation because non-TTY output defaults to YAML. Find a `bootc` host when `status.booted != null`. Key fields include `spec.image`, `spec.bootOrder`, `status.booted`, `status.staged`, `status.rollback`, `status.rollbackQueued`, and per-entry `image.imageDigest`, `pinned`, `incompatible`, and `softRebootCapable`.
- **`bootc upgrade`** ([bootc-upgrade.8](https://bootc.dev/bootc/man/bootc-upgrade.8.html)):
  - `--check`: gets manifest metadata only.
  - `--download-only`: caches blobs without arming the next reboot.
  - `--from-downloaded`: stages the cached deployment without registry access.
  - `--apply`: reboots at once if an update staged. NixFleet must **not** pass `--apply` on guarded nodes so `control-plane-guard` controls the reboot.
  - `--soft-reboot=auto|required`: restarts userspace without a kernel reboot when supported.
  - `--from-delta=<PATH>`: applies an offline `oci-delta` artifact.
- **`bootc switch <TARGET>`** ([bootc-switch.8](https://bootc.dev/bootc/man/bootc-switch.8.html)):
  - Changes the tracked image reference while it keeps `/etc` and `/var`.
  - Supports **digest pins** (`registry.local/nixfleet/hyperscale@sha256:...`). When pinned to a digest, `bootc upgrade` does nothing, and NixFleet controls each version change through `bootc switch`.
  - Key flags: `--retain` (pins the active deployment), `--transport=registry|oci|oci-archive|containers-storage`, `--target-imgref=<REF>`, and `--enforce-container-sigpolicy`.
- **`bootc rollback [--apply]`** ([bootc-rollback.8](https://bootc.dev/bootc/man/bootc-rollback.8.html)): Exchanges the `booted` and `rollback` bootloader entries, drops any `staged` entry, and records `MESSAGE_ID=26f3b1eb24464d12aa5e7b544a6b5468`.
- **`bootc edit [-f <PATH>]`** ([bootc-edit.8](https://bootc.dev/bootc/man/bootc-edit.8.html)): Applies declarative `spec` changes on OSTree hosts (not available on native `composefs`).
- **`bootc usr-overlay`** ([bootc-usr-overlay.8](https://bootc.dev/bootc/man/bootc-usr-overlay.8.html)): Mounts a transient `tmpfs` overlay on `/usr` (default 50% of RAM) for emergency repair. A reboot discards `/usr` edits, but edits to `/etc` and `/var` stay.

### 3.2 Automatic Updates, Health Checks, and Auto-Rollback

- `bootc` includes `bootc-fetch-apply-updates.timer` and `.service` ([bootc-fetch-apply-updates.service.5](https://bootc.dev/bootc/man/bootc-fetch-apply-updates.service.5.html)).
- **Caution:** Disable `bootc-fetch-apply-updates.timer` on NixFleet-managed nodes. If it runs after a manual `bootc rollback`, it re-applies the broken tag on its next tick ([bootc-rollback.8](https://bootc.dev/bootc/man/bootc-rollback.8.html)), and its reboot bypasses `nixfleet-cp-guard`.
- For automatic rollback after a failed boot, combine OSTree BLS boot count ([ostree commit `08487091`](https://github.com/ostreedev/ostree/commit/08487091256b93493f8d692e37ab3d892c758da1)) with **`greenboot-rs`** ([github.com/fedora-iot/greenboot-rs](https://github.com/fedora-iot/greenboot-rs)). `greenboot-healthcheck.service` runs checks in `/etc/greenboot/check/required.d` before `boot-complete.target`. If a required check fails, `greenboot-rs` runs `red.d` and reboots into the previous deployment after `GREENBOOT_MAX_BOOT_ATTEMPTS`.
- NixFleet can call `$storePath/bin/nixfleet-verify-health` from `/etc/greenboot/check/required.d` so failed OS upgrades roll back automatically.

### 3.3 Signatures, Registry Auth, and Bandwidth Optimization

- **Signatures:** `bootc` reads `/etc/containers/policy.json` through `containers/image` (Sigstore/Cosign or GPG). Defaults do not require signatures. Set strict rules in `/etc/containers/policy.json` and pass `--enforce-container-sigpolicy` on `install` and `switch` ([bootc-security.7](https://bootc.dev/bootc/bootc-security.7.html)).
- **Auth and mirrors:** Put pull credentials in `/etc/ostree/auth.json` (`containers-auth.json(5)` format). Configure internal pull-through registries or TLS rules in `/etc/containers/registries.conf.d/*.conf` because `bootc` has no `--tls-verify=false` flag ([bootc-registries-and-offline.7](https://bootc.dev/bootc/bootc-registries-and-offline.7.html)).
- **Update bandwidth:** Standard Containerfiles invalidate lower layers when upper layers change. Rechunk built images with `rpm-ostree compose build-chunked-oci` or the distro-agnostic tool **[coreos/chunkah](https://github.com/coreos/chunkah)** so `ostree-rs-ext` caches unchanged package layers by digest. `zstd:chunked` adds HTTP range-request partial pulls, but `enable_partial_images=true` has an open bug during `bootc install` ([bootc#509](https://github.com/bootc-dev/bootc/issues/509)). Offline updates can use `--from-delta` ([bootc#2635](https://github.com/bootc-dev/bootc/pull/2635)).

## 4. Provisioning, Bare Metal, Encryption, and Storage

### 4.1 `bootc-image-builder` Deprecation and `bootc install`

- The standalone `osbuild/bootc-image-builder` repository is **deprecated** and merged into **[osbuild/image-builder](https://github.com/osbuild/image-builder)** (`--bootc-ref`, `--bootc-target-ref`, `--bootc-default-fs`) ([osbuild.org deprecation notice](https://osbuild.org/docs/bootc/deprecation-notice/)). `quay.io/centos-bootc/bootc-image-builder` stays supported for RHEL 10 compatibility.
- Each `bootc install` command must run from inside the target container image (for example `podman run --rm --privileged --pid=host --ipc=host -v /dev:/dev --security-opt label=type:unconfined_t <image> bootc install ...`) ([bootc-installation.7](https://bootc.dev/bootc/bootc-installation.7.html)):
  - **`bootc install to-disk <DEVICE>`**: Makes a simple GPT layout with UAPI Discoverable Partitions Specification (DPS) GUIDs, or runs `systemd-repart` with `--run-repart` ([bootc-install-to-disk.8](https://bootc.dev/bootc/man/bootc-install-to-disk.8.html)).
  - **`bootc install to-filesystem <ROOT_PATH>`**: Best choice for bare metal with RAID, LVM, LUKS2, or multiple data disks. External scripts partition, format, and mount the target; `bootc` writes the deployment and bootloader with `--root-mount-spec` and `--boot-mount-spec`.
  - **`bootc install to-existing-root`** (or `system-reinstall-bootc`): Changes an active host in place, clears `/boot` and ESP `EFI/` + `loader/`, and does not migrate `/etc` or SSH host keys ([bootc-install-to-existing-root.8](https://bootc.dev/bootc/man/bootc-install-to-existing-root.8.html)).
- Each install writes provenance metadata to `/sysroot/.bootc-aleph.json`.

### 4.2 Bare-Metal PXE Workflows

Upstream documents three bare-metal install paths ([docs.fedoraproject.org/en-US/bootc/bare-metal](https://docs.fedoraproject.org/en-US/bootc/bare-metal/)):

1. **Anaconda PXE + Kickstart (`ostreecontainer --url <image>`):** Kickstart partitions disks and calls `bootc install to-filesystem` through Anaconda.
2. **Pre-baked `anaconda-iso`:** Built with `osbuild/image-builder` for virtual media or offline installs.
3. **Custom live PXE image + `bootc install to-filesystem`:** Fits NixFleet's `pixiecore` + `pxe-api.py` + `darkhttpd` server ([modules/installer.nix](../modules/installer.nix), [installer/pxe-api.py](../installer/pxe-api.py)). The live image partitions the OS disks (mdadm RAID1 + LUKS2 + `ext4` or `btrfs`), runs `podman run --privileged ... <image> bootc install to-filesystem /mnt`, and replaces `debootstrap`, `curtin`, and `nixfleet-late-commands.sh`.

### 4.3 Disk Encryption (LUKS2 and TPM2)

- **Caution:** Do not use `bootc install to-disk --block-setup tpm2-luks` for new nodes. Upstream plans to deprecate it because of `libdevmapper` udev deadlocks in containers ([bootc#2089](https://github.com/bootc-dev/bootc/issues/2089)) and missing PCR or recovery-key controls ([bootc-filesystem-encryption.7](https://bootc.dev/bootc/bootc-filesystem-encryption.7.html)).
- **Recommended procedure:** Create LUKS2 externally before `bootc install to-filesystem`, enroll TPM2 with `systemd-cryptenroll` (on nodes with a TPM) or `clevis` (Tang NBDE on nodes without a TPM), mount an unencrypted `/boot`, and pass `--boot-mount-spec UUID=... --karg=luks.uuid=... --karg=root=UUID=...`.
- On sealed UKI (`composefs`) hosts, `systemd-stub` measures extra kernel command-line arguments and UKI addons into **PCR 12** without a change to PCR 7. TPM2 unlock policies on sealed UKI hosts must bind PCR 12 ([bootc-composefs.7](https://bootc.dev/bootc/bootc-composefs.7.html)).

### 4.4 Root Filesystems and ZFS Status

- `bootc install to-disk --filesystem` supports **`ext4`**, **`xfs`**, and **`btrfs`** ([bootc-install-to-disk.8](https://bootc.dev/bootc/man/bootc-install-to-disk.8.html)).
- `ext4` (with `-O verity`) and `btrfs` support `fs-verity`. `xfs` does not support `fs-verity` and cannot run sealed `composefs` UKIs.
- **ZFS root status:**
  - `to-disk` and Tier-1 upstream base images do not include OpenZFS because of CDDL licensing.
  - PR [bootc#2138](https://github.com/bootc-dev/bootc/pull/2138) (merged 2026-04-16) fixed `lsblk` errors on ZFS roots for `bootc status` and `bootc upgrade` after `bootc install to-filesystem`.
  - But OpenZFS does not implement `fs-verity` (so sealed `composefs` cannot work), OSTree on ZFS has documented slowness ([ostree#2227](https://github.com/ostreedev/ostree/issues/2227)), `bootc-image-builder` on a ZFS host has loop-device hangs ([bootc#1370](https://github.com/bootc-dev/bootc/issues/1370)), and Podman `driver = "zfs"` breaks LBI storage on `/run/bootc/storage` unless `STORAGE_DRIVER=overlay` is set ([bootc#1677](https://github.com/bootc-dev/bootc/issues/1677)).
- **Fleet storage plan:** Put the `bootc` OS root on **`ext4` (`-O verity`) or `btrfs`** (on mdadm RAID1 where dual OS disks exist). Keep **ZFS for data pools** (`scratch`, `linstor`) with prebuilt `zfs.ko` in the image.

## 5. Distro, Hardware, and Nix Ecosystem

### 5.1 Base Image Support Matrix

| Distro | Support Status | Primary Reference |
| --- | --- | --- |
| Fedora | Official (Tier 1) | `quay.io/fedora/fedora-bootc` ([docs.fedoraproject.org/en-US/bootc/base-images](https://docs.fedoraproject.org/en-US/bootc/base-images/)) |
| CentOS Stream 9 / 10 | Official (Tier 1) | `quay.io/centos-bootc/centos-bootc` ([gitlab.com/redhat/centos-stream/containers/bootc](https://gitlab.com/redhat/centos-stream/containers/bootc)) |
| RHEL 9.6 / 10 Image Mode | GA | `registry.redhat.io/rhel10/rhel-bootc` ([RHEL 10 Image Mode Docs](https://docs.redhat.com/en/documentation/red_hat_enterprise_linux/10/html/using_image_mode_for_rhel_to_build_deploy_and_manage_operating_systems/index)) |
| Universal Blue (uBlue) | Production community | [github.com/ublue-os/main](https://github.com/ublue-os/main), [github.com/ublue-os/akmods](https://github.com/ublue-os/akmods) |
| AlmaLinux 9 / 10 | Official experimental | `quay.io/almalinuxorg/almalinux-bootc` ([github.com/AlmaLinux/bootc-images](https://github.com/AlmaLinux/bootc-images)) |
| Ubuntu / Debian | Experimental community POC only | No Canonical or Debian base image. Community POC in [github.com/bootcrew/mono](https://github.com/bootcrew/mono); blocked by [bootupd#468](https://github.com/coreos/bootupd/issues/468) and [bootc#2600](https://github.com/bootc-dev/bootc/pull/2600). |
| NVIDIA DGX OS | Unsupported | Ubuntu derivative owned by NVIDIA DGX Dashboard and `fwupdmgr`. No `bootc` image exists. |

### 5.2 Out-of-Tree Kernel Modules and GPUs

Runtime DKMS and `akmods.service` fail on a read-only `/usr/lib/modules`. You must build or install each out-of-tree kernel module in the Containerfile against the exact image kernel version (`$kver`):

- **OpenZFS (`zfs.ko`) and DRBD (`drbd.ko`) on hyperscale nodes:** Today, [modules/hyperscale.nix](../modules/hyperscale.nix#L436-L451) installs `zfsutils-linux` and `linux-headers-$(uname -r)` with `apt` so Piraeus's `drbd-module-loader` compiles DRBD on the live host. On `bootc`, build or import prebuilt `zfs.ko` (for example from `ublue-os/akmods`) and `drbd.ko` (for the image kernel) in the Containerfile, run `depmod -a "$kver"`, and configure Piraeus to use the host DRBD module.
- **AMD ROCm (`amdgpu`):** Do not use `amdgpu-dkms` in `bootc` builds. Use the in-tree `amdgpu` driver from a modern Fedora or CentOS/uBlue kernel. Put userspace ROCm/HIP libraries and custom `llama-server` binaries in the OCI image or in Nix closures with `/dev/kfd` and `/dev/dri` access.
- **NVIDIA CUDA (x86_64 and ARM64):** Install prebuilt `nvidia-driver` RPMs and `nvidia-container-toolkit` during the Containerfile build ([fedora/bootc/examples nvidia/Containerfile](https://gitlab.com/fedora/bootc/examples/-/blob/main/nvidia/Containerfile)), or import kernel-matched `ublue-os/akmods` images and rebuild initramfs. Keep DGX Spark nodes off `bootc` because they lack BMC/KVM recovery and rely on factory NVIDIA DGX OS updates.

### 5.3 Nix and `bootc` Together

- **Install Nix on a `bootc` host:** `DeterminateSystems/nix-installer`'s legacy OSTree planner fails on Fedora 42+ composefs because `chattr -i /` cannot create `/nix` at runtime ([nix-installer#1445](https://github.com/DeterminateSystems/nix-installer/issues/1445)). Running it inside Containerfiles also hits open bugs ([nix-installer#1645](https://github.com/DeterminateSystems/nix-installer/issues/1645)). Bake `RUN mkdir -p /nix` into the `bootc` image, add a systemd `nix.mount` unit that bind-mounts `/var/nix` (or a dedicated partition) to `/nix`, declare `nixbld*` users in `sysusers.d`, create `/var/nix` in `tmpfiles.d`, install `nix-daemon` in `/usr`, and add SELinux `fcontext` rules for `/nix/store`.
- **Build `bootc` images with Nix:** Two early-stage projects exist: [nix-caliga/nix-caliga](https://github.com/nix-caliga/nix-caliga) (NixOS-like modules over `fedora-bootc` and `almalinux-bootc` with `streamLayeredImage`) and [yeetypete/nixos-bootc](https://github.com/yeetypete/nixos-bootc) (NixOS inside sealed composefs UKIs). `nix-caliga` found that a large `/nix/store` directly inside an **OSTree** `bootc` image can hit filesystem hardlink limits unless the host uses XFS or native `composefs`.

| Area | NixOS | `bootc` (Pure Image) | `bootc` + NixFleet Hybrid |
| --- | --- | --- | --- |
| Delivery format | Nix closures (`nix copy`) | OCI images + registry | OCI registry (OS and kernel) + Nix closures (apps and configs) |
| Integrity and sealing | Store hashes + generations | Atomic A/B + optional `fs-verity` and sealed UKI | Immutable OS + reproducible Nix userland |
| Distro and SELinux | NixOS only | RHEL, CentOS, Fedora, SELinux Enforcing, FIPS | Enterprise kernel and SELinux + Nix fleet modules |
| Rollback scope | OS + `/etc` + services together | `/usr` + kernel + `/etc` snapshot (`/var` not included) | OS rollback and Nix generation rollback stay separate unless NixFleet coordinates them |
| Iteration speed | Fast (`nixos-rebuild switch`, no reboot for services) | Slow (OCI build, push, and reboot for config edits) | Fast for Nix configs and services; reboot only for OS or kernel updates |

## 6. Operational Limits and Risks for NixFleet

### 6.1 `/etc` 3-Way Merge and Rollback Rules

- OSTree calculates the `/etc` 3-way merge against `/usr/etc` from both content and metadata (`uid`, `gid`, xattrs) ([bootc-filesystem.7](https://bootc.dev/bootc/bootc-filesystem.7.html)). Inspect drift with `ostree admin config-diff`.
- **Frozen OS defaults:** If NixFleet edits or changes ownership on an image-shipped `/etc` file (such as `/etc/ssh/sshd_config` or `/etc/nsswitch.conf`), OSTree treats it as locally changed. Future upstream OS security updates to that file will not apply.
- **Rollback removes newer `/etc` edits:** `bootc rollback` restores the previous deployment's `/etc` verbatim ([bootc-rollback.8](https://bootc.dev/bootc/man/bootc-rollback.8.html)). Any `/etc` change that NixFleet wrote after the failed upgrade disappears after rollback until NixFleet runs activation again.
- **Mitigation:** Write NixFleet configs to drop-in directories (`/etc/<service>.d/*.conf`, `/etc/systemd/system/`) and leave base-image files untouched. Declare system users with `sysusers.d` ([bootc-users-and-groups.7](https://bootc.dev/bootc/building/bootc-users-and-groups.7.html)), or set `[etc] transient = true` and write NixFleet `/etc` files at boot.

### 6.2 `systemd-sysext` Stack Limit vs. Nix Closures

Linux limits OverlayFS stacking to `FILESYSTEM_MAX_STACK_DEPTH = 2`. Because `composefs` uses OverlayFS, `root.transient` or `etc.transient` plus `systemd-sysext` can go past depth 2 and fail to mount ([bootc-filesystem.7](https://bootc.dev/bootc/bootc-filesystem.7.html)). `sysext` binaries also break when base-image shared libraries change ([bootc-systemd-particles.7](https://bootc.dev/bootc/bootc-systemd-particles.7.html)). Self-contained Nix closures under `/nix/store` avoid these two limits.

### 6.3 Kubernetes (`k0s`, `containerd`, Kata) and SELinux

- On Fedora, CentOS Stream, and RHEL `bootc` images, SELinux runs in Enforcing mode. `k0s` extracts `containerd` and `runc` into `/var/lib/k0s/bin/` at runtime, which causes AVC denials unless the image includes `semanage fcontext` rules for `container_runtime_exec_t` and `container_var_lib_t` ([docs.k0sproject.io/stable/selinux](https://docs.k0sproject.io/stable/selinux/)). Kata Containers also needs `container-selinux` and virtualization policies.
- Keep all Kubernetes state under `/var` (`/var/lib/k0s`, `/var/lib/containerd`, `/var/lib/kubelet`). Symlink legacy writable paths (such as `/opt/cni -> /var/opt/cni`) in the Containerfile.
- **Daemon `exec` limit under SELinux:** `bootc` transitions into `install_t` when systemd runs `ExecStart=/usr/bin/bootc`. When a wrapper script or agent such as `nixfleet-pull` calls `bootc` from `unconfined_service_t`, `bootc` copies and re-execs itself in `$TMPDIR`. That fails if `$TMPDIR` is mounted `noexec` (`MESSAGE_ID=6ef49a449e1140d8835ada26ce80e0b9`) ([bootc-compatible-images.7](https://bootc.dev/bootc/bootc-compatible-images.7.html)). Call `bootc` through `systemd-run` or add an SELinux transition rule.

### 6.4 Logically Bound Images (`/usr/lib/bootc/bound-images.d/`)

Logically Bound Images (LBI) let `bootc` pre-pull Quadlet `.image` and `.container` images into `/usr/lib/bootc/storage` during OS upgrades ([bootc-logically-bound-images.7](https://bootc.dev/bootc/bootc-logically-bound-images.7.html)).
Do **not** depend on LBI for NixFleet Kubernetes or `composefs` workloads today:

- LBI is not available on native `composefs` ([bootc#2540](https://github.com/bootc-dev/bootc/issues/2540)).
- `fs-verity` does not cover LBI storage.
- Anaconda does not support LBI ([anaconda#5197](https://github.com/rhinstaller/anaconda/discussions/5197)).
- LBI supports rootful Podman only and breaks with Podman `driver = "zfs"` ([bootc#1677](https://github.com/bootc-dev/bootc/issues/1677)).
- Never add `/usr/lib/bootc/storage` globally to `/etc/containers/storage.conf`, because `bootc` garbage collection can remove layers shared with floating containers.

## 7. How to Integrate `bootc` with NixFleet

### 7.1 Current Ubuntu Maintenance Problems That `bootc` Fixes

NixFleet's Ubuntu OS maintenance has five recurring problems in the current codebase:

1. **No atomic OS rollback:** `nixfleet rollback` ([deployer.go](../cmd/nixfleet/internal/nix/deployer.go#L233-L364)) rolls back only the Nix profile and managed files. It cannot undo a broken kernel, `apt upgrade`, or failed `do-release-upgrade`.
2. **Multi-hop EOL release upgrades and `/boot` limits:** [osupdate/release.go](../cmd/nixfleet/internal/osupdate/release.go) chains `sources.list` rewrites and intermediate reboots (`MinFreeBootMB = 350`). `do-release-upgrade` also disables third-party repos such as AMD ROCm.
3. **Initramfs and kernel-module churn:** [modules/tpm2-unlock.nix](../modules/tpm2-unlock.nix#L91-L149) edits `initramfs-tools` scripts with `sed` and runs `update-initramfs -u -k all` on each apply, while [installer/hyperscale-install.sh](../installer/hyperscale-install.sh) uses `dracut` on Ubuntu 26.04. [modules/hyperscale.nix](../modules/hyperscale.nix#L436-L451) also needs runtime `linux-headers-$(uname -r)` for DRBD compilation.
4. **In-place distro regressions:** Package upgrades broke `containerd` (AppArmor 5.0.2 in [modules/containerd-apparmor.nix](../modules/containerd-apparmor.nix)), wildcard sudoers (`sudo-rs` in [installer/nixfleet-late-commands.sh](../installer/nixfleet-late-commands.sh#L105-L107)), and `/etc/update-motd.d/*` permissions.
5. **Custom bare-metal installers:** Hyperscale nodes bypass Ubuntu autoinstall and use manual `debootstrap` runs through [installer/hyperscale-install.sh](../installer/hyperscale-install.sh).

### 7.2 Architecture Options

| Option | How It Works | Advantages | Drawbacks |
| --- | --- | --- | --- |
| **Option A: Hybrid (`bootc` OS + NixFleet overlay)** *(Recommended Phase 1)* | `bootc` manages the immutable OS, kernel, kmods (`zfs.ko`, `drbd.ko`), SELinux policy, and atomic OS rollback. NixFleet manages digest-pinned `bootc switch` upgrades, `control-plane-guard` reboots, `/nix` closures, secrets, and drop-in configs and systemd units. | Keeps almost all NixFleet modules and fast SSH or pull-mode updates without a reboot for config changes. Fixes Ubuntu OS upgrade and rollback failures at once. | Two layers to manage (OS image + Nix generation). Needs `/nix` mount, SELinux labels, and `/etc` drop-in discipline. |
| **Option B: Pure Image Mode (Nix-built OCI + `bootc`)** *(Optional Phase 2)* | NixFleet compiles host packages, `/etc`, units, `sysusers.d`, `tmpfiles.d`, `k0s`, and `kata` into OCI layers (with `nix2container` from [flake.nix](../flake.nix#L11-L14)), pushes to a fleet registry, and runs `bootc switch` + reboot. | One atomic artifact and rollback unit; no Nix daemon on hosts; no runtime drift. | Each config or flag edit needs an image build, push, and reboot (slow for LLM tuning). Still needs boot-time secret decryption. |
| **Option C: `osupdate` Driver Only** | Keep NixFleet backends unchanged; add only a `bootc` driver in `internal/osupdate` and `internal/reboot`. | Smallest Go diff. | Leaves `compile.nix`, `safeActivationPaths`, `pki/deployer.go`, and `preflight` broken on `bootc` hosts. |

### 7.3 Codebase Integration Seams in NixFleet

To implement **Option A (Hybrid Mode)**, update these six areas in `nixfleet`:

1. **Base type and inventory schema:**
   - Add `"bootc"` to `nixfleet.host.base` in [modules/nixfleet/options.nix](../modules/nixfleet/options.nix#L295-L330). Add `nixfleet.bootc` options (`image`, `transport`, `enforceSigPolicy`, `autoStage`).
   - Add `BaseBootc = "bootc"` in [cmd/nixfleet/internal/inventory/base.go](../cmd/nixfleet/internal/inventory/base.go#L5-L67) with `SupportsOSUpdates("bootc") == true` and `IsAptManaged("bootc") == false`. Update validation in [inventory/loader.go](../cmd/nixfleet/internal/inventory/loader.go#L245-L256) and structs in [inventory/types.go](../cmd/nixfleet/internal/inventory/types.go#L4-L40).

2. **OS update subsystem (`internal/osupdate`):**
   - [osupdate/update.go](../cmd/nixfleet/internal/osupdate/update.go), `filterOSUpdateHosts` in [cmd/nixfleet/main.go](../cmd/nixfleet/main.go#L718-L729), and [internal/server/scheduler.go](../cmd/nixfleet/internal/server/scheduler.go#L155-L188) previously hardcoded `inventory.BaseUbuntu` and APT commands; they now filter by `host.SupportsOSUpdates()` and dispatch through per-base drivers (`ubuntu` and `kairos`).
   - Extend the per-base driver interface with a `bootc` driver:
     - `check` runs `bootc status --format=json --format-version=1` and `bootc upgrade --check`.
     - `apply` stages updates with `bootc upgrade` (or `bootc switch <image@sha256:...>`) **without `--apply`**, so NixFleet controls the reboot.
     - `switch` (or `release-upgrade`) runs `bootc switch <target-image>`. This replaces multi-hop `do-release-upgrade` with one atomic switch.
     - `rollback` runs `bootc rollback` followed by a coordinated reboot.

3. **Reboot orchestration and `control-plane-guard`:**
   - Update `CheckRebootRequired` in [internal/reboot/reboot.go](../cmd/nixfleet/internal/reboot/reboot.go#L71-L86) and `CheckRebootNeeded` in [internal/nix/deployer.go](../cmd/nixfleet/internal/nix/deployer.go#L367-L424) to parse `bootc status --format=json --format-version=1`. Report reboot needed when `status.staged != null` (both functions already normalize `dgx` via `inventory.NormalizeBase` and check `kairos`).
   - [modules/control-plane-guard.nix](../modules/control-plane-guard.nix) and `ssh.RebootCommand` ([internal/ssh/client.go](../cmd/nixfleet/internal/ssh/client.go#L451-L468)) work unchanged on `bootc` if `bootc` does not reboot directly (`--apply` omitted), `/var/lib/nixfleet/cp-guard.reboot` stays in `/var`, and `nixfleet-cp-guard` lives in `/usr/sbin` or writable `/var/usrlocal/sbin`.

4. **Host state schema (`internal/state`):**
   - `/var/lib/nixfleet/state.json` stays across `bootc` upgrades and rollbacks.
   - Add a `Bootc *BootcState` field alongside `Kairos *KairosState` on `HostState` in [internal/state/state.go](../cmd/nixfleet/internal/state/state.go#L40-L108) to store `BootedImage`, `BootedDigest`, `StagedImage`, `StagedDigest`, `RollbackImage`, `RollbackDigest`, and `Pinned`.
   - [backends/ubuntu/compile.nix](../backends/ubuntu/compile.nix#L1284) now emits `"base": "${cfg.host.base}"`.

5. **Backend activation, preflight, PKI, and secrets:**
   - **`safeActivationPaths` symlink conflict:** [lib/activation-paths.sh](../lib/activation-paths.sh#L24-L27) rejects any path with a symlink ancestor. On `bootc` images where `/usr/local -> /var/usrlocal` or `/opt -> /var/opt`, activation fails for `/usr/local/bin/k0s`, `/usr/local/sbin/nixfleet-cp-guard`, `/usr/local/bin/nixfleet-pull`, and `/opt/kata`. Target `/var/usrlocal/...` and `/var/opt/...`, or bake static binaries into `/usr` in the `bootc` image.
   - **Skip APT steps:** When `base == "bootc"`, skip Step 9b (`nixfleet.apt`) in [backends/ubuntu/compile.nix](../backends/ubuntu/compile.nix) and fail evaluation in [modules/nixfleet/assertions.nix](../modules/nixfleet/assertions.nix) if `nixfleet.apt` options are set.
   - **CA trust updates:** [internal/pki/deployer.go](../cmd/nixfleet/internal/pki/deployer.go#L271-L281) hardcodes `/usr/local/share/ca-certificates/` and `update-ca-certificates` for `BaseUbuntu` (including `dgx` and `kairos`). On Fedora, CentOS, and RHEL `bootc`, write to `/etc/pki/ca-trust/source/anchors/` and run `update-ca-trust`.
   - **Preflight checks:** Add `BaseBootc` in [internal/preflight/checks.go](../cmd/nixfleet/internal/preflight/checks.go#L54) to check `bootc status --format=json`, `/var` free space, and (in Hybrid Mode) `nix-daemon` plus the `/nix` mount.
   - **Boot-time secret decryption:** Decrypted secrets in `/run/nixfleet-secrets` live on `tmpfs` and disappear on each `bootc` upgrade reboot. Add a `nixfleet-secrets-decrypt.service` (`Before=k0scontroller.service k0sworker.service`) that decrypts `.age` payloads from `/etc/ssh/ssh_host_ed25519_key` on boot.

6. **PXE installer integration (`installer/`):**
   - Add a `bootc-install` mode to [installer/pxe-api.py](../installer/pxe-api.py#L288-L420) (alongside `build_kairos_install_config`) that boots a minimal live kernel and initrd with `podman`, formats OS disks (`ext4 -O verity` or `btrfs` + LUKS2 + optional TPM2 or Clevis), runs `bootc install to-filesystem /mnt`, and puts the host SSH key and `/etc/ostree/auth.json` on the target.

### 7.4 Fleet Applicability and Phased Rollout

| Fleet Node Class | Fit for `bootc` | Migration Notes |
| --- | --- | --- |
| **ROCm LLM inference nodes** (AMD Ryzen AI MAX+ 395, `gfx1151`) | **Best pilot** | Bake a modern kernel (`amdgpu`), ROCm userspace, custom `llama-server`, and `k0s` into one versioned OCI image. Keep `/srv/models` on persistent storage. Roll back at once if a kernel or ROCm update breaks `gfx1151`. |
| **PXE / DNS / Dolt utility node** | **Good second step** | Replaces `initramfs-tools` ZFS `sed` hooks with standard LUKS2 + `systemd-cryptenroll` on an `ext4` or `btrfs` root. Keep `/srv/installer` and Dolt data on persistent volumes. |
| **Hyperscale k0s workers and HA control-plane nodes** (LINSTOR/DRBD, Kata, KubeVirt) | **High value, moderate effort** | Removes manual `hyperscale-install.sh`, `/boot` space errors, and risky in-place upgrades on 3-node etcd quorum. Needs: (1) OS mirror on `ext4` or `btrfs` with `scratch` and `linstor` pools kept on ZFS; (2) prebuilt `zfs.ko` and `drbd.ko` baked into the image; (3) `k0s` and Kata SELinux `fcontext` rules. |
| **NVIDIA DGX Spark nodes** (`base: dgx`, ARM64 GB10) | **Do not migrate** | Keep on `base: dgx`. Factory NVIDIA DGX OS owns kernel, ConnectX-7 fabric, and firmware (`fwupdmgr`), and nodes have no BMC/KVM recovery. |
| **macOS workstation and Synology NAS** | **Not applicable** | Keep on `darwin` and `synology` backends. |

**Phased rollout steps:**

1. **Build the base image and registry flow:** Publish a `nixfleet-bootc` OCI image from `quay.io/centos-bootc/centos-bootc:stream10` or `quay.io/fedora/fedora-bootc`. Include the `/nix` mountpoint, `nix.mount`, `nix-daemon`, `k0s` SELinux `fcontext` rules, `greenboot-rs`, `bootc container lint` in CI, and a disabled `bootc-fetch-apply-updates.timer`.
2. **Add the NixFleet Go seams:** Implement `BaseBootc`, the `osupdate` `bootc` driver (`status`, `upgrade`, digest-pinned `switch`, `rollback`), `BootcState`, reboot checks, `update-ca-trust`, `safeActivationPaths` symlink handling, and boot-time `/run/nixfleet-secrets` decryption.
3. **Run a pilot node:** Provision one ROCm inference node (or a test VM with `bootc install to-disk --via-loopback`) through the new `bootc-install` PXE mode. Test `nixfleet apply`, digest-pinned `os-update`, `greenboot-rs` auto-rollback, and `nixfleet rollback`.
4. **Build the hyperscale image variant:** Add CI builds for kernel-matched `zfs.ko` and `drbd.ko` plus `coreos/chunkah` layer rechunking. Migrate one hyperscale worker first, then roll through the 3-node k0s control-plane one node at a time under `control-plane-guard`.

## 8. Primary Sources

### Upstream `bootc` and Ecosystem Documentation
- `bootc` `v1.17.7` release and stability policy: [github.com/bootc-dev/bootc/releases/tag/v1.17.7](https://github.com/bootc-dev/bootc/releases/tag/v1.17.7), [RELEASES.md](https://github.com/bootc-dev/bootc/blob/main/RELEASES.md#stability-guarantees)
- CNCF Sandbox listing: [cncf.io/projects/bootc](https://www.cncf.io/projects/bootc/)
- Architecture and storage: [bootc-relationships.7](https://bootc.dev/bootc/bootc-relationships.7.html), [bootc-container-storage.7](https://bootc.dev/bootc/bootc-container-storage.7.html), [bootc-composefs.7](https://bootc.dev/bootc/bootc-composefs.7.html), [bootc-compatible-images.7](https://bootc.dev/bootc/bootc-compatible-images.7.html)
- Filesystem, initramfs, users, and kernel args: [bootc-filesystem.7](https://bootc.dev/bootc/bootc-filesystem.7.html), [bootc-building-images.7](https://bootc.dev/bootc/building/bootc-building-images.7.html), [bootc-initramfs.7](https://bootc.dev/bootc/bootc-initramfs.7.html), [bootc-kernel-arguments.7](https://bootc.dev/bootc/building/bootc-kernel-arguments.7.html), [bootc-users-and-groups.7](https://bootc.dev/bootc/building/bootc-users-and-groups.7.html)
- CLI and API schema: [bootc-api.7](https://bootc.dev/bootc/bootc-api.7.html), [host-v1.schema.json](https://github.com/bootc-dev/bootc/blob/main/docs/src/host-v1.schema.json), [bootc-status.8](https://bootc.dev/bootc/man/bootc-status.8.html), [bootc-upgrade.8](https://bootc.dev/bootc/man/bootc-upgrade.8.html), [bootc-switch.8](https://bootc.dev/bootc/man/bootc-switch.8.html), [bootc-rollback.8](https://bootc.dev/bootc/man/bootc-rollback.8.html), [bootc-edit.8](https://bootc.dev/bootc/man/bootc-edit.8.html), [bootc-usr-overlay.8](https://bootc.dev/bootc/man/bootc-usr-overlay.8.html)
- Updates, security, and failure recovery: [bootc-upgrades.7](https://bootc.dev/bootc/bootc-upgrades.7.html), [bootc-fetch-apply-updates.service.5](https://bootc.dev/bootc/man/bootc-fetch-apply-updates.service.5.html), [bootc-boot-failure-detection.7](https://bootc.dev/bootc/bootc-boot-failure-detection.7.html), [bootc-security.7](https://bootc.dev/bootc/bootc-security.7.html), [bootc-registries-and-offline.7](https://bootc.dev/bootc/bootc-registries-and-offline.7.html), [bootc-logically-bound-images.7](https://bootc.dev/bootc/bootc-logically-bound-images.7.html), [bootc-systemd-particles.7](https://bootc.dev/bootc/bootc-systemd-particles.7.html), [fedora-iot/greenboot-rs](https://github.com/fedora-iot/greenboot-rs)
- Installation, bootloaders, and encryption: [bootc-installation.7](https://bootc.dev/bootc/bootc-installation.7.html), [bootc-install-to-disk.8](https://bootc.dev/bootc/man/bootc-install-to-disk.8.html), [bootc-install-to-existing-root.8](https://bootc.dev/bootc/man/bootc-install-to-existing-root.8.html), [bootc-bootloaders.7](https://bootc.dev/bootc/bootc-bootloaders.7.html), [bootc-filesystem-encryption.7](https://bootc.dev/bootc/bootc-filesystem-encryption.7.html), [osbuild/image-builder deprecation notice](https://osbuild.org/docs/bootc/deprecation-notice/), [Fedora bootc bare-metal docs](https://docs.fedoraproject.org/en-US/bootc/bare-metal/)
- Chunking, ZFS, k0s, GPUs, and Nix integrations: [coreos/chunkah](https://github.com/coreos/chunkah), [bootc#2138 (ZFS root fix)](https://github.com/bootc-dev/bootc/pull/2138), [docs.k0sproject.io/stable/selinux](https://docs.k0sproject.io/stable/selinux/), [fedora/bootc/examples nvidia](https://gitlab.com/fedora/bootc/examples/-/blob/main/nvidia/Containerfile), [ublue-os/akmods](https://github.com/ublue-os/akmods), [bootcrew/mono](https://github.com/bootcrew/mono), [nix-installer#1445](https://github.com/DeterminateSystems/nix-installer/issues/1445), [nix-caliga/nix-caliga](https://github.com/nix-caliga/nix-caliga), [yeetypete/nixos-bootc](https://github.com/yeetypete/nixos-bootc)

### Local NixFleet Codebase Files
- [flake.nix](../flake.nix)
- [modules/nixfleet/options.nix](../modules/nixfleet/options.nix)
- [backends/ubuntu/compile.nix](../backends/ubuntu/compile.nix)
- [lib/activation-paths.sh](../lib/activation-paths.sh)
- [modules/control-plane-guard.nix](../modules/control-plane-guard.nix)
- [modules/hyperscale.nix](../modules/hyperscale.nix)
- [modules/tpm2-unlock.nix](../modules/tpm2-unlock.nix)
- [modules/installer.nix](../modules/installer.nix) and [installer/pxe-api.py](../installer/pxe-api.py)
- [cmd/nixfleet/internal/inventory/base.go](../cmd/nixfleet/internal/inventory/base.go)
- [cmd/nixfleet/internal/osupdate/update.go](../cmd/nixfleet/internal/osupdate/update.go) and [cmd/nixfleet/internal/osupdate/release.go](../cmd/nixfleet/internal/osupdate/release.go)
- [cmd/nixfleet/internal/reboot/reboot.go](../cmd/nixfleet/internal/reboot/reboot.go)
- [cmd/nixfleet/internal/state/state.go](../cmd/nixfleet/internal/state/state.go)
- [cmd/nixfleet/internal/nix/deployer.go](../cmd/nixfleet/internal/nix/deployer.go)
- [cmd/nixfleet/internal/preflight/checks.go](../cmd/nixfleet/internal/preflight/checks.go)
- [cmd/nixfleet/internal/pki/deployer.go](../cmd/nixfleet/internal/pki/deployer.go)
