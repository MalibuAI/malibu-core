import json
import os
import pathlib
import stat
import subprocess
import tempfile
import unittest


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "install-sealed-release-openssl.sh"

BOTTLE_363_FORMULA = {
    "formulae": [
        {
            "full_name": "openssl@3",
            "versions": {"stable": "3.6.3"},
            "revision": 0,
            "ruby_source_checksum": {
                "sha256": "e15cca35502166eb7a93940f3fe489e490b09a7b9e07ba3145d7ec1471bcd8d1"
            },
            "bottle": {
                "stable": {
                    "rebuild": 1,
                    "files": {
                        "sequoia": {
                            "cellar": "/usr/local/Cellar",
                            "sha256": "5477285c4ebec45713873ae4002affece39e427c5f1b655c6a3df49c6b90f924",
                        }
                    },
                }
            },
        }
    ]
}

SOURCE_3510_FORMULA = {
    "formulae": [
        {
            "full_name": "openssl@3",
            "versions": {"stable": "3.5.10"},
            "revision": 0,
            "urls": {
                "stable": {
                    "url": "https://github.com/openssl/openssl/releases/download/openssl-3.5.10/openssl-3.5.10.tar.gz",
                    "checksum": "809c73022dfbda5dc7c6c6908cb838d59cbbace61c02f4e6b5cbf0b3c456ca03",
                }
            },
            "ruby_source_checksum": {
                "sha256": "1568e01171e98bea6e97be109ad4b21f8d60d3da47b317a1e5709a0cd024ff95"
            },
            "bottle": {
                "stable": {
                    "rebuild": 0,
                    "files": {
                        "arm64_sequoia": {
                            "cellar": "/opt/homebrew/Cellar",
                            "sha256": "eb56ed4fdd3af6052b641db5185817375af1549d17ec94cdf081c95e680bfe68",
                        }
                    },
                }
            },
        }
    ]
}


def _make_exec(path: pathlib.Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


class InstallSealedReleaseOpenSSLTest(unittest.TestCase):
    def test_bash_syntax(self) -> None:
        proc = subprocess.run(
            ["bash", "-n", str(SCRIPT)],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)

    def _run_with_mock_brew(self, formula_doc: dict) -> tuple[subprocess.CompletedProcess[str], list[str]]:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            bin_dir = tmp_path / "bin"
            bin_dir.mkdir()
            formula_path = tmp_path / "formula.json"
            formula_path.write_text(json.dumps(formula_doc), encoding="utf-8")
            log_path = tmp_path / "brew.log"

            _make_exec(bin_dir / "uname", "#!/bin/bash\necho x86_64\n")
            _make_exec(bin_dir / "sw_vers", "#!/bin/bash\necho 15.7.1\n")
            _make_exec(
                bin_dir / "brew",
                f"""#!/bin/bash
printf '%s\\n' "$*" >> "{log_path}"
if [ "$1" = "info" ]; then
  cat "{formula_path}"
  exit 0
fi
if [ "$1" = "fetch" ]; then
  # Stop cleanly after verifying profile selection and fetch mode.
  exit 42
fi
exit 99
""",
            )

            env = os.environ.copy()
            env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"
            env["RUNNER_TEMP"] = str(tmp_path)
            proc = subprocess.run(
                ["bash", str(SCRIPT), "/private/var/macprovider-openssl-test"],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            calls = (
                log_path.read_text(encoding="utf-8").splitlines()
                if log_path.exists()
                else []
            )
            return proc, calls

    def test_accepts_363_bottle_profile(self) -> None:
        proc, calls = self._run_with_mock_brew(BOTTLE_363_FORMULA)
        self.assertEqual(proc.returncode, 42, msg=proc.stderr)
        self.assertIn("fetch --force --bottle-tag=sequoia openssl@3", calls)

    def test_accepts_3510_source_profile(self) -> None:
        proc, calls = self._run_with_mock_brew(SOURCE_3510_FORMULA)
        self.assertEqual(proc.returncode, 42, msg=proc.stderr)
        self.assertIn("fetch --force --build-from-source openssl@3", calls)

    def test_rejects_drifted_source_checksum(self) -> None:
        bad = json.loads(json.dumps(SOURCE_3510_FORMULA))
        bad["formulae"][0]["urls"]["stable"]["checksum"] = "0" * 64
        proc, calls = self._run_with_mock_brew(bad)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("source sha256 drifted", proc.stderr)
        self.assertEqual(len(calls), 1)

    def test_rejects_drifted_formula_checksum(self) -> None:
        bad = json.loads(json.dumps(SOURCE_3510_FORMULA))
        bad["formulae"][0]["ruby_source_checksum"]["sha256"] = "f" * 64
        proc, calls = self._run_with_mock_brew(bad)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("formula sha256 drifted", proc.stderr)
        self.assertEqual(len(calls), 1)

    def test_rejects_unexpected_unreviewed_3510_sequoia_bottle(self) -> None:
        bad = json.loads(json.dumps(SOURCE_3510_FORMULA))
        bad["formulae"][0]["bottle"]["stable"]["files"]["sequoia"] = {
            "cellar": "/usr/local/Cellar",
            "sha256": "a" * 64,
        }
        proc, calls = self._run_with_mock_brew(bad)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("unexpectedly gained an unreviewed", proc.stderr)
        self.assertEqual(len(calls), 1)

    def _run_with_mock_install(
        self,
        formula_doc: dict,
        *,
        expected_sha256: str,
        has_openssl11: bool,
        has_openssl3: bool = True,
    ) -> tuple[subprocess.CompletedProcess[str], list[str]]:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            bin_dir = tmp_path / "bin"
            bin_dir.mkdir()
            formula_path = tmp_path / "formula.json"
            formula_path.write_text(json.dumps(formula_doc), encoding="utf-8")
            artifact_path = tmp_path / "openssl-artifact.tgz"
            artifact_path.write_bytes(b"mock-artifact")
            log_path = tmp_path / "brew.log"

            _make_exec(bin_dir / "uname", "#!/bin/bash\necho x86_64\n")
            _make_exec(bin_dir / "sw_vers", "#!/bin/bash\necho 15.7.1\n")
            _make_exec(bin_dir / "shasum", f"#!/bin/bash\necho '{expected_sha256}  {artifact_path}'\n")
            has_11_flag = "0" if has_openssl11 else "1"
            has_3_flag = "0" if has_openssl3 else "1"
            _make_exec(
                bin_dir / "brew",
                f"""#!/bin/bash
printf '%s\\n' "$*" >> "{log_path}"
case "$1" in
  info)
    cat "{formula_path}"
    exit 0
    ;;
  fetch)
    exit 0
    ;;
  --cache)
    echo "{artifact_path}"
    exit 0
    ;;
  list)
    if [ "${{@: -1}}" = "openssl@1.1" ]; then
      exit {has_11_flag}
    fi
    if [ "${{@: -1}}" = "openssl@3" ]; then
      exit {has_3_flag}
    fi
    ;;
  unlink)
    exit 0
    ;;
  reinstall|install)
    exit 43
    ;;
esac
exit 99
""",
            )

            env = os.environ.copy()
            env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"
            env["RUNNER_TEMP"] = str(tmp_path)
            proc = subprocess.run(
                ["bash", str(SCRIPT), "/private/var/macprovider-openssl-test"],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            calls = (
                log_path.read_text(encoding="utf-8").splitlines()
                if log_path.exists()
                else []
            )
            return proc, calls

    def test_bottle_profile_unlinks_openssl11_before_reinstall(self) -> None:
        bottle_sha = BOTTLE_363_FORMULA["formulae"][0]["bottle"]["stable"]["files"]["sequoia"]["sha256"]
        proc, calls = self._run_with_mock_install(
            BOTTLE_363_FORMULA,
            expected_sha256=bottle_sha,
            has_openssl11=True,
            has_openssl3=True,
        )
        self.assertEqual(proc.returncode, 43, msg=proc.stderr)
        self.assertIn("unlink --formula openssl@1.1", calls)
        self.assertIn("reinstall --force-bottle openssl@3", calls)
        self.assertLess(
            calls.index("unlink --formula openssl@1.1"),
            calls.index("reinstall --force-bottle openssl@3"),
        )

    def test_bottle_profile_skips_unlink_when_openssl11_absent(self) -> None:
        bottle_sha = BOTTLE_363_FORMULA["formulae"][0]["bottle"]["stable"]["files"]["sequoia"]["sha256"]
        proc, calls = self._run_with_mock_install(
            BOTTLE_363_FORMULA,
            expected_sha256=bottle_sha,
            has_openssl11=False,
            has_openssl3=True,
        )
        self.assertEqual(proc.returncode, 43, msg=proc.stderr)
        self.assertNotIn("unlink --formula openssl@1.1", calls)
        self.assertIn("reinstall --force-bottle openssl@3", calls)

    def test_source_profile_uses_shared_install_helper(self) -> None:
        script_text = SCRIPT.read_text(encoding="utf-8")
        self.assertIn("install_or_reinstall_openssl3 --force-bottle", script_text)
        self.assertIn("install_or_reinstall_openssl3 --build-from-source", script_text)

    def test_rejects_unknown_version(self) -> None:
        bad = json.loads(json.dumps(SOURCE_3510_FORMULA))
        bad["formulae"][0]["versions"]["stable"] = "3.5.99"
        proc, calls = self._run_with_mock_brew(bad)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("version drifted", proc.stderr)
        self.assertEqual(len(calls), 1)


if __name__ == "__main__":
    unittest.main()
