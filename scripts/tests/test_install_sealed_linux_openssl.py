import json
import os
import pathlib
import re
import stat
import subprocess
import tempfile
import unittest


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
WRAPPER_SCRIPT = REPO_ROOT / "scripts" / "sealed-linux-openssl-wrapper.sh"
INSTALL_SCRIPT = REPO_ROOT / "scripts" / "install-sealed-linux-openssl.sh"
TOOLCHAIN_SCRIPT = REPO_ROOT / "scripts" / "verify-linux-runtime-toolchain.sh"
PROVENANCE_SCRIPT = REPO_ROOT / "scripts" / "build-release-provenance.py"
WORKFLOW_FILE = REPO_ROOT / ".github" / "workflows" / "station-runtime-release.yml"


def _expected_go_version() -> str:
    content = (REPO_ROOT / "coordinator" / "go.mod").read_text(encoding="utf-8")
    match = re.search(r"(?m)^go ([0-9]+\.[0-9]+(?:\.[0-9]+)?)$", content)
    if match is None:
        raise AssertionError("coordinator/go.mod lacks a valid Go directive")
    return f"go{match.group(1)}"


def _is_ubuntu_2404_with_sudo() -> bool:
    if os.uname().sysname != "Linux" or os.uname().machine != "x86_64":
        return False
    os_release = pathlib.Path("/etc/os-release")
    if not os_release.is_file():
        return False
    text = os_release.read_text(encoding="utf-8")
    if 'ID=ubuntu' not in text and 'ID="ubuntu"' not in text:
        return False
    if 'VERSION_ID="24.04"' not in text and "VERSION_ID=24.04" not in text:
        return False
    sudo = subprocess.run(["sudo", "-n", "true"], capture_output=True, check=False)
    return sudo.returncode == 0


class InstallSealedLinuxOpenSSLTest(unittest.TestCase):
    def test_bash_syntax_all_linux_release_scripts(self) -> None:
        for script in (WRAPPER_SCRIPT, INSTALL_SCRIPT, TOOLCHAIN_SCRIPT):
            proc = subprocess.run(
                ["bash", "-n", str(script)],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, msg=f"{script}: {proc.stderr}")

    def test_workflow_targets_ubuntu_2404_and_linux_scripts(self) -> None:
        wf = WORKFLOW_FILE.read_text(encoding="utf-8")
        self.assertIn("runs-on: ubuntu-24.04", wf)
        self.assertNotIn("runs-on: macos-15-intel", wf)
        self.assertIn("scripts/install-sealed-linux-openssl.sh", wf)
        self.assertIn("scripts/verify-linux-runtime-toolchain.sh", wf)
        self.assertIn("--linux-runtime-toolchain", wf)

    def test_wrapper_rejects_untrusted_location(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            copy = pathlib.Path(tmp) / "openssl"
            copy.write_text(WRAPPER_SCRIPT.read_text(encoding="utf-8"), encoding="utf-8")
            copy.chmod(0o755)
            proc = subprocess.run(
                [str(copy), "version"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 126)
            self.assertIn("root-trusted installation", proc.stderr)

    def test_install_rejects_invalid_paths_and_arg_counts(self) -> None:
        proc_empty = subprocess.run(
            ["bash", str(INSTALL_SCRIPT)],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc_empty.returncode, 2)

        for bad_path in (
            "/tmp/macprovider-openssl-test",
            "/private/var/macprovider-openssl-test",
            "/var/lib/macprovider-openssl-bad/nested",
            "/var/lib/macprovider-openssl-../escape",
            "/var/lib/other",
        ):
            proc = subprocess.run(
                ["bash", str(INSTALL_SCRIPT), bad_path],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 2, msg=f"{bad_path}: {proc.stderr}")
            self.assertIn("/var/lib/macprovider-openssl-*", proc.stderr)

    def test_verify_toolchain_rejects_invalid_openssl_path(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = pathlib.Path(tmp) / "openssl"
            fake_bin.write_text("#!/bin/sh\necho OpenSSL 3.0.13 30 Jan 2024\n", encoding="utf-8")
            fake_bin.chmod(0o755)
            out = pathlib.Path(tmp) / "toolchain.json"
            proc = subprocess.run(
                ["bash", str(TOOLCHAIN_SCRIPT), str(fake_bin), str(out)],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("/var/lib/macprovider-openssl-*/openssl", proc.stderr)

    def test_verify_toolchain_openssl_banner_check(self) -> None:
        script_text = TOOLCHAIN_SCRIPT.read_text(encoding="utf-8")
        match = re.search(
            r'(if \[\[ [^\n]+\]\]; then\n\s+die "unexpected sealed OpenSSL version: \$openssl_ver"\nfi)',
            script_text,
        )
        self.assertIsNotNone(match, msg="could not locate OpenSSL version check in verify-linux-runtime-toolchain.sh")
        check_block = match.group(1)
        harness = f"set -euo pipefail\ndie() {{ printf '%s\\n' \"$*\" >&2; exit 1; }}\nopenssl_ver=\"$1\"\n{check_block}\n"

        for good in (
            "OpenSSL 3.0.13 30 Jan 2024",
            "OpenSSL 3.0.13 30 Jan 2024 (Library: OpenSSL 3.0.13 30 Jan 2024)",
        ):
            proc = subprocess.run(["bash", "-c", harness, "--", good], capture_output=True, text=True, check=False)
            self.assertEqual(proc.returncode, 0, msg=f"{good!r}: {proc.stderr}")

        for bad in (
            "OpenSSL 1.1.1f 31 Mar 2020",
            "OpenSSL 3.0.13",
            "OpenSSL 3.0.13 ",
            "OpenSSL 3.0.13 30 Jan 2024\nextra",
            "OpenSSL 3.0.13 30 Jan 2024\rextra",
        ):
            proc = subprocess.run(["bash", "-c", harness, "--", bad], capture_output=True, text=True, check=False)
            self.assertNotEqual(proc.returncode, 0, msg=f"unexpectedly accepted {bad!r}")

    def _run_provenance(self, toolchain_doc: object, extra_flags: list[str] | None = None) -> subprocess.CompletedProcess[str]:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            tc_path = tmp_path / "toolchain.json"
            tc_path.write_text(json.dumps(toolchain_doc), encoding="utf-8")
            asset = tmp_path / "coordinator-linux-amd64"
            asset.write_bytes(b"test-binary")
            out = tmp_path / "provenance.json"
            flags = extra_flags if extra_flags is not None else ["--linux-runtime-toolchain"]
            return subprocess.run(
                [
                    "python3",
                    str(PROVENANCE_SCRIPT),
                    *flags,
                    "v1.8.347",
                    "a" * 40,
                    "MalibuAI/malibu-core",
                    "true",
                    str(tc_path),
                    str(out),
                    str(asset),
                ],
                capture_output=True,
                text=True,
                check=False,
            )

    def test_provenance_accepts_valid_linux_runtime_toolchain(self) -> None:
        valid = {
            "arch": "x86_64",
            "go": {
                "platform": "linux/amd64",
                "version": _expected_go_version(),
            },
            "openssl": {
                "version": "OpenSSL 3.0.13 30 Jan 2024 (Library: OpenSSL 3.0.13 30 Jan 2024)",
            },
            "os": "ubuntu-24.04",
            "runner": "ubuntu-24.04",
        }
        proc = self._run_provenance(valid)
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)

    def test_provenance_rejects_drifted_linux_runtime_toolchain(self) -> None:
        base = {
            "arch": "x86_64",
            "go": {
                "platform": "linux/amd64",
                "version": _expected_go_version(),
            },
            "openssl": {
                "version": "OpenSSL 3.0.13 30 Jan 2024",
            },
            "os": "ubuntu-24.04",
            "runner": "ubuntu-24.04",
        }
        mutations = [
            {"os": "ubuntu-22.04"},
            {"runner": "macos-15-intel"},
            {"arch": "arm64"},
            {"extra": "field"},
            {"go": {"platform": "darwin/arm64", "version": _expected_go_version()}},
            {"go": {"platform": "linux/amd64", "version": "go1.19.0"}},
            {"openssl": {"version": "OpenSSL 1.1.1f 31 Mar 2020"}},
            {"openssl": {"version": "OpenSSL 3.0.13 30 Jan 2024\nextra"}},
        ]
        for patch in mutations:
            candidate = json.loads(json.dumps(base))
            candidate.update(patch)
            proc = self._run_provenance(candidate)
            self.assertNotEqual(proc.returncode, 0, msg=f"unexpectedly accepted {patch!r}")

    def test_provenance_rejects_conflicting_toolchain_flags(self) -> None:
        proc = self._run_provenance(
            {},
            extra_flags=["--signer-toolchain", "--linux-runtime-toolchain"],
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("cannot combine multiple toolchain profile flags", proc.stderr)

    @unittest.skipUnless(_is_ubuntu_2404_with_sudo(), "requires Ubuntu 24.04 x86_64 with passwordless sudo")
    def test_ubuntu_2404_end_to_end_seal_and_verify(self) -> None:
        sealed_root = pathlib.Path(f"/var/lib/macprovider-openssl-ci-test-{os.getpid()}")
        subprocess.run(["sudo", "rm", "-rf", str(sealed_root)], check=True)
        try:
            install_proc = subprocess.run(
                ["bash", str(INSTALL_SCRIPT), str(sealed_root)],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(install_proc.returncode, 0, msg=install_proc.stderr)
            wrapper = pathlib.Path(install_proc.stdout.strip())
            self.assertEqual(wrapper, sealed_root / "openssl")

            expected_ver = subprocess.run(
                ["/usr/bin/openssl", "version"],
                capture_output=True,
                text=True,
                check=True,
            ).stdout.strip()

            poisoned_env = os.environ.copy()
            poisoned_env.update(
                {
                    "LD_PRELOAD": "/nonexistent/evil.so",
                    "LD_LIBRARY_PATH": "/nonexistent/lib",
                    "OPENSSL_CONF": "/nonexistent/openssl.cnf",
                    "OPENSSL_MODULES": "/nonexistent/modules",
                    "BASH_ENV": "/nonexistent/env.sh",
                }
            )
            ver_proc = subprocess.run(
                [str(wrapper), "version"],
                capture_output=True,
                text=True,
                env=poisoned_env,
                check=False,
            )
            self.assertEqual(ver_proc.returncode, 0, msg=ver_proc.stderr)
            self.assertEqual(ver_proc.stdout.strip(), expected_ver)

            for path in [sealed_root, *sealed_root.rglob("*")]:
                meta = path.lstat()
                self.assertFalse(stat.S_ISLNK(meta.st_mode), msg=f"unexpected symlink {path}")
                self.assertEqual(meta.st_uid, 0, msg=f"expected root uid on {path}")
                self.assertEqual(stat.S_IMODE(meta.st_mode) & 0o022, 0, msg=f"group/world writable {path}")

            if subprocess.run(["command", "-v", "go"], shell=True, capture_output=True).returncode == 0:
                with tempfile.TemporaryDirectory() as tmp:
                    tc_out = pathlib.Path(tmp) / "toolchain.json"
                    tc_proc = subprocess.run(
                        ["bash", str(TOOLCHAIN_SCRIPT), str(wrapper), str(tc_out)],
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    self.assertEqual(tc_proc.returncode, 0, msg=tc_proc.stderr)
                    prov_proc = self._run_provenance(
                        json.loads(tc_out.read_text(encoding="utf-8"))
                    )
                    self.assertEqual(prov_proc.returncode, 0, msg=prov_proc.stderr)
        finally:
            subprocess.run(["sudo", "rm", "-rf", str(sealed_root)], check=False)


if __name__ == "__main__":
    unittest.main()
