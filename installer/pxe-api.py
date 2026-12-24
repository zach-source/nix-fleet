#!/usr/bin/env python3
"""
NixFleet Pixiecore API Backend

Serves boot configurations to pixiecore based on MAC address.
Supports five modes per target:
  - install:          Ubuntu autoinstall with NixFleet preinstalled
  - recovery:         Ubuntu live boot with ZFS/LUKS recovery tools
  - dgx-spark:        DGX OS autoinstall from an ISO (needs 'iso_url')
  - dgx-spark-fastos: DGX Spark FastOS recovery image (needs 'fastos_url')
  - kairos-install:   Kairos netboot install from squashfs + cloud-config

CAVEAT on the DGX Spark modes: the cmdlines and boot-file layout below follow
NVIDIA's PXE guide and are believed correct, but the transport is NOT verified.
NVIDIA documents netbooting a Spark with a signed arm64 GRUB
(grubnetaa64.efi.signed, served via DHCP next-server/filename), whereas
pixiecore drives its own DHCP-proxy and iPXE chain, which is x86-centric.
Whether pixiecore can netboot an aarch64 Spark has not been tested here. If it
can't, these builders are still the right cmdlines — point a plain
GRUB/TFTP/DHCP setup at them instead, per the guide.

Also note Secure Boot must be disabled, or grubnetaa64.efi.signed enrolled in
UEFI, before a Spark will PXE boot at all.

Ref: https://docs.nvidia.com/dgx/dgx-spark/pxe.html

Pixiecore calls GET /v1/boot/<mac> and expects JSON:
  { "kernel": "file:///path/vmlinuz",
    "initrd": ["file:///path/initrd"],
    "cmdline": "..." }

Targets are managed via /srv/installer/pxe-targets.json

Usage:
  python3 pxe-api.py [--port 8891] [--boot-dir /srv/installer/boot]
"""

import json
import os
import re
import sys
import urllib.parse
from http.server import HTTPServer, BaseHTTPRequestHandler
from pathlib import Path

# Configuration
BOOT_DIR = os.environ.get("BOOT_DIR", "/srv/installer/boot")
TARGETS_FILE = os.environ.get("TARGETS_FILE", "/srv/installer/pxe-targets.json")
INSTALLER_URL = os.environ.get("INSTALLER_URL", "http://192.168.3.131:8889")
# ISO the installer streams, relative to the installer HTTP root's boot/.
ISO_NAME = os.environ.get("INSTALLER_ISO", "ubuntu-25.04.iso")
API_PORT = int(os.environ.get("API_PORT", "8891"))


def load_targets():
    """Load PXE targets from JSON config file."""
    try:
        with open(TARGETS_FILE) as f:
            data = json.load(f)
    except FileNotFoundError:
        return {}
    except json.JSONDecodeError as e:
        print(f"[pxe-api] ERROR: Invalid JSON in {TARGETS_FILE}: {e}", file=sys.stderr)
        return {}
    if not isinstance(data, dict):
        print(
            f"[pxe-api] ERROR: Targets file {TARGETS_FILE} must contain a JSON object, got {type(data).__name__}",
            file=sys.stderr,
        )
        raise ValueError(
            f"targets file must contain a JSON object, got {type(data).__name__}"
        )
    return data


MAC_RE = re.compile(r"^[0-9a-f]{2}(:[0-9a-f]{2}){5}\Z")
SAFE_IDENT_RE = re.compile(r"^[A-Za-z0-9._-]+\Z")


def has_control_chars(value):
    """Return True if value contains any ASCII control character."""
    return any(ord(c) < 0x20 or ord(c) == 0x7F for c in value)


def normalize_mac(mac):
    """Normalize MAC address to lowercase colon-separated format."""
    mac = mac.lower().replace("-", ":").strip("/")
    # Handle pixiecore's format: it sends MACs without leading slashes
    return mac


def validate_mac(mac):
    """Validate and normalize a MAC address."""
    if not isinstance(mac, str):
        raise ValueError(f"invalid MAC address: {mac!r}")
    norm = normalize_mac(mac)
    if not MAC_RE.match(norm):
        raise ValueError(f"invalid MAC address: {mac!r}")
    return norm


def validate_safe_ident(value, field):
    """Validate a single path-safe identifier (e.g. profile or host)."""
    if (
        not isinstance(value, str)
        or not value
        or value in (".", "..")
        or not SAFE_IDENT_RE.match(value)
    ):
        raise ValueError(f"invalid {field}: {value!r}")
    return value


def validate_boot_file_url(url, field):
    """Validate that a boot file URL is file:// and confined strictly under BOOT_DIR."""
    if not isinstance(url, str) or not url.startswith("file://"):
        raise ValueError(f"{field} must be a file:// URL: {url!r}")
    if any(c.isspace() for c in url) or has_control_chars(url):
        raise ValueError(
            f"{field} must not contain whitespace or control characters: {url!r}"
        )
    raw_path = url[len("file://") :]
    if not raw_path or not raw_path.startswith("/"):
        raise ValueError(f"{field} must be an absolute file:// path: {url!r}")
    if ".." in Path(raw_path).parts:
        raise ValueError(f"{field} must not contain '..': {url!r}")
    boot_root = os.path.realpath(BOOT_DIR)
    resolved = os.path.realpath(raw_path)
    if os.path.commonpath([boot_root, resolved]) != boot_root or resolved == boot_root:
        raise ValueError(f"{field} must reside under BOOT_DIR ({BOOT_DIR}): {url!r}")
    return f"file://{os.path.normpath(raw_path)}"


def validate_http_url(url, field):
    """Validate an http:// or https:// URL with no whitespace or control characters."""
    if not isinstance(url, str) or not url:
        raise ValueError(f"{field} must be a non-empty URL")
    if any(c.isspace() for c in url) or has_control_chars(url):
        raise ValueError(
            f"{field} must not contain whitespace or control characters: {url!r}"
        )
    if not (url.startswith("http://") or url.startswith("https://")):
        raise ValueError(f"{field} must start with http:// or https://: {url!r}")
    if not urllib.parse.urlsplit(url).netloc:
        raise ValueError(f"{field} must include a host: {url!r}")
    return url


def bootif(mac):
    """BOOTIF=01-aa-bb-.. pins initramfs DHCP to the NIC that PXE booted.

    Without it, dhcpcd runs on every NIC in oneshot mode and keeps the first
    lease. On hs-1 that lease came from 192.168.1.1 on another NIC, so the
    default route went there and the ISO fetch from INSTALLER_URL timed out.
    """
    return "BOOTIF=01-" + mac.replace(":", "-")


def build_install_config(host, mac):
    """Build boot config for install mode."""
    return {
        "kernel": f"file://{BOOT_DIR}/vmlinuz",
        "initrd": [f"file://{BOOT_DIR}/initrd"],
        "cmdline": (
            f"root=/dev/ram0 ramdisk_size=1500000 "
            f"ip=dhcp {bootif(mac)} "
            f"url={INSTALLER_URL}/boot/{ISO_NAME} "
            f"autoinstall "
            f"ds=nocloud-net\\;s={INSTALLER_URL}/{host}/ "
            f"cloud-config-url=/dev/null "
            "---"
        ),
    }


def build_recovery_config(mac):
    """Build boot config for recovery mode (live Ubuntu, no autoinstall).

    casper only starts a live system when it can fetch the ISO (url=); with
    just ip=dhcp it had no root and dropped to an initramfs shell. Without
    `autoinstall` the server ISO runs the interactive installer, which also
    offers Help -> Enter shell for rescue work.
    """
    return {
        "kernel": f"file://{BOOT_DIR}/vmlinuz",
        "initrd": [f"file://{BOOT_DIR}/initrd"],
        "cmdline": (
            f"root=/dev/ram0 ramdisk_size=1500000 "
            f"ip=dhcp {bootif(mac)} "
            f"url={INSTALLER_URL}/boot/{ISO_NAME} "
            f"{recovery_seed_arg()}"
            "---"
        ),
    }


def recovery_seed_arg():
    """The NoCloud seed for recovery, when the installer serves one.

    The seed (recovery/user-data next to boot/) is a #cloud-config with SSH
    keys. It has no `autoinstall:` section, so it never installs. Without it,
    the live system accepts only the random console password.

    cloud-config-url, not ds=nocloud-net\\;s=: cloud-init does not match the
    backslash form, and iPXE can split a plain ";" as a command separator.
    Proved on hs-1/3/4 2026-12-21 (Cloud-Init/26.1 fetched the seed).
    """
    seed = Path(BOOT_DIR).parent / "recovery" / "user-data"
    if not seed.is_file():
        return ""
    return f"cloud-config-url={INSTALLER_URL}/recovery/user-data "


def build_dgx_spark_config(target):
    """Build boot config for a DGX Spark installing DGX OS from an ISO.

    Kernel and initrd come out of the DGX OS ISO's own casper/ directory, so
    they live under a separate subdirectory from the Ubuntu installer's:

        sudo mount -o loop base_os_7.0.0.iso /mnt
        cp /mnt/casper/{vmlinuz,initrd} <BOOT_DIR>/dgx-spark/

    Two of these arguments are DGX-specific and not obvious:
    nvme-core.multipath=n, and nouveau.modeset=0 to keep the open-source
    driver off the GPU during install. Keep this aligned with the ISO's own
    /boot/grub/grub.cfg if you move to a different DGX OS release.

    Ref: https://docs.nvidia.com/dgx/dgx-spark/pxe.html
    """
    iso_url = target.get("iso_url")
    if not iso_url:
        raise ValueError("dgx-spark mode requires 'iso_url' in the target")
    return {
        "kernel": f"file://{BOOT_DIR}/dgx-spark/vmlinuz",
        "initrd": [f"file://{BOOT_DIR}/dgx-spark/initrd"],
        "cmdline": (
            "fsck.mode=skip "
            "autoinstall "
            "ip=dhcp "
            f"url={iso_url} "
            "nvme-core.multipath=n "
            "nouveau.modeset=0"
        ),
    }


def build_dgx_spark_fastos_config(target):
    """Build boot config for DGX Spark FastOS recovery.

    Unlike the ISO path this pulls a tarball over HTTP (fastos_usbimg_url),
    extracted from NVIDIA's dgx-spark-recovery-image archive:

        tar xpfv usb.customer.tar.gz
        cp usbimg.customer/usb/{vmlinuz,initrd} <BOOT_DIR>/dgx-spark-fastos/

    static_ip is optional and takes the form '<ip>:<gateway>'; without it the
    initramfs relies on ip=dhcp alone. Note the serial console runs at 921600,
    not a typo, and sbsa_gwdt.action=1 sets the ARM SBSA watchdog behaviour.
    """
    img_url = target.get("fastos_url")
    if not img_url:
        raise ValueError("dgx-spark-fastos mode requires 'fastos_url' in the target")
    cmdline = (
        "nouveau.modeset=0 "
        "console=tty0 "
        "console=ttyS0,921600 "
        "sbsa_gwdt.action=1 "
        "noui "
        "pxeinstall=true "
        f"fastos_usbimg_url={img_url} "
        "ip=dhcp"
    )
    static_ip = target.get("static_ip")
    if static_ip:
        cmdline += f" static_ip={static_ip}"
    # usb.skipfw bypasses the firmware stage; usb.shell drops to a shell
    # instead of installing. Both are opt-in escape hatches for a bad install.
    for flag in ("usb.skipfw", "usb.shell"):
        if target.get(flag.replace(".", "_")):
            cmdline += f" {flag}"
    return {
        "kernel": f"file://{BOOT_DIR}/dgx-spark-fastos/vmlinuz",
        "initrd": [f"file://{BOOT_DIR}/dgx-spark-fastos/initrd"],
        "cmdline": cmdline,
    }


def build_kairos_install_config(target, mac):
    """Build boot config for kairos-install mode.

    Supports both NixFleet defaults (derived from BOOT_DIR, INSTALLER_URL,
    optional 'profile', optional 'host', and MAC) and explicit overrides
    ('kernel', 'initrd', 'squashfs_url', 'config_url', 'cmdline', 'console',
    'extra_cmdline') as used in k0s-kairos/nixfleet/pxe/pxe-target-example.json.
    """
    norm_mac = validate_mac(mac)

    profile = target.get("profile")
    if profile is not None and profile != "":
        validate_safe_ident(profile, "profile")
        prefix = f"kairos-{profile}"
    else:
        prefix = "kairos"

    host = target.get("host")
    if host is not None and host != "":
        validate_safe_ident(host, "host")
    else:
        host = None

    if "kernel" in target:
        kernel = validate_boot_file_url(target["kernel"], "kernel")
    else:
        kernel = validate_boot_file_url(
            f"file://{BOOT_DIR}/kairos/{prefix}-kernel", "kernel"
        )

    if "initrd" in target:
        raw_initrd = target["initrd"]
        if isinstance(raw_initrd, str):
            initrd_items = [raw_initrd]
        elif isinstance(raw_initrd, list) and raw_initrd:
            initrd_items = raw_initrd
        else:
            raise ValueError("initrd must be a non-empty string or list of file:// URLs")
        initrd = [validate_boot_file_url(item, "initrd") for item in initrd_items]
    else:
        initrd = [
            validate_boot_file_url(
                f"file://{BOOT_DIR}/kairos/{prefix}-initrd", "initrd"
            )
        ]

    base_url = INSTALLER_URL.rstrip("/")
    if "squashfs_url" in target:
        squashfs_url = validate_http_url(target["squashfs_url"], "squashfs_url")
    else:
        squashfs_url = validate_http_url(
            f"{base_url}/boot/kairos/{prefix}.squashfs", "squashfs_url"
        )

    if "config_url" in target:
        config_url = validate_http_url(target["config_url"], "config_url")
    elif host:
        config_url = validate_http_url(
            f"{base_url}/hosts/{host}/cloud-config.yaml", "config_url"
        )
    else:
        config_url = validate_http_url(
            f"{base_url}/kairos-config/{norm_mac}", "config_url"
        )

    if "cmdline" in target:
        raw_cmdline = target["cmdline"]
        if (
            not isinstance(raw_cmdline, str)
            or not raw_cmdline.strip()
            or has_control_chars(raw_cmdline)
        ):
            raise ValueError(
                "cmdline must be a non-empty single-line string without control characters"
            )
        parts = [raw_cmdline.strip()]
    else:
        parts = [
            "netboot",
            "nodepair.enable=false",
            "ip=dhcp",
            bootif(norm_mac),
            f"rd.live.squashimg={squashfs_url}",
            f"kairos.config_url={config_url}",
        ]

    console = target.get("console")
    if console is not None and console != "":
        if isinstance(console, str):
            if has_control_chars(console):
                raise ValueError("console must not contain control characters")
            console_tokens = console.split()
        elif isinstance(console, list):
            console_tokens = []
            for item in console:
                if (
                    not isinstance(item, str)
                    or not item
                    or any(c.isspace() for c in item)
                    or has_control_chars(item)
                ):
                    raise ValueError(f"invalid console entry: {item!r}")
                console_tokens.append(item)
        else:
            raise ValueError("console must be a string or list of strings")
        for token in console_tokens:
            parts.append(token if token.startswith("console=") else f"console={token}")

    extra_cmdline = target.get("extra_cmdline")
    if extra_cmdline is not None and extra_cmdline != "":
        if isinstance(extra_cmdline, str):
            if has_control_chars(extra_cmdline):
                raise ValueError("extra_cmdline must not contain control characters")
            if extra_cmdline.strip():
                parts.append(extra_cmdline.strip())
        elif isinstance(extra_cmdline, list):
            for item in extra_cmdline:
                if (
                    not isinstance(item, str)
                    or not item
                    or any(c.isspace() for c in item)
                    or has_control_chars(item)
                ):
                    raise ValueError(f"invalid extra_cmdline entry: {item!r}")
                parts.append(item)
        else:
            raise ValueError("extra_cmdline must be a string or list of strings")

    return {
        "kernel": kernel,
        "initrd": initrd,
        "cmdline": " ".join(parts),
    }


class PXEAPIHandler(BaseHTTPRequestHandler):
    """Handle pixiecore API requests."""

    def log_message(self, format, *args):
        """Override to add prefix."""
        if args:
            msg = format % args
        else:
            msg = format
        print(f"[pxe-api] {msg}")

    def do_GET(self):
        # Pixiecore calls /v1/boot/<mac-address>
        if not self.path.startswith("/v1/boot/"):
            self.send_response(404)
            self.end_headers()
            return

        mac = normalize_mac(self.path[len("/v1/boot/") :])
        try:
            targets = load_targets()
        except ValueError as e:
            self.send_response(500)
            self.end_headers()
            self.log_message(f"ERROR {mac}: {e}")
            return

        if not isinstance(targets, dict):
            self.send_response(500)
            self.end_headers()
            self.log_message(f"ERROR {mac}: targets file must contain a JSON object")
            return

        if mac not in targets:
            # No config for this MAC — pixiecore will ignore it
            self.send_response(404)
            self.end_headers()
            self.log_message(f"SKIP {mac} (not in targets)")
            return

        target = targets[mac]
        if not isinstance(target, dict):
            self.send_response(400)
            self.end_headers()
            self.log_message(f"ERROR {mac}: target config must be a JSON object")
            return

        mode = target.get("mode", "install")

        try:
            if mode == "install":
                host = target.get("host", "unknown")
                config = build_install_config(host, mac)
                self.log_message(f"INSTALL {mac} -> host={host}")
            elif mode == "recovery":
                config = build_recovery_config(mac)
                self.log_message(f"RECOVERY {mac}")
            elif mode == "dgx-spark":
                config = build_dgx_spark_config(target)
                self.log_message(f"DGX-SPARK {mac} -> {target.get('iso_url')}")
            elif mode == "dgx-spark-fastos":
                config = build_dgx_spark_fastos_config(target)
                self.log_message(
                    f"DGX-SPARK-FASTOS {mac} -> {target.get('fastos_url')}"
                )
            elif mode == "kairos-install":
                config = build_kairos_install_config(target, mac)
                self.log_message(
                    f"KAIROS-INSTALL {mac} -> host={target.get('host', '-')} profile={target.get('profile', 'default')}"
                )
            else:
                self.send_response(400)
                self.end_headers()
                self.log_message(f"ERROR {mac}: unknown mode '{mode}'")
                return
        except ValueError as e:
            self.send_response(400)
            self.end_headers()
            self.log_message(f"ERROR {mac}: {e}")
            return

        # Verify boot files exist. Derive the paths from the config rather than
        # assuming BOOT_DIR/vmlinuz — the DGX Spark modes boot a kernel from
        # their own subdirectory, and checking the wrong file would report
        # healthy right up until the machine failed to netboot.
        missing = [
            p[len("file://") :]
            for p in [config["kernel"], *config["initrd"]]
            if p.startswith("file://") and not os.path.isfile(p[len("file://") :])
        ]
        if missing:
            self.send_response(500)
            self.end_headers()
            self.log_message(f"ERROR {mac}: boot files missing: {', '.join(missing)}")
            return

        response = json.dumps(config)
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(response.encode())


def main():
    global BOOT_DIR, TARGETS_FILE, INSTALLER_URL, ISO_NAME

    import argparse

    parser = argparse.ArgumentParser(description="NixFleet Pixiecore API Backend")
    parser.add_argument("--port", type=int, default=API_PORT, help="API port")
    parser.add_argument("--boot-dir", default=BOOT_DIR, help="Boot files directory")
    parser.add_argument(
        "--targets-file", default=TARGETS_FILE, help="PXE targets JSON file"
    )
    parser.add_argument(
        "--installer-url", default=INSTALLER_URL, help="Installer HTTP server URL"
    )
    parser.add_argument("--iso", default=ISO_NAME, help="Install ISO name in boot dir")
    args = parser.parse_args()

    BOOT_DIR = args.boot_dir
    TARGETS_FILE = args.targets_file
    INSTALLER_URL = args.installer_url
    ISO_NAME = args.iso

    # Validate boot directory
    if not os.path.isdir(BOOT_DIR):
        print(f"[pxe-api] WARNING: Boot directory {BOOT_DIR} does not exist")
        print(f"[pxe-api] Run 'installer-setup' to download Ubuntu boot files")

    # Initialize empty targets file if needed
    targets_path = Path(TARGETS_FILE)
    if not targets_path.exists():
        targets_path.parent.mkdir(parents=True, exist_ok=True)
        targets_path.write_text("{}\n")
        print(f"[pxe-api] Created empty targets file: {TARGETS_FILE}")

    server = HTTPServer(("0.0.0.0", args.port), PXEAPIHandler)
    print(f"[pxe-api] NixFleet PXE API server listening on :{args.port}")
    print(f"[pxe-api]   Boot dir:     {BOOT_DIR}")
    print(f"[pxe-api]   Targets file: {TARGETS_FILE}")
    print(f"[pxe-api]   Installer:    {INSTALLER_URL}")
    print(f"[pxe-api]")
    print(f"[pxe-api] Pixiecore should be started with:")
    print(f"[pxe-api]   pixiecore api http://localhost:{args.port} --dhcp-no-bind")
    print()

    try:
        server.serve_forever()
    except KeyboardInterrupt:
        print("\n[pxe-api] Shutting down")
        server.shutdown()


if __name__ == "__main__":
    main()
