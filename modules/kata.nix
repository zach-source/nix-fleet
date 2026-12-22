# NixFleet Kata Containers module
#
# Adds the containerd runtime `kata`: each pod runs in its own QEMU/KVM VM with
# its own kernel. Use it for work that needs a privileged container, such as CI
# jobs with Docker, on a host that must stay protected. Pods select it with a
# RuntimeClass that has the handler `kata`.
#
# - The VM size comes from the pod limits (static_sandbox_resource_mgmt). Set
#   limits on the pod, or the VM gets only the default 2 GiB.
# - Each emptyDir is an ext4 disk in the VM (emptydir_mode = block-plain), so
#   Docker can use overlay2 on it. virtiofs cannot do that.
# - The VM caches its root disk (virtio_fs_cache = always): a program starts in
#   1 ms instead of 3 ms. So a running pod does not see an update of a mounted
#   ConfigMap or Secret.
# - A privileged container gets only the devices of the VM, not of the host.
#
# QEMU finds its firmware below /opt/kata, which is a link to the Nix store.
# k0s sees the new file in containerd.d and restarts containerd. Pods continue.
{
  config,
  lib,
  pkgs,
  ...
}:

let
  cfg = config.nixfleet.modules.kata;
  version = "4.5.0";

  release = pkgs.fetchurl {
    url = "https://github.com/kata-containers/kata-containers/releases/download/${version}/kata-static-${version}-amd64.tar.zst";
    sha256 = "959bbddf993cfb1d6ea2be6f1247f580d0ce6a27e6e1f63a9622b0cb751e10ad";
  };

  # The upstream guest kernel plus CONFIG_PROC_CHILDREN. Ubuntu has this option,
  # and CI jobs read /proc/<pid>/task/<tid>/children. Upstream uses no patches
  # and no modules for this version. Take the version from the config file name
  # in the release when you update Kata.
  kernelVersion = "6.18.62";
  kernel = pkgs.stdenv.mkDerivation {
    pname = "kata-guest-kernel";
    version = kernelVersion;
    src = pkgs.fetchurl {
      url = "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-${kernelVersion}.tar.xz";
      hash = "sha256-SQp67fGzVcVl06bAUzPMzLXaggZOyka1kESKcJnX1lE=";
    };
    nativeBuildInputs = with pkgs; [
      bc
      bison
      elfutils
      flex
      openssl
      perl
      python3
      zstd
    ];
    buildInputs = with pkgs; [
      elfutils
      openssl
    ];
    enableParallelBuilding = true;
    dontFixup = true;
    postPatch = "patchShebangs scripts tools";
    configurePhase = ''
      tar --zstd -xOf ${release} --wildcards '*/share/kata-containers/config-${kernelVersion}-[0-9][0-9][0-9]' > .config
      ./scripts/config --enable PROC_CHILDREN
      make olddefconfig
      grep -q '^CONFIG_PROC_CHILDREN=y' .config
    '';
    buildFlags = [ "vmlinux" ];
    installPhase = "install -D -m 0444 vmlinux $out/vmlinux";
  };

  # The upstream binaries are static. Keep only the files that QEMU needs.
  kata = pkgs.stdenvNoCC.mkDerivation {
    pname = "kata-static-qemu";
    inherit version;
    src = release;
    nativeBuildInputs = [ pkgs.zstd ];
    dontUnpack = true;
    dontFixup = true;
    installPhase = ''
      mkdir x && tar --zstd -xf $src -C x
      cd x/opt/kata
      mkdir -p $out/bin $out/libexec $out/runtime-rs/bin $out/share/kata-containers
      cp bin/qemu-system-x86_64 $out/bin/
      cp libexec/virtiofsd $out/libexec/
      cp runtime-rs/bin/containerd-shim-kata-v2 $out/runtime-rs/bin/
      cp -r share/kata-qemu $out/share/
      cp -L share/kata-containers/kata-containers.img $out/share/kata-containers/
      cp ${kernel}/vmlinux $out/share/kata-containers/vmlinux.container
      sed -e 's/^emptydir_mode = .*/emptydir_mode = "block-plain"/' \
        -e 's/^virtio_fs_cache = .*/virtio_fs_cache = "always"/' \
        share/defaults/kata-containers/runtime-rs/configuration-qemu-runtime-rs.toml > $out/kata.toml
      grep -q '^emptydir_mode = "block-plain"' $out/kata.toml
      grep -q '^virtio_fs_cache = "always"' $out/kata.toml
      grep -q '^static_sandbox_resource_mgmt = true' $out/kata.toml
    '';
  };
in
{
  options.nixfleet.modules.kata.enable =
    lib.mkEnableOption "the containerd runtime `kata` (one VM for each pod)";

  config = lib.mkIf cfg.enable {
    nixfleet.hooks.preActivate = ''
      # --- Kata Containers (NixFleet kata module) ---
      if [ -e /opt/kata ] && [ ! -L /opt/kata ]; then
        echo "kata: /opt/kata is not a link, remove it by hand" >&2
        exit 1
      fi
      ln -sfn ${kata} /opt/kata
    '';

    nixfleet.files."/etc/k0s/containerd.d/kata.toml" = {
      mode = "0644";
      owner = "root";
      group = "root";
      text = ''
        # Managed by NixFleet: modules/kata.nix (${kata})
        version = 3

        [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.kata]
          runtime_type = "io.containerd.kata.v2"
          runtime_path = "/opt/kata/runtime-rs/bin/containerd-shim-kata-v2"
          privileged_without_host_devices = true
          [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.kata.options]
            ConfigPath = "/opt/kata/kata.toml"
      '';
    };

    # The VM memory is in /dev/shm. When it is full, QEMU stops with "kvm run
    # failed Bad address" and the pod is lost. The default limit is 50% of the
    # RAM, less than the pods can request.
    nixfleet.systemd.units."nixfleet-kata-shm.service" = {
      enabled = true;
      text = ''
        [Unit]
        Description=Let Kata VMs use more RAM than the /dev/shm default
        Before=k0sworker.service k0scontroller.service

        [Service]
        Type=oneshot
        RemainAfterExit=yes
        ExecStart=/usr/bin/mount -o remount,size=85%% /dev/shm

        [Install]
        WantedBy=multi-user.target
      '';
    };

    nixfleet.healthChecks.kata = {
      type = "command";
      command = "test -w /dev/kvm && test -x /opt/kata/runtime-rs/bin/containerd-shim-kata-v2";
      timeout = 5;
    };
  };
}
