# Research: Kairos for NixFleet and `k0s` in AWS

This document gives primary-source research on **Kairos** (`v4.9.3`, Apache-2.0, CNCF Sandbox) and describes two integration designs:

1. Use Kairos to keep Ubuntu-based bare-metal nodes up to date with NixFleet.
2. Run Kairos with `k0s` in AWS (AMI builds, cluster bootstrap, and Day-2 upgrades).

All upstream facts match `kairos-io/kairos` `v4.9.3` (2026-12-14), `kairos-io/cluster-api-provider-kairos` `v0.3.2` (2026-12-13), and `mudler/yip` `v1.27.2`.
For a comparison with `bootc`, see [docs/bootc.md](bootc.md).

## 1. Summary

- **Why Kairos fits NixFleet:** Kairos keeps **Ubuntu 24.04 and 26.04** (`apt`, OpenZFS, AppArmor, no SELinux migration), builds OS images from standard Dockerfiles (`kairos-init`), provides atomic A/B upgrades, and ships a first-class `k0s` provider.
- **Stage-only upgrades match `control-plane-guard`:** `kairos-agent upgrade --source oci:...` defaults to `Reboot: false`. It stages the new image, swaps `active.img` and `passive.img`, and exits `0` without a reboot so NixFleet controls the reboot window.
- **Key bare-metal limits:** `/etc` resets on reboot outside allowlisted bind-mounts (unlike `bootc` 3-way merge), `/var/lib/nixfleet` and `/nix` must be added to `bind_mounts`, software `mdadm` RAID1 is unsupported for `COS_STATE` (`kairos#3870`), and unattended disk encryption needs TPM 2.0.
- **Key AWS finding:** `mudler/yip` `v1.27.2` (`provider_aws.go`) uses **IMDSv1 only**. EC2 instances with `HttpTokens=required` fail with HTTP `401` and never load `user-data` unless you patch `yip` or add an IMDSv2 fetch hook to the Ubuntu image.

## 2. Kairos v4 Architecture and Persistence Model

In v4, Kairos merged `agent`, `immucore`, `kairos-init`, `auroraboot`, `provider` (`k3s` and `k0s`), `kcrypt`, and `installer` into one Go monorepo ([github.com/kairos-io/kairos](https://github.com/kairos-io/kairos)).
Upstream CI now publishes Hadron images only; teams build Ubuntu 24.04 and 26.04 images with **`kairos-init`** (BYOI) ([aws.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/installation/cloud-servers/aws.md)).

### 2.1 Partition Layout and A/B Images

A standard GRUB install creates five GPT partitions ([immutable.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/architecture/immutable.md)):

| Partition Label | Mount / Role | Contents |
| --- | --- | --- |
| `COS_GRUB` | ESP (FAT32) or BIOS boot (`EF02`) | Bootloader and GRUB entries |
| `COS_OEM` | `/oem` (`ext4`) | Persistent cloud-configs (`90_custom.yaml`, `95_userdata`, `10_user_custom_mounts.yaml`, `grubenv`) |
| `COS_RECOVERY` | Mounted during reset or recovery upgrade | `cOS/recovery.squashfs` (or `.img`) |
| `COS_STATE` | `/run/initramfs/cos-state` (`ext4`) | Loopback images: `cOS/active.img`, `cOS/passive.img`, and temporary `cOS/transition.img` (size must be at least 3x image size) |
| `COS_PERSISTENT` | `/usr/local` (`ext4`) | Persistent data and bind-mount backing directories under `/usr/local/.state/<path>.bind` |

### 2.2 Ephemeral vs. Persistent Paths and `/etc` Behavior

Default layout rules live in [00_rootfs.yaml](https://github.com/kairos-io/kairos/blob/master/kairos-init/pkg/bundled/cloudconfigs/00_rootfs.yaml) and [01_extra_binds.yaml](https://github.com/kairos-io/kairos/blob/master/kairos-init/pkg/bundled/cloudconfigs/01_extra_binds.yaml):

- Root `/` is read-only.
- `RW_PATHS` (`/var`, `/etc`, `/srv`) are writable **`tmpfs:25%` overlays** that reset on reboot.
- `PERSISTENT_STATE_PATHS` are bind-mounted from `/usr/local/.state/<dash-path>.bind` and survive upgrades:
  - Already persistent by default: `/etc/k0s`, `/etc/ssh`, `/etc/systemd`, `/etc/modprobe.d`, `/etc/zfs`, `/etc/cni`, `/etc/iscsi`, `/etc/kubernetes`, `/etc/ssl/certs`, `/etc/ssl/private`, `/home`, `/opt`, `/root`, `/var/lib/k0s`, `/var/lib/containerd`, `/var/lib/kubelet`, `/var/lib/cni`, `/var/lib/kairos`, `/var/log`, and `/usr/local`.
  - **Not persistent by default (NixFleet impact):** `/nix`, `/var/lib/nixfleet`, `/srv/models`, `/srv/installer`, `/etc/sysctl.d`, `/etc/modules-load.d`, `/etc/udev/rules.d`, `/etc/netplan`, `/etc/ufw`, `/etc/nix`, and `/etc/nixfleet`.

| Property | `bootc` (OSTree) | Kairos (`immucore`) |
| --- | --- | --- |
| `/etc` persistence | Full `/etc` persists with 3-way merge | Ephemeral `tmpfs:25%` overlay; only allowlisted subpaths persist |
| Sync on boot | 3-way merge at shutdown | `rsync` from new image into `/usr/local/.state/*.bind` **without `--delete`** ([immucore/pkg/op/fs.go](https://github.com/kairos-io/kairos/blob/master/immucore/pkg/op/fs.go)) |
| NixFleet effect | NixFleet `/etc` files persist but can freeze upstream defaults | NixFleet files outside persistent paths vanish on reboot unless persisted in `bind_mounts`, baked into the image, or re-applied on boot |

## 3. How to Integrate Kairos into NixFleet

### 3.1 Build Ubuntu 24.04 / 26.04 Images with `kairos-init`

`kairos-init` ([kairos-init/main.go](https://github.com/kairos-io/kairos/blob/master/kairos-init/main.go)) converts a stock Ubuntu base image into a bootable Kairos OCI image.
It selects `linux-image-generic-hwe-24.04` on Ubuntu 24.04 and `linux-image-generic` on Ubuntu 26.04 ([packagemaps.go](https://github.com/kairos-io/kairos/blob/master/kairos-init/pkg/values/packagemaps.go)).

Use a **GRUB A/B `core` image** (not Trusted Boot UKI) for bare-metal GPU and hyperscale nodes so multi-GB ROCm/firmware layers do not bloat the ESP or RAM rootfs:

```dockerfile
FROM ubuntu:24.04
ARG VERSION=v1.0.0

# Pre-create /nix so immucore does not try mkdir on read-only / (kairos#3442)
RUN mkdir -p /nix

# Stage 1: install Ubuntu kernel and Kairos core components
RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.9.3,src=/kairos-init,dst=/kairos-init \
    /kairos-init -l debug -s install -m generic --version "${VERSION}"

# Stage 2: install out-of-tree kmods and host tools BEFORE -s init
# so depmod and dracut embed ZFS/DRBD modules for this exact kernel.
# Note: Ubuntu 24.04 HWE ships prebuilt zfs.ko.zst via linux-main-modules-zfs-*
# (zfs-dkms 2.2.2 fails on Linux 7.0 HWE), and drbd-dkms comes from the LINBIT DRBD9 PPA
# (see stigenai/k0s-kairos images/nixfleet-hyperscale/Dockerfile).
RUN apt-get update && apt-get install -y --no-install-recommends \
      zfsutils-linux drbd-dkms drbd-utils open-iscsi multipath-tools \
    && rm -rf /var/lib/apt/lists/*

# Stage 3: run depmod, dracut, and finalize /etc/kairos-release
RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.9.3,src=/kairos-init,dst=/kairos-init \
    /kairos-init -l debug -s init -m generic --version "${VERSION}"
```

**Why `core` (without `--provider k0s`) fits NixFleet:** [modules/k0s.nix](../modules/k0s.nix) already installs `/usr/local/bin/k0s`, `/etc/k0s`, `/var/lib/k0s`, and `/etc/systemd/system/k0sworker.service` — all four paths are persistent on Kairos by default. Keeping `k0s` managed by NixFleet decouples Kubernetes upgrades from OS image rebuilds.

### 3.2 Persist NixFleet Paths (`/nix` and `/var/lib/nixfleet`)

Every NixFleet Kairos host must declare custom bind-mounts in its install cloud-config (or post-install `/oem/91_paths.yaml`) ([mounts.go](https://github.com/kairos-io/kairos/blob/master/agent/internal/agent/hooks/mounts.go)):

```yaml
#cloud-config
install:
  auto: true
  reboot: true
  extra-dirs-rootfs:
    - /nix
  bind_mounts:
    - /nix
    - /var/lib/nixfleet
    - /etc/nix
    - /etc/nixfleet
    - /etc/sysctl.d
    - /etc/modules-load.d
    - /etc/udev/rules.d
    - /etc/netplan
    - /etc/ufw
```

Two verified `immucore` rules apply ([immucore/pkg/op/fs.go](https://github.com/kairos-io/kairos/blob/master/immucore/pkg/op/fs.go), [kairos#3442](https://github.com/kairos-io/kairos/issues/3442)):

1. `/nix` must exist as an empty directory inside the OCI image (`RUN mkdir -p /nix`), because `/` is read-only and `/nix` is not under `RW_PATHS`.
2. `immucore` rejects symlink mount targets (`ErrMountTargetIsSymlink`), and it runs `rsync` without `--delete` on boot. Leave `/nix` empty in the OCI image when NixFleet populates `/nix/store` at runtime.

Also add a boot-time systemd unit (`nixfleet-boot-secrets.service`) so tmpfs secrets in `/run/nixfleet-secrets` (dir mode `0711`) are re-decrypted before `k0sworker.service`/`k0scontroller.service` start, and any ephemeral `/etc` drop-ins are restored after each A/B reboot.

### 3.3 Codebase Integration Seams in NixFleet

Kairos plugs into the same six NixFleet seams identified in [docs/bootc.md](bootc.md#L231-L265), with cleaner Ubuntu compatibility:

1. **Base type and inventory:**
   - `"kairos"` is defined in `nixfleet.host.base` ([modules/nixfleet/options.nix](../modules/nixfleet/options.nix#L295-L330)) and `BaseKairos = "kairos"` in [cmd/nixfleet/internal/inventory/base.go](../cmd/nixfleet/internal/inventory/base.go#L5-L67) with `SupportsOSUpdates("kairos") == true` and `IsAptManaged("kairos") == false` (also wired in [inventory/loader.go](../cmd/nixfleet/internal/inventory/loader.go#L245-L256) and [inventory/types.go](../cmd/nixfleet/internal/inventory/types.go#L4-L40)).
   - [backends/ubuntu/compile.nix](../backends/ubuntu/compile.nix#L1284) skips Step 9b (`nixfleet.apt`) for `base == "kairos"` and outputs `"base": "${cfg.host.base}"`.
   - [internal/pki/deployer.go](../cmd/nixfleet/internal/pki/deployer.go#L271-L281) normalizes with `inventory.NormalizeBase(base)` so `TrustSystem` runs `update-ca-certificates` on Kairos hosts (`COS_PERSISTENT` persists `/usr/local/share/ca-certificates`).
2. **OS update driver (`internal/osupdate`):**
   - `osupdate` uses per-base drivers (APT vs Kairos) and `filterOSUpdateHosts` in [cmd/nixfleet/main.go](../cmd/nixfleet/main.go#L718-L729) / [internal/server/scheduler.go](../cmd/nixfleet/internal/server/scheduler.go#L155-L188) filters by `host.SupportsOSUpdates()`:
     - `status`: run `kairos-agent state` (YAML) or `kairos-agent state get <gojq-expr>` (`boot`, `kairos.version`, `kairos.flavor`).
     - `check`: run `kairos-agent upgrade list-releases --output json --registry <url>` or `kairos-agent upgrade --dry-run --source oci:<image>`.
     - `apply` / `switch`: run `kairos-agent upgrade --source oci:<image@sha256:...>`. Because `UpgradeSpec.Reboot` defaults to **`false`** ([spec.go](https://github.com/kairos-io/kairos/blob/master/agent/pkg/config/spec.go)), the command stages and swaps `active.img` without rebooting.
     - `rollback`: do **not** rely on `kairos-agent bootentry --select fallback` alone — it is **one-shot only** ([boot_assessment.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/upgrade/boot_assessment.md)). For a permanent rollback, run `kairos-agent upgrade --source oci:<previous-digest>` (recorded in `HostState`) followed by a coordinated reboot.
3. **Reboot orchestration and `control-plane-guard`:**
   - [modules/control-plane-guard.nix](../modules/control-plane-guard.nix) and `ssh.RebootCommand` ([internal/ssh/client.go](../cmd/nixfleet/internal/ssh/client.go#L451-L468)) work unchanged once `/var/lib/nixfleet` is in `bind_mounts`.
   - Track pending OS reboot in `HostState.Kairos` ([internal/state/state.go](../cmd/nixfleet/internal/state/state.go#L40-L108)) via [internal/reboot/reboot.go](../cmd/nixfleet/internal/reboot/reboot.go#L71-L86) and [internal/nix/deployer.go](../cmd/nixfleet/internal/nix/deployer.go#L367-L424) (`StagedBootID` / `StagedImage != BootedImage`) because `kairos-agent` does not create `/var/run/reboot-required`.
   - **Boot assessment note:** GRUB mode clears its fallback sentinel in `boot.before`, before `k0s` or NixFleet health checks start ([boot_assessment.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/upgrade/boot_assessment.md)). Keep NixFleet's post-reboot `--verify-deploy` health check (`nixfleet-verify-health`) as the gate before `control-plane-guard` releases the Kubernetes Lease.
4. **PXE installer integration (`installer/pxe-api.py`):**
   - Build netboot artifacts from the OCI image with `auroraboot` ([netboot.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/installation/netboot.md)):
     ```bash
     docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -v "$PWD/out:/out" \
       quay.io/kairos/auroraboot:v4.9.3 build-iso --override-name kairos --arch amd64 --output /out docker:<image>
     docker run --rm -v "$PWD/out:/work" \
       quay.io/kairos/auroraboot:v4.9.3 netboot /work/kairos.iso /work/netboot kairos
     ```
   - Serve `kairos[-<profile>]-kernel`, `kairos[-<profile>]-initrd`, and `kairos[-<profile>].squashfs` under `boot/kairos/` (plus per-host `hosts/<host>/cloud-config.yaml`) from NixFleet's existing `darkhttpd` server ([modules/installer.nix](../modules/installer.nix)).
   - `kairos-install` mode in [installer/pxe-api.py](../installer/pxe-api.py#L288-L420) returns cmdline (supporting `profile`, `host`, and explicit URL/`cmdline` overrides):
     `netboot nodepair.enable=false ip=dhcp BOOTIF=01-<mac> rd.live.squashimg=http://<darkhttpd>/boot/kairos/kairos.squashfs kairos.config_url=http://<darkhttpd>/hosts/<host>/cloud-config.yaml`

### 3.4 Bare-Metal Hardware Caveats (Hyperscale and ROCm)

- **No software RAID1 (`mdadm`) for `COS_STATE` / `COS_PERSISTENT`:** `kairos-agent` discovers `COS_*` partitions via `ghw.Block()` and ignores unpartitioned MD arrays ([kairos#3870](https://github.com/kairos-io/kairos/issues/3870)). On HPE DL380 and Supermicro nodes, either put Kairos on a hardware RAID1 volume or a single replaceable boot SSD, and keep all durable cluster data (`scratch`, `linstor`) on ZFS mirror pools (`/etc/zfs` persists by default).
- **No TPM 2.0 on HPE DL380 Gen9 / Supermicro X11:** Unattended encryption in Kairos (`kcrypt`, `systemd-cryptenroll`, `kcrypt-challenger`) requires `/dev/tpmrm0` ([partition_encryption.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/advanced/partition_encryption.md)). Passphrase mode ([kairos#6022](https://github.com/kairos-io/kairos/pull/6022)) blocks on console input at every boot. On non-TPM servers, leave `COS_PERSISTENT` unencrypted (encrypting ZFS data pools via NixFleet/Vault) or bake `clevis-dracut` into the Ubuntu image. Never store secrets in `/oem` on GRUB hosts because `/oem` is plaintext ([kairos#5273](https://github.com/kairos-io/kairos/issues/5273)).
- **DGX Spark (`base: dgx`):** Keep on factory NVIDIA DGX OS.

## 4. How to Add Kairos to `k0s` in AWS

### 4.1 Build and Publish Custom Ubuntu + `k0s` AMIs

Upstream public AMIs (Owner ID `171987620676`) ship **Hadron core `amd64` only** ([aws.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/installation/cloud-servers/aws.md)). For Ubuntu + `k0s` (and `arm64`/Graviton), build and register your own AMI directly from the OCI image:

1. **Generate `.raw` disk image with `auroraboot`** ([upload-cloud-images.yaml](https://github.com/kairos-io/kairos/blob/master/.github/workflows/upload-cloud-images.yaml)):
   ```bash
   docker run --rm --privileged --net host \
     -v /var/run/docker.sock:/var/run/docker.sock -v "$PWD:/aurora" \
     quay.io/kairos/auroraboot:v4.9.3 --debug \
     --set "disable_http_server=true" \
     --set "disable_netboot=true" \
     --set "container_image=docker:<registry>/kairos-ubuntu-k0s:v1.0.0" \
     --set "disk.raw=true" \
     --set "disk.efi=true" \
     --set "disk.boot_active=true" \
     --set "disk.state_size=6000" \
     --set "state_dir=/aurora"
   ```
   - Set **`disk.boot_active=true`** so EC2 instances boot straight into `active_boot` instead of running `auto_reset_boot` + an extra reboot on first launch.
   - Size **`disk.state_size`** (MiB) to at least 3x your largest future image; it cannot be grown after AMI creation.
   - Add `--set arch=arm64` for AWS Graviton instances.
2. **Upload snapshot and register AMI:**
   - Upload the `.raw` image using EBS Direct APIs (`coldsnap` or `packer-plugin-ebsdirect`, tracked in [kairos#4207](https://github.com/kairos-io/kairos/issues/4207)) — faster and avoids S3 staging + `vmimport` IAM setup — or use `aws ec2 import-snapshot` ([upload-image-to-aws.sh](https://github.com/kairos-io/kairos/blob/master/.github/public-cloud/upload-image-to-aws.sh)).
   - Register the AMI with `aws ec2 register-image --virtualization-type hvm --boot-mode uefi --ena-support --root-device-name /dev/xvda` (add `--architecture arm64` for Graviton; add `--tpm-support v2.0` if using Nitro TPM + UKI).
   - Standard Ubuntu kernels include `ena` and `nvme`; make sure `dracut` does not omit them (`hostonly="no"`).

### 4.2 Critical AWS Requirement: Handling EC2 IMDSv2

Verified directly in [mudler/yip `provider_aws.go`](https://github.com/mudler/yip/blob/master/pkg/plugins/datasourceProviders/provider_aws.go) (`v1.27.2`, pinned by Kairos `v4.9.3`): **`yip` sends plain IMDSv1 `GET` requests with no `X-aws-ec2-metadata-token` header.**

On EC2 instances configured with `HttpTokens=required` (IMDSv2-only), `yip` receives HTTP `401 Unauthorized` and **never writes EC2 `user-data` to `/oem/95_userdata`**.

**Fix before deploying to AWS:**

1. **Recommended:** Bake a small `yip` hook into `/system/oem/00_aws_imdsv2.yaml` inside your custom Ubuntu image that fetches a session token (`PUT /latest/api/token`) and writes `/latest/user-data` to `/oem/95_userdata` before `00_datasource.yaml` runs (or patch `provider_aws.go` upstream in `mudler/yip`).
2. **Fallback (only if SCPs allow IMDSv1):** Set `metadata_options { http_tokens = "optional" }` in the EC2 Launch Template.

### 4.3 Cluster Provisioning Patterns for `k0s` + Kairos in AWS

| Pattern | How It Works | Best For | Key Tradeoffs |
| --- | --- | --- | --- |
| **A. Terraform + NLB + ASG + Kairos `provider-k0s` (or `core` + `k0s` unit)** | NLB forwards TCP `:6443` (API), `:8132` (konnectivity), and internal `:9443` (controller join). EC2 Launch Template passes Kairos `#cloud-config` in `user-data`. A `stages.network` hook uses the EC2 IAM Instance Profile to pull a short-lived `k0s` join token from AWS Secrets Manager or SSM Parameter Store before `k0s` starts. | Standalone AWS clusters with minimal moving parts | Cleanest AWS-native path; avoids static tokens in plaintext `/oem/95_userdata`; works with `x86_64` and Graviton. Needs IMDSv2 fix (Section 4.2). |
| **B. `k0sctl` (or NixFleet) over SSH / SSM onto Kairos `core` AMIs** | Terraform creates EC2 + NLB; `k0sctl apply` or `nixfleet apply` installs `/usr/local/bin/k0s`, `/etc/k0s`, `/var/lib/k0s`, and systemd units (all persistent on `COS_PERSISTENT`). | Unified bare-metal + AWS workflow; decoupling `k0s` upgrades from AMI rebuilds | Fastest path if you already run NixFleet; not self-healing for autoscaling worker pools. |
| **C. Cluster API: CAPA + `cluster-api-provider-kairos` (`v0.3.2`)** | CAPI `v1beta2` `KairosControlPlane` + `KairosConfig` manage HA `k0s` (`replicas: 1\|3\|5`, sequential etcd join/leave) over CAPA EC2 machines ([HIGH_AVAILABILITY.md](https://github.com/kairos-io/cluster-api-provider-kairos/blob/main/docs/HIGH_AVAILABILITY.md)). | Multi-cluster GitOps fleets on CAPI | **Omit `spec.ha.vip`** (`kube-vip` does not work on AWS VPC; use CAPA NLB). CAPA is not yet CI-tested by Kairos; `k0s` version is baked into the AMI. |
| **D. Cluster API: CAPA + `k0smotron` + Kairos `core` AMI** | `k0smotron` runs hosted `k0s` control planes on a management cluster and bootstraps AWS worker `MachineDeployment`s with standard cloud-init `write_files` + `runcmd` (transpiled by `yip` in [loader_cloudinit.go](https://github.com/mudler/yip/blob/master/pkg/schema/loader_cloudinit.go)). | Many lightweight AWS clusters with ephemeral worker pools | Eliminates 3 dedicated control-plane EC2 instances per cluster; not officially tested by `k0smotron` on Kairos (verify `runcmd` paths are persistent/writable). |

### 4.4 Day-2 OS Upgrades in AWS

Rancher's `system-upgrade-controller` is **deprecated** by Kairos ([system-upgrade-controller.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/upgrade/system-upgrade-controller.md)) and replaced by **`kairos-operator`** (`NodeOpUpgrade` CRDs) ([nodeop-upgrade.md](https://github.com/kairos-io/kairos-docs/blob/main/operator-docs/nodeop-upgrade.md)).

Split AWS Day-2 upgrades by node role:

- **Control plane (3 nodes, embedded etcd) and stateful EBS workers:** Use **in-place atomic A/B upgrades** — either driven by **NixFleet** (`kairos-agent upgrade --source oci:...` + `control-plane-guard`) or in-cluster by **`kairos-operator`** (`NodeOpUpgrade` with `concurrency: 1`, `stopOnFailure: true`, `drainOptions`, and `rebootOnSuccess: true`; note `NodeOpUpgrade` CRs are one-shot and need a new `metadata.name` per release). This avoids etcd member churn and EBS detach/reattach delays.
- **Stateless worker ASGs (On-Demand / Spot):** Use **Immutable EC2 Instance Refresh** (CI builds a new `disk.boot_active=true` Kairos AMI and rolls the ASG or CAPI `MachineDeployment`). Zero in-place state drift.
- **Nitro TPM / Trusted Boot note:** Supported via `--tpm-support v2.0`, but UKI images disable `00_datasource.yaml` by default unless `kairos.pull_datasources` is baked into the signed UKI kernel cmdline ([netboot.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/installation/netboot.md)).

## 5. Choosing Between Kairos, `bootc`, and NixOS

| Criterion | Kairos (Ubuntu BYOI) | `bootc` (CentOS Stream / Fedora) | NixOS (`backends/nixos`) |
| --- | --- | --- | --- |
| Keep Ubuntu + `apt` + AppArmor + OpenZFS | **Yes** | No (RHEL/Fedora + SELinux) | No (NixOS) |
| OCI image OS delivery + A/B rollback | **Yes** (GRUB / UKI) | **Yes** (OSTree / composefs) | No (Nix closures) |
| Native software RAID1 (`mdadm`) for OS root | **No** (`kairos#3870`) | **Yes** (`to-filesystem`) | **Yes** (including ZFS root) |
| `/etc` merge across OS upgrades | Ephemeral overlay + bind list | OSTree 3-way merge | Declarative full rebuild |
| Unattended encryption without TPM 2.0 | Needs custom `clevis` or ZFS-only | `to-filesystem` + Clevis/keyfile | Native initrd LUKS/ZFS |
| AWS EC2 + `k0s` maturity | Good (once IMDSv2 hook added) | Good (official RHEL/Fedora AMIs + `cloud-init`) | Good (native AWS AMI + `k0s`) |

## 6. Primary Sources

- Kairos monorepo (`v4.9.3`): [github.com/kairos-io/kairos/releases/tag/v4.9.3](https://github.com/kairos-io/kairos/releases/tag/v4.9.3)
- Rootfs layout and persistent paths: [00_rootfs.yaml](https://github.com/kairos-io/kairos/blob/master/kairos-init/pkg/bundled/cloudconfigs/00_rootfs.yaml), [01_extra_binds.yaml](https://github.com/kairos-io/kairos/blob/master/kairos-init/pkg/bundled/cloudconfigs/01_extra_binds.yaml), [immucore/pkg/op/fs.go](https://github.com/kairos-io/kairos/blob/master/immucore/pkg/op/fs.go), [kairos#3442](https://github.com/kairos-io/kairos/issues/3442)
- `kairos-agent` CLI and upgrade defaults: [agent/pkg/cmd/root.go](https://github.com/kairos-io/kairos/blob/master/agent/pkg/cmd/root.go), [agent/pkg/config/spec.go](https://github.com/kairos-io/kairos/blob/master/agent/pkg/config/spec.go), [agent/internal/agent/hooks/mounts.go](https://github.com/kairos-io/kairos/blob/master/agent/internal/agent/hooks/mounts.go)
- `kairos-init` and Ubuntu kernels: [kairos-init/main.go](https://github.com/kairos-io/kairos/blob/master/kairos-init/main.go), [kairos-init/pkg/values/packagemaps.go](https://github.com/kairos-io/kairos/blob/master/kairos-init/pkg/values/packagemaps.go)
- Encryption, RAID, and boot assessment: [partition_encryption.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/advanced/partition_encryption.md), [kairos#6022](https://github.com/kairos-io/kairos/pull/6022), [kairos#3870](https://github.com/kairos-io/kairos/issues/3870), [kairos#5273](https://github.com/kairos-io/kairos/issues/5273), [boot_assessment.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/upgrade/boot_assessment.md)
- Netboot / PXE and AWS AMI builds: [netboot.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/installation/netboot.md), [aws.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/installation/cloud-servers/aws.md), [upload-cloud-images.yaml](https://github.com/kairos-io/kairos/blob/master/.github/workflows/upload-cloud-images.yaml), [upload-image-to-aws.sh](https://github.com/kairos-io/kairos/blob/master/.github/public-cloud/upload-image-to-aws.sh), [kairos#4207](https://github.com/kairos-io/kairos/issues/4207)
- `yip` AWS IMDSv1-only datasource and cloud-init transpiler: [provider_aws.go](https://github.com/mudler/yip/blob/master/pkg/plugins/datasourceProviders/provider_aws.go), [loader_cloudinit.go](https://github.com/mudler/yip/blob/master/pkg/schema/loader_cloudinit.go)
- Operator and Cluster API: [system-upgrade-controller.md](https://github.com/kairos-io/kairos-docs/blob/main/docs/upgrade/system-upgrade-controller.md), [nodeop-upgrade.md](https://github.com/kairos-io/kairos-docs/blob/main/operator-docs/nodeop-upgrade.md), [cluster-api-provider-kairos](https://github.com/kairos-io/cluster-api-provider-kairos/blob/main/docs/HIGH_AVAILABILITY.md)
