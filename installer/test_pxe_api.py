#!/usr/bin/env python3
"""Unit and HTTP handler tests for pxe-api.py boot config builders.

Run either:
  python3 -m unittest -v installer/test_pxe_api.py
  python3 installer/test_pxe_api.py
"""

import importlib.util
import json
import os
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from http.server import HTTPServer
from pathlib import Path

spec = importlib.util.spec_from_file_location(
    "pxe_api", Path(__file__).parent / "pxe-api.py"
)
pxe_api = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pxe_api)

MAC = "aa:bb:cc:dd:ee:ff"


class PxeApiTestBase(unittest.TestCase):
    def setUp(self):
        self._orig_boot_dir = pxe_api.BOOT_DIR
        self._orig_targets_file = pxe_api.TARGETS_FILE
        self._orig_installer_url = pxe_api.INSTALLER_URL
        self._orig_iso_name = pxe_api.ISO_NAME

    def tearDown(self):
        pxe_api.BOOT_DIR = self._orig_boot_dir
        pxe_api.TARGETS_FILE = self._orig_targets_file
        pxe_api.INSTALLER_URL = self._orig_installer_url
        pxe_api.ISO_NAME = self._orig_iso_name


class TestDGXSparkModes(PxeApiTestBase):
    def test_dgx_spark_cmdline(self):
        cfg = pxe_api.build_dgx_spark_config(
            {"iso_url": "http://srv/base_os_7.0.0.iso"}
        )
        cmd = cfg["cmdline"]
        # The two DGX-specific arguments that a generic Ubuntu cmdline would omit.
        self.assertIn("nvme-core.multipath=n", cmd)
        self.assertIn("nouveau.modeset=0", cmd)
        self.assertIn("autoinstall", cmd)
        self.assertIn("ip=dhcp", cmd)
        self.assertIn("url=http://srv/base_os_7.0.0.iso", cmd)
        # Must not inherit the Ubuntu path's ramdisk/nocloud args.
        self.assertNotIn("ds=nocloud-net", cmd)
        # Boots from its own subdir, not the shared Ubuntu one.
        self.assertTrue(cfg["kernel"].endswith("/dgx-spark/vmlinuz"), cfg["kernel"])

    def test_dgx_spark_requires_iso_url(self):
        for bad in ({}, {"iso_url": ""}):
            with self.subTest(bad=bad):
                with self.assertRaises(ValueError):
                    pxe_api.build_dgx_spark_config(bad)

    def test_fastos_cmdline(self):
        cfg = pxe_api.build_dgx_spark_fastos_config(
            {"fastos_url": "http://srv/usb.customer.tar.gz"}
        )
        cmd = cfg["cmdline"]
        self.assertIn("pxeinstall=true", cmd)
        self.assertIn("fastos_usbimg_url=http://srv/usb.customer.tar.gz", cmd)
        # 921600 is genuinely the documented baud, and the ARM watchdog arg is
        # required — both look like typos to a reviewer, so pin them.
        self.assertIn("console=ttyS0,921600", cmd)
        self.assertIn("sbsa_gwdt.action=1", cmd)
        self.assertIn("noui", cmd)
        # static_ip is opt-in; absent unless asked for.
        self.assertNotIn("static_ip=", cmd)

    def test_fastos_optional_flags(self):
        cfg = pxe_api.build_dgx_spark_fastos_config(
            {
                "fastos_url": "http://srv/x.tar.gz",
                "static_ip": "10.0.3.10:10.0.3.1",
                "usb_skipfw": True,
            }
        )
        cmd = cfg["cmdline"]
        self.assertIn("static_ip=10.0.3.10:10.0.3.1", cmd)
        self.assertIn("usb.skipfw", cmd)
        # usb.shell not requested, so it must not appear.
        self.assertNotIn("usb.shell", cmd)

    def test_fastos_requires_url(self):
        with self.assertRaises(ValueError):
            pxe_api.build_dgx_spark_fastos_config({})


class TestUbuntuModes(PxeApiTestBase):
    def test_existing_modes_unchanged(self):
        """The Ubuntu paths must keep booting from the shared BOOT_DIR."""
        inst = pxe_api.build_install_config("gtr-150", MAC)
        self.assertTrue(inst["kernel"].endswith("/vmlinuz"), inst["kernel"])
        self.assertNotIn("/dgx-spark/", inst["kernel"])
        self.assertIn("ds=nocloud-net", inst["cmdline"])
        rec = pxe_api.build_recovery_config(MAC)
        self.assertIn("ip=dhcp", rec["cmdline"])

    def test_recovery_boots_the_iso_without_autoinstall(self):
        """casper needs the ISO (url=) to start a live system; recovery must not install."""
        rec = pxe_api.build_recovery_config(MAC)
        self.assertIn(
            f"url={pxe_api.INSTALLER_URL}/boot/{pxe_api.ISO_NAME} ",
            rec["cmdline"],
        )
        self.assertNotIn("autoinstall", rec["cmdline"])

    def test_recovery_seed_only_when_served(self):
        """Recovery adds the NoCloud seed only if recovery/user-data exists."""
        with tempfile.TemporaryDirectory() as root:
            pxe_api.BOOT_DIR = f"{root}/boot"
            rec = pxe_api.build_recovery_config(MAC)["cmdline"]
            self.assertNotIn("cloud-config-url", rec)
            Path(root, "recovery").mkdir()
            Path(root, "recovery", "user-data").write_text("#cloud-config\n")
            rec = pxe_api.build_recovery_config(MAC)["cmdline"]
            self.assertIn(
                f"cloud-config-url={pxe_api.INSTALLER_URL}/recovery/user-data ", rec
            )
            self.assertNotIn(";", rec)
            self.assertNotIn("\\", rec)
            self.assertNotIn("autoinstall", rec)

    def test_ubuntu_modes_pin_dhcp_to_boot_nic(self):
        """casper must DHCP only on the PXE NIC, not keep the first lease of any NIC."""
        for cfg in (
            pxe_api.build_install_config("hs-1", MAC),
            pxe_api.build_recovery_config(MAC),
        ):
            self.assertIn("BOOTIF=01-aa-bb-cc-dd-ee-ff ", cfg["cmdline"])

    def test_install_iso_is_configurable(self):
        """The install ISO comes from ISO_NAME, not a hardcoded release."""
        pxe_api.ISO_NAME = "ubuntu-26.04.1-live-server-amd64.iso"
        cmd = pxe_api.build_install_config("hs-1", MAC)["cmdline"]
        self.assertIn("/boot/ubuntu-26.04.1-live-server-amd64.iso ", cmd)
        self.assertNotIn("25.04", cmd)


class TestKairosInstallMode(PxeApiTestBase):
    def test_kairos_defaults_without_profile_or_host(self):
        cfg = pxe_api.build_kairos_install_config({"mode": "kairos-install"}, MAC)
        self.assertEqual(cfg["kernel"], f"file://{pxe_api.BOOT_DIR}/kairos/kairos-kernel")
        self.assertEqual(
            cfg["initrd"], [f"file://{pxe_api.BOOT_DIR}/kairos/kairos-initrd"]
        )
        tokens = cfg["cmdline"].split()
        self.assertIn("netboot", tokens)
        self.assertIn("nodepair.enable=false", tokens)
        self.assertIn("ip=dhcp", tokens)
        self.assertIn("BOOTIF=01-aa-bb-cc-dd-ee-ff", tokens)
        self.assertIn(
            f"rd.live.squashimg={pxe_api.INSTALLER_URL}/boot/kairos/kairos.squashfs",
            tokens,
        )
        self.assertIn(
            f"kairos.config_url={pxe_api.INSTALLER_URL}/kairos-config/{MAC}",
            tokens,
        )

    def test_kairos_profile_and_host_defaults(self):
        cfg = pxe_api.build_kairos_install_config(
            {"mode": "kairos-install", "host": "hs-1", "profile": "hyperscale"},
            "AA-BB-CC-DD-EE-01",
        )
        self.assertEqual(
            cfg["kernel"],
            f"file://{pxe_api.BOOT_DIR}/kairos/kairos-hyperscale-kernel",
        )
        self.assertEqual(
            cfg["initrd"],
            [f"file://{pxe_api.BOOT_DIR}/kairos/kairos-hyperscale-initrd"],
        )
        self.assertIn("BOOTIF=01-aa-bb-cc-dd-ee-01", cfg["cmdline"])
        self.assertIn(
            f"rd.live.squashimg={pxe_api.INSTALLER_URL}/boot/kairos/kairos-hyperscale.squashfs",
            cfg["cmdline"],
        )
        self.assertIn(
            f"kairos.config_url={pxe_api.INSTALLER_URL}/hosts/hs-1/cloud-config.yaml",
            cfg["cmdline"],
        )

    def test_kairos_matches_pxe_target_example_contract(self):
        """Matches k0s-kairos/nixfleet/pxe/pxe-target-example.json verbatim."""
        pxe_api.BOOT_DIR = "/srv/installer/boot"
        pxe_api.INSTALLER_URL = "http://192.168.3.131:8889"
        examples = {
            "aa:bb:cc:dd:ee:01": {
                "mode": "kairos-install",
                "host": "hs-1",
                "profile": "hyperscale",
                "kernel": "file:///srv/installer/boot/kairos/kairos-hyperscale-kernel",
                "initrd": [
                    "file:///srv/installer/boot/kairos/kairos-hyperscale-initrd"
                ],
                "squashfs_url": "http://192.168.3.131:8889/boot/kairos/kairos-hyperscale.squashfs",
                "config_url": "http://192.168.3.131:8889/hosts/hs-1/cloud-config.yaml",
                "cmdline": "netboot nodepair.enable=false ip=dhcp BOOTIF=01-aa-bb-cc-dd-ee-01 rd.live.squashimg=http://192.168.3.131:8889/boot/kairos/kairos-hyperscale.squashfs kairos.config_url=http://192.168.3.131:8889/hosts/hs-1/cloud-config.yaml console=tty0 console=ttyS0,115200n8",
            },
            "aa:bb:cc:dd:ee:02": {
                "mode": "kairos-install",
                "host": "gtr-1",
                "profile": "rocm",
                "kernel": "file:///srv/installer/boot/kairos/kairos-rocm-kernel",
                "initrd": ["file:///srv/installer/boot/kairos/kairos-rocm-initrd"],
                "squashfs_url": "http://192.168.3.131:8889/boot/kairos/kairos-rocm.squashfs",
                "config_url": "http://192.168.3.131:8889/hosts/gtr-1/cloud-config.yaml",
                "cmdline": "netboot nodepair.enable=false ip=dhcp BOOTIF=01-aa-bb-cc-dd-ee-02 rd.live.squashimg=http://192.168.3.131:8889/boot/kairos/kairos-rocm.squashfs kairos.config_url=http://192.168.3.131:8889/hosts/gtr-1/cloud-config.yaml iommu=pt amdgpu.sg_display=0 console=tty0",
            },
        }
        for mac, target in examples.items():
            with self.subTest(mac=mac):
                cfg = pxe_api.build_kairos_install_config(target, mac)
                self.assertEqual(cfg["kernel"], target["kernel"])
                self.assertEqual(cfg["initrd"], target["initrd"])
                self.assertEqual(cfg["cmdline"], target["cmdline"])

    def test_kairos_console_and_extra_cmdline(self):
        cfg = pxe_api.build_kairos_install_config(
            {
                "mode": "kairos-install",
                "host": "gtr-1",
                "profile": "rocm",
                "console": ["tty0", "console=ttyS0,115200n8"],
                "extra_cmdline": "iommu=pt amdgpu.sg_display=0",
            },
            MAC,
        )
        self.assertTrue(
            cfg["cmdline"].endswith(
                "console=tty0 console=ttyS0,115200n8 iommu=pt amdgpu.sg_display=0"
            ),
            cfg["cmdline"],
        )

    def test_kairos_initrd_accepts_string_override(self):
        cfg = pxe_api.build_kairos_install_config(
            {
                "mode": "kairos-install",
                "initrd": f"file://{pxe_api.BOOT_DIR}/kairos/custom-initrd",
            },
            MAC,
        )
        self.assertEqual(
            cfg["initrd"], [f"file://{pxe_api.BOOT_DIR}/kairos/custom-initrd"]
        )

    def test_kairos_rejects_invalid_inputs_and_traversal(self):
        with tempfile.TemporaryDirectory() as root:
            boot_dir = Path(root) / "boot"
            boot_dir.mkdir()
            outside = Path(root) / "secret-file"
            outside.write_text("secret")
            symlink_escape = boot_dir / "escape"
            os.symlink(outside, symlink_escape)
            pxe_api.BOOT_DIR = str(boot_dir)

            bad_cases = [
                ("invalid mac", {"mode": "kairos-install"}, "not-a-mac"),
                ("bad profile slash", {"profile": "../evil"}, MAC),
                ("bad profile dotdot", {"profile": ".."}, MAC),
                ("bad host slash", {"host": "hs-1/../../etc"}, MAC),
                ("kernel http scheme", {"kernel": "http://example.com/vmlinuz"}, MAC),
                (
                    "kernel traversal",
                    {"kernel": f"file://{boot_dir}/../secret-file"},
                    MAC,
                ),
                ("kernel outside boot_dir", {"kernel": "file:///etc/passwd"}, MAC),
                (
                    "kernel symlink escape",
                    {"kernel": f"file://{symlink_escape}"},
                    MAC,
                ),
                (
                    "initrd traversal",
                    {"initrd": [f"file://{boot_dir}/../secret-file"]},
                    MAC,
                ),
                ("initrd empty list", {"initrd": []}, MAC),
                ("empty squashfs_url", {"squashfs_url": ""}, MAC),
                ("bad squashfs_url scheme", {"squashfs_url": "file:///tmp/x"}, MAC),
                (
                    "squashfs_url whitespace",
                    {"squashfs_url": "http://srv/a.squashfs bad=1"},
                    MAC,
                ),
                ("empty config_url", {"config_url": ""}, MAC),
                ("bare http squashfs_url", {"squashfs_url": "http://"}, MAC),
                ("bare https config_url", {"config_url": "https://"}, MAC),
                (
                    "squashfs_url nul",
                    {"squashfs_url": "http://srv/a\x00b.squashfs"},
                    MAC,
                ),
                (
                    "config_url nul",
                    {"config_url": "http://srv/c\x00d.yaml"},
                    MAC,
                ),
                (
                    "squashfs_url control char del",
                    {"squashfs_url": "http://srv/a\x7fb.squashfs"},
                    MAC,
                ),
                ("cmdline newline", {"cmdline": "netboot\ninit=/bin/sh"}, MAC),
                ("cmdline nul", {"cmdline": "netboot\x00evil"}, MAC),
                ("cmdline tab", {"cmdline": "netboot\tfoo=1"}, MAC),
                ("extra_cmdline newline", {"extra_cmdline": "a=1\rb=2"}, MAC),
                ("extra_cmdline nul str", {"extra_cmdline": "a=1\x00b=2"}, MAC),
                ("extra_cmdline tab str", {"extra_cmdline": "a=1\tb=2"}, MAC),
                ("extra_cmdline nul list", {"extra_cmdline": ["a=1\x00b=2"]}, MAC),
                ("extra_cmdline del list", {"extra_cmdline": ["a=1\x7fb=2"]}, MAC),
                ("console newline", {"console": "tty0\nttyS0"}, MAC),
                ("console nul str", {"console": "tty0\x00ttyS0"}, MAC),
                ("console tab str", {"console": "tty0\tttyS0"}, MAC),
                ("console nul list", {"console": ["tty0\x00ttyS0"]}, MAC),
                ("console del list", {"console": ["tty0\x7f"]}, MAC),
                (
                    "host trailing newline with url overrides",
                    {
                        "mode": "kairos-install",
                        "host": "hs-1\n",
                        "config_url": "http://srv/c.yaml",
                    },
                    MAC,
                ),
                (
                    "profile trailing newline with url overrides",
                    {
                        "mode": "kairos-install",
                        "profile": "p\n",
                        "kernel": f"file://{boot_dir}/kairos-kernel",
                        "initrd": [f"file://{boot_dir}/kairos-initrd"],
                        "squashfs_url": "http://srv/s.squashfs",
                    },
                    MAC,
                ),
                ("mac trailing newline", {"mode": "kairos-install"}, f"{MAC}\n"),
            ]
            for label, target, mac in bad_cases:
                with self.subTest(label=label):
                    with self.assertRaises(ValueError):
                        pxe_api.build_kairos_install_config(target, mac)


class _QuietHandler(pxe_api.PXEAPIHandler):
    def log_message(self, format, *args):
        return


class TestPXEAPIHandlerHTTP(PxeApiTestBase):
    def _start_server(self, targets):
        self._tmpdir = tempfile.TemporaryDirectory()
        root = Path(self._tmpdir.name)
        boot_dir = root / "boot"
        boot_dir.mkdir()
        targets_file = root / "pxe-targets.json"
        targets_file.write_text(json.dumps(targets))

        pxe_api.BOOT_DIR = str(boot_dir)
        pxe_api.TARGETS_FILE = str(targets_file)
        pxe_api.INSTALLER_URL = "http://192.168.3.131:8889"

        server = HTTPServer(("127.0.0.1", 0), _QuietHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        return root, boot_dir, server, thread

    def _stop_server(self, server, thread):
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)
        self._tmpdir.cleanup()

    def _get(self, port, path):
        req = urllib.request.Request(f"http://127.0.0.1:{port}{path}")
        try:
            with urllib.request.urlopen(req, timeout=5) as resp:
                return resp.status, resp.read().decode()
        except urllib.error.HTTPError as e:
            body = e.read().decode()
            e.close()
            return e.code, body

    def test_http_kairos_install_200_500_404_400(self):
        targets = {
            MAC: {
                "mode": "kairos-install",
                "host": "hs-1",
                "profile": "hyperscale",
            },
            "11:22:33:44:55:66": {
                "mode": "kairos-install",
                "kernel": "file:///etc/passwd",
            },
        }
        _, boot_dir, server, thread = self._start_server(targets)
        try:
            port = server.server_address[1]

            # Unknown path -> 404
            status, _ = self._get(port, "/healthz")
            self.assertEqual(status, 404)

            # Unknown MAC -> 404
            status, _ = self._get(port, "/v1/boot/00:00:00:00:00:00")
            self.assertEqual(status, 404)

            # Missing boot files -> 500
            status, _ = self._get(port, f"/v1/boot/{MAC}")
            self.assertEqual(status, 500)

            # Traversal / outside BOOT_DIR -> 400 (never reaches 500/200 oracle)
            status, _ = self._get(port, "/v1/boot/11-22-33-44-55-66")
            self.assertEqual(status, 400)

            # Create boot files -> 200 with valid JSON payload
            kairos_dir = boot_dir / "kairos"
            kairos_dir.mkdir()
            (kairos_dir / "kairos-hyperscale-kernel").write_bytes(b"kernel")
            (kairos_dir / "kairos-hyperscale-initrd").write_bytes(b"initrd")

            status, body = self._get(port, "/v1/boot/AA-BB-CC-DD-EE-FF")
            self.assertEqual(status, 200)
            payload = json.loads(body)
            self.assertEqual(
                payload["kernel"], f"file://{kairos_dir}/kairos-hyperscale-kernel"
            )
            self.assertEqual(
                payload["initrd"], [f"file://{kairos_dir}/kairos-hyperscale-initrd"]
            )
            self.assertIn("BOOTIF=01-aa-bb-cc-dd-ee-ff", payload["cmdline"])
            self.assertIn("netboot nodepair.enable=false ip=dhcp", payload["cmdline"])
            self.assertIn(
                "kairos.config_url=http://192.168.3.131:8889/hosts/hs-1/cloud-config.yaml",
                payload["cmdline"],
            )
        finally:
            self._stop_server(server, thread)

    def test_http_rejects_non_dict_targets_and_control_chars(self):
        targets = {
            "aa:bb:cc:dd:ee:01": "not-a-dict",
            "aa:bb:cc:dd:ee:02": None,
            "aa:bb:cc:dd:ee:03": ["unexpected", "list"],
            "aa:bb:cc:dd:ee:04": {
                "mode": "kairos-install",
                "cmdline": "netboot\x00evil",
            },
            "aa:bb:cc:dd:ee:05": {
                "mode": "kairos-install",
                "host": "hs-1\n",
                "config_url": "http://srv/c.yaml",
            },
            "aa:bb:cc:dd:ee:06": {
                "mode": "kairos-install",
                "squashfs_url": "http://",
            },
        }
        _, _, server, thread = self._start_server(targets)
        try:
            port = server.server_address[1]
            for mac in (
                "aa:bb:cc:dd:ee:01",
                "aa:bb:cc:dd:ee:02",
                "aa:bb:cc:dd:ee:03",
                "aa:bb:cc:dd:ee:04",
                "aa:bb:cc:dd:ee:05",
                "aa:bb:cc:dd:ee:06",
            ):
                with self.subTest(mac=mac):
                    status, _ = self._get(port, f"/v1/boot/{mac}")
                    self.assertEqual(status, 400)
        finally:
            self._stop_server(server, thread)

    def test_http_handles_non_dict_top_level_targets_file(self):
        for bad_top_level in ([], None):
            with self.subTest(top_level=bad_top_level):
                _, _, server, thread = self._start_server(bad_top_level)
                try:
                    port = server.server_address[1]
                    status, _ = self._get(port, f"/v1/boot/{MAC}")
                    self.assertIn(status, (400, 500))
                finally:
                    self._stop_server(server, thread)


if __name__ == "__main__":
    unittest.main()
