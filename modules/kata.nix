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
# - A container start in the VM can take 110 s (the default is 30 s). With heavy
#   disk load, 30 s is too short, and each new try in the same VM can fail too.
#   Keep it below the kubelet runtimeRequestTimeout (2 minutes).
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

  # The Kata agent formats each emptyDir with `mkfs.ext4 -I 128`. ext4 then keeps
  # file times in whole seconds, and a program that compares a file time with the
  # clock fails. The agent has no option for this, so replace mkfs.ext4 in the
  # guest image: the last -I wins. fakeroot keeps the owners and device files.
  # The partition table stays the same, because the kernel finds it by PARTUUID.
  image =
    pkgs.runCommand "kata-guest-image-${version}"
      {
        nativeBuildInputs = with pkgs; [
          erofs-utils
          fakeroot
          util-linux
          zstd
        ];
      }
      ''
        tar --zstd -xOf ${release} --wildcards '*/share/kata-containers/kata-ubuntu-resolute.image' > image
        read -r start size <<< "$(partx --show --noheadings -o START,SECTORS --nr 1 image)"
        dd if=image of=root.erofs bs=512 skip=$start count=$size status=none
        fakeroot sh -eu <<'EOF'
        fsck.erofs --extract=root --preserve root.erofs
        test "$(readlink root/usr/sbin/mkfs.ext4)" = mke2fs
        rm root/usr/sbin/mkfs.ext4
        printf '#!/bin/sh\nexec /usr/sbin/mke2fs -t ext4 "$@" -I 256\n' > root/usr/sbin/mkfs.ext4
        chmod 0755 root/usr/sbin/mkfs.ext4
        mkfs.erofs --quiet -zlz4hc -T0 -U 619b6f52-fc0d-478b-bb1e-24a96851c868 new.erofs root
        EOF
        test $(stat -c %s new.erofs) -le $((size * 512))
        dd if=new.erofs of=image bs=512 seek=$start conv=notrunc status=none
        install -m 0444 image $out
      '';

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
      cp ${image} $out/share/kata-containers/kata-containers.img
      cp ${kernel}/vmlinux $out/share/kata-containers/vmlinux.container
      sed -e 's/^emptydir_mode = .*/emptydir_mode = "block-plain"/' \
        -e 's/^virtio_fs_cache = .*/virtio_fs_cache = "always"/' \
        -e 's/^create_container_timeout = .*/create_container_timeout = 110/' \
        share/defaults/kata-containers/runtime-rs/configuration-qemu-runtime-rs.toml > $out/kata.toml
      grep -q '^emptydir_mode = "block-plain"' $out/kata.toml
      grep -q '^virtio_fs_cache = "always"' $out/kata.toml
      grep -q '^create_container_timeout = 110' $out/kata.toml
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
