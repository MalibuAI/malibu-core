"""Tests for the TEE classifier image inputs (deploy/tee-classifier)."""

from __future__ import annotations

import hashlib
import importlib.util
import io
import os
import re
import shutil
import stat
import subprocess
import sys
import unittest
import urllib.error
import urllib.request
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
DIR = ROOT / "deploy" / "tee-classifier"
sys.path.insert(0, str(DIR))

import fetch_weights as fw  # noqa: E402

TOKEN = "hf_" + "t" * 34
SIZING = ["--port", "8081", "--threads", "2", "--threads-batch", "2", "--ctx-size", "4096",
          "--parallel", "1", "--batch-size", "512", "--ubatch-size", "256"]


class FakeResp(io.BytesIO):
    def __enter__(self):
        return self

    def __exit__(self, *a):
        self.close()


class FakeOpener:
    def __init__(self, body: bytes, error: int | None = None):
        self.body, self.error, self.requests = body, error, []

    def open(self, req, timeout=None):
        self.requests.append(req)
        if self.error:
            raise urllib.error.HTTPError(req.full_url, self.error, "denied", {}, None)
        return FakeResp(self.body)


class FetchWeightsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = TemporaryDirectory()
        self.out = Path(self.tmp.name)
        self.body = b"weights"
        pin = {"model.safetensors": (len(self.body), hashlib.sha256(self.body).hexdigest())}
        p = mock.patch.object(fw, "FILES", pin)
        p.start()
        self.addCleanup(p.stop)
        self.addCleanup(self.tmp.cleanup)

    def fetch(self, opener):
        fw.fetch(opener, "model.safetensors", TOKEN, self.out / "model.safetensors")

    def test_match_is_written(self):
        opener = FakeOpener(self.body)
        self.fetch(opener)
        self.assertEqual((self.out / "model.safetensors").read_bytes(), self.body)
        req = opener.requests[0]
        self.assertEqual(req.full_url, f"https://huggingface.co/{fw.REPO}/resolve/{fw.REVISION}/model.safetensors")
        self.assertEqual(req.get_header("Authorization"), f"Bearer {TOKEN}")

    def test_wrong_hash_fails_and_leaves_nothing(self):
        with self.assertRaises(SystemExit) as e:
            self.fetch(FakeOpener(b"weighTs"))
        self.assertIn("sha256", str(e.exception))
        self.assertEqual(list(self.out.iterdir()), [])

    def test_short_and_long_bodies_fail(self):
        for body in (b"weight", b"weights!"):
            with self.subTest(body=body), self.assertRaises(SystemExit):
                self.fetch(FakeOpener(body))
            self.assertEqual(list(self.out.iterdir()), [])

    def test_http_error_never_shows_the_token(self):
        with self.assertRaises(SystemExit) as e:
            self.fetch(FakeOpener(b"", error=403))
        self.assertIn("HTTP 403", str(e.exception))
        self.assertNotIn(TOKEN, str(e.exception))
        self.assertIsNone(e.exception.__cause__)

    def test_token_file_rules(self):
        p = self.out / "t"
        for bad in (b"", b"  \n", b"a b", b"x" * 4097, "tök".encode()):
            p.write_bytes(bad)
            with self.subTest(bad=bad), self.assertRaises(SystemExit):
                fw.read_token(p)
        p.write_bytes(TOKEN.encode() + b"\n")
        self.assertEqual(fw.read_token(p), TOKEN)

class PinsTest(unittest.TestCase):
    def test_pins_are_complete(self):
        self.assertRegex(fw.REVISION, r"^[0-9a-f]{40}$")
        for name, (size, digest) in fw.FILES.items():
            self.assertGreater(size, 0, name)
            self.assertRegex(digest, r"^[0-9a-f]{64}$", name)
        for name in ("model.safetensors", "tokenizer.json", "tokenizer_config.json", "config.json",
                     "LICENSE.txt", "USE_POLICY.md"):
            self.assertIn(name, fw.FILES)


class RedirectTest(unittest.TestCase):
    def redirect(self, newurl):
        h = fw.StripAuthRedirect()
        req = urllib.request.Request("https://huggingface.co/x", headers={"Authorization": f"Bearer {TOKEN}"})
        return h.redirect_request(req, None, 302, "Found", {}, newurl)

    def test_cdn_redirect_drops_the_token(self):
        for url in ("https://cas-bridge.xethub.hf.co/a?sig=1", "https://cdn-lfs.huggingface.co/b"):
            with self.subTest(url=url):
                new = self.redirect(url)
                self.assertIsNone(new.get_header("Authorization"))

    def test_same_host_redirect_keeps_the_token(self):
        new = self.redirect("https://huggingface.co/api/resolve-cache/x")
        self.assertEqual(new.get_header("Authorization"), f"Bearer {TOKEN}")

    def test_other_hosts_and_http_are_refused(self):
        for url in ("https://evil.example/x", "http://cdn-lfs.huggingface.co/x",
                    "https://huggingface.co.evil.example/x", "https://hf.co.evil.example/x"):
            with self.subTest(url=url), self.assertRaises(urllib.error.HTTPError):
                self.redirect(url)


@unittest.skipUnless(shutil.which("cc"), "needs a C compiler")
class LauncherTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = TemporaryDirectory()
        d = Path(cls.tmp.name)
        cls.dump = d / "dump"
        server = d / "server"
        server.write_text(f'#!/bin/sh\n{{ printf "%s\\n" "$@"; echo ENV; /usr/bin/env; echo CWD; pwd -P; }} > "{cls.dump}"\n')
        server.chmod(server.stat().st_mode | stat.S_IXUSR)
        cls.launcher = d / "launcher"
        subprocess.run(["cc", "-Wall", "-Wextra", "-Werror", f'-DSERVER_PATH="{server}"', f'-DMODEL_PATH="/m.gguf"',
                        "-o", str(cls.launcher), str(DIR / "launcher.c")], check=True)

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def run_launcher(self, *args, env=None, cwd=None):
        self.dump.unlink(missing_ok=True)
        return subprocess.run([str(self.launcher), *args], capture_output=True, text=True, cwd=cwd,
                              env=env if env is not None else {**os.environ, "LLAMA_ARG_TOOLS": "all", "LLAMA_ARG_UI": "1"})

    def test_fixed_argv_and_empty_environment(self):
        r = self.run_launcher(*SIZING, cwd=self.tmp.name)
        self.assertEqual(r.returncode, 0, r.stderr)
        argv, rest = self.dump.read_text().split("ENV\n")
        env, cwd = rest.split("CWD\n")
        self.assertEqual(cwd, "/\n")
        self.assertEqual(argv.splitlines(), [
            "--model", "/m.gguf", "--alias", "llama-guard-3-1b", "--host", "0.0.0.0",
            "--port", "8081", "--threads", "2", "--threads-batch", "2", "--ctx-size", "4096",
            "--parallel", "1", "--batch-size", "512", "--ubatch-size", "256",
            "--no-webui", "--no-slots", "--offline", "--cache-ram", "0", "--fit", "off", "--log-disable"])
        self.assertNotIn("LLAMA_ARG", env)
        # /bin/sh may set PWD/SHLVL itself; nothing may come from the caller.
        for line in env.splitlines():
            self.assertRegex(line, r"^(PWD|SHLVL|_|OLDPWD)=")

    def test_flag_order_does_not_matter(self):
        pairs = [SIZING[i:i + 2] for i in range(0, len(SIZING), 2)][::-1]
        self.assertEqual(self.run_launcher(*[x for p in pairs for x in p]).returncode, 0)

    def test_refusals(self):
        bad = {
            "nothing": [],
            "missing flag": SIZING[:-2],
            "extra flag": [*SIZING, "--tools", "all"],
            "unknown flag": ["--tools", *SIZING[1:]],
            "duplicate": [*SIZING[:-2], "--port", "8082"],
            "leading zero": [*SIZING[:-1], "0256"],
            "sign": [*SIZING[:-1], "+256"],
            "not a number": [*SIZING[:-1], "256k"],
            "port too low": ["--port", "80", *SIZING[2:]],
            "too many threads": [*SIZING[:2], "--threads", "999", *SIZING[4:]],
            "ubatch above batch": [*SIZING[:-1], "1024"],
            "model override": ["--model", "/x.gguf", *SIZING[2:]],
            "version plus": ["--version", "--tools"],
        }
        for name, args in bad.items():
            with self.subTest(name):
                r = self.run_launcher(*args)
                self.assertEqual(r.returncode, 64, (args, r.stdout, r.stderr))
                self.assertFalse(self.dump.exists())

    def test_version_and_list_devices(self):
        for flag in ("--version", "--list-devices"):
            self.assertEqual(self.run_launcher(flag).returncode, 0)
            self.assertEqual(self.dump.read_text().split("ENV\n")[0].splitlines(), [flag])


class DockerfilePinsTest(unittest.TestCase):
    def setUp(self):
        self.text = (DIR / "Dockerfile").read_text()
        # Join continuation lines into whole instructions.
        joined = re.sub(r"\\\n", " ", self.text)
        self.instructions = [ln.strip() for ln in joined.splitlines() if ln.strip() and not ln.lstrip().startswith("#")]

    def test_every_base_image_is_pinned_by_digest(self):
        froms = [i for i in self.instructions if i.startswith("FROM ")]
        self.assertGreaterEqual(len(froms), 4)
        for f in froms:
            ref = f.split()[1]
            if ref in ("runtime-base", "convert-env"):
                continue
            self.assertRegex(ref, r"@sha256:[0-9a-f]{64}$", f)

    def test_every_download_is_pinned(self):
        for i in self.instructions:
            if not i.startswith("ADD "):
                continue
            if ".git#" in i:
                self.assertRegex(i, r"\.git#[0-9a-f]{40} ", i)
            else:
                self.assertRegex(i, r"--checksum=sha256:[0-9a-f]{64} ", i)

    def test_builds_run_offline_and_only_the_fetch_sees_the_secret(self):
        runs = [i for i in self.instructions if i.startswith("RUN ")]
        secret = [r for r in runs if "type=secret" in r]
        self.assertEqual(len(secret), 1)
        self.assertIn("fetch_weights.py", secret[0])
        for r in runs:
            if "cmake --build" in r or "/opt/cmake/bin/cmake" in r or "convert_hf_to_gguf" in r:
                self.assertTrue(r.startswith("RUN --network=none "), r)
            if "pip install" in r:
                for flag in ("--require-hashes", "--only-binary=:all:", "--no-deps"):
                    self.assertIn(flag, r)

    def test_no_web_ui_download_and_no_token_in_args_or_env(self):
        self.assertIn("-DLLAMA_USE_PREBUILT_UI=OFF", self.text)
        self.assertIn("-DLLAMA_BUILD_UI=OFF", self.text)
        for i in self.instructions:
            if i.startswith(("ARG ", "ENV ")):
                self.assertNotRegex(i.upper(), r"TOKEN|SECRET|PASSWORD", i)

    def stage(self, header):
        stages = re.split(r"^FROM ", self.text, flags=re.M)
        found = [st for st in stages if st.splitlines() and st.splitlines()[0].endswith(header)]
        self.assertEqual(len(found), 1, header)
        return [ln for ln in found[0].splitlines()[1:] if ln.strip() and not ln.startswith("#")]

    def test_runtime_entrypoint_is_the_launcher_as_nonroot(self):
        base = self.stage(" AS runtime-base")
        self.assertIn('ENTRYPOINT ["/opt/llama/malibu-classifier-launcher"]', base)
        self.assertIn("USER 65532:65532", base)
        # runtime adds exactly the two weight layers and changes no config.
        self.assertEqual(self.stage("runtime-base AS runtime"), [
            "COPY --from=fetch /w/hf/LICENSE.txt /w/hf/USE_POLICY.md /usr/share/doc/malibu-classifier/",
            "COPY --from=weights /out/llama-guard-3-1b-q8_0.gguf /models/llama-guard-3-1b-q8_0.gguf"])

    def test_cpu_variants(self):
        build = [i for i in self.instructions if "cmake --build" in i][0]
        for v in ("x64", "haswell", "icelake", "sapphirerapids"):
            self.assertIn(f"test -f /out/opt/llama/libggml-cpu-{v}.so", build)

    def test_token_download_runs_with_the_standard_library_only(self):
        fetch = self.stage(" AS fetch")
        self.assertTrue(any(ln.startswith("RUN --mount=type=secret,id=hf_token") for ln in fetch))
        self.assertIn("python3 -I -S /w/fetch_weights.py", "\n".join(fetch))
        self.assertFalse(any("pip" in ln or "requirements" in ln for ln in fetch))

    def test_converted_model_is_checked_against_the_committed_digest(self):
        line = (DIR / "gguf.sha256").read_text()
        self.assertRegex(line, r"^[0-9a-f]{64}  llama-guard-3-1b-q8_0\.gguf\n$")
        self.assertNotEqual(line[:64], "0" * 64)
        convert = [i for i in self.instructions if "convert_hf_to_gguf.py /w/hf" in i]
        self.assertEqual(len(convert), 1)
        self.assertIn("sha256sum -c /w/gguf.sha256", convert[0])

    def test_llama_cpp_config_files_are_never_read(self):
        patch = [i for i in self.instructions if "common_params_apply_system_config" in i]
        self.assertEqual(len(patch), 1)
        self.assertIn("sed -i", patch[0])
        self.assertIn("grep -c 'common_params_apply_system_config(' \"$f\")\" = 1", patch[0])

    def test_libraries_are_closed_and_static_cxx(self):
        build = [i for i in self.instructions if "cmake --build" in i][0]
        for flag in ("-DCMAKE_MODULE_LINKER_FLAGS=", "-DCMAKE_SHARED_LINKER_FLAGS=", "-DCMAKE_EXE_LINKER_FLAGS=",
                     "-DCMAKE_PLATFORM_NO_VERSIONED_SONAME=ON", "readelf -d"):
            self.assertIn(flag, build)
        self.assertNotIn("libstdc++.so.6)", build)

    def test_runtime_has_no_test_binary(self):
        stages = re.split(r"^FROM ", self.text, flags=re.M)
        runtime = [st for st in stages if st.startswith("runtime-base AS runtime\n")]
        self.assertEqual(len(runtime), 1)
        self.assertNotIn("backend-check", runtime[0])
        base = [st for st in stages if " AS runtime-base" in st.splitlines()[0]][0]
        self.assertNotIn("/out/check", base)

    def test_buildkit_pin_matches_deploy_tee(self):
        pin = lambda p: [ln for ln in p.read_text().splitlines() if ln and not ln.startswith("#")]
        self.assertEqual(pin(DIR / "buildkit-image.txt"), pin(ROOT / "deploy" / "tee" / "buildkit-image.txt"))

    def test_requirements_are_hash_pinned(self):
        lines = (DIR / "requirements-convert.txt").read_text().splitlines()
        reqs = [ln for ln in lines if re.match(r"^[A-Za-z0-9]", ln)]
        self.assertGreater(len(reqs), 10)
        for ln in reqs:
            self.assertRegex(ln, r"^[A-Za-z0-9._-]+==[^\s;]+", ln)
        text = "\n".join(lines)
        self.assertEqual(len(re.findall(r"^[A-Za-z0-9]", text, re.M)), len(reqs))
        for block in re.split(r"\n(?=[A-Za-z0-9])", text)[1:]:
            self.assertIn("--hash=sha256:", block)



def ustar(name, kind=b"0", mode=0o644, size=0, uid=0, magic=b"ustar\x0000", size_field=None, prefix=b""):
    h = bytearray(512)
    h[0:len(name)] = name.encode()
    h[100:108] = b"%07o\0" % mode
    h[108:116] = b"%07o\0" % uid
    h[116:124] = b"%07o\0" % 0
    h[124:136] = size_field if size_field is not None else b"%011o\0" % size
    h[136:148] = b"%011o\0" % 315532800
    h[156:157] = kind
    h[257:265] = magic
    h[345:345 + len(prefix)] = prefix
    h[148:156] = b" " * 8
    h[148:156] = b"%06o\0 " % sum(h)
    return bytes(h)


def body(n):
    return b"x" * n + b"\0" * (-n % 512)


GOOD = [("usr/", b"5", 0o40755, 0), ("usr/share/", b"5", 0o40755, 0), ("usr/share/doc/", b"5", 0o40755, 0),
        ("usr/share/doc/malibu-classifier/", b"5", 0o40755, 0),
        ("usr/share/doc/malibu-classifier/LICENSE.txt", b"0", 0o100644, 10),
        ("usr/share/doc/malibu-classifier/USE_POLICY.md", b"0", 0o100644, 600),
        ("models/", b"5", 0o40755, 0), ("models/llama-guard-3-1b-q8_0.gguf", b"0", 0o100644, 1500)]


class CheckLayersTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        spec = importlib.util.spec_from_file_location("check_layers", DIR / "check_layers.py")
        cls.m = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.m)

    def run_check(self, data):
        return self.m.check_layer(io.BytesIO(data))

    def layer(self, entries=GOOD, tail=b""):
        out = b"".join(ustar(n, k, m, sz) + body(sz) for n, k, m, sz in entries)
        return out + b"\0" * 1024 + tail

    def test_good_layer_lists_every_member(self):
        got = self.run_check(self.layer())
        self.assertEqual([g[4] for g in got], [n.rstrip("/") for n, *_ in GOOD])
        self.assertEqual({g[0] for g in got}, {0o755, 0o644})

    def test_refusals(self):
        lic = "usr/share/doc/malibu-classifier/LICENSE.txt"
        cases = {
            "extra file": GOOD + [("opt/llama/llama-server", b"0", 0o100755, 4)],
            "hardlink": GOOD + [(lic, b"1", 0o100644, 0)],
            "symlink": GOOD + [("models", b"2", 0o120777, 0)],
            "whiteout": GOOD + [("usr/share/doc/malibu-classifier/.wh..wh..opq", b"0", 0o100644, 0)],
            "pax header": [("PaxHeaders/x", b"x", 0o100644, 30)] + GOOD,
            "gnu long name": [("models/x", b"L", 0o100644, 30)] + GOOD,
            "file name ending in /": [("models/llama-guard-3-1b-q8_0.gguf/", b"0", 0o100644, 0)],
            "writable model": GOOD[:-1] + [("models/llama-guard-3-1b-q8_0.gguf", b"0", 0o100666, 4)],
            "world-writable dir": [("usr/", b"5", 0o40777, 0)] + GOOD[1:],
            "absolute name": [("/usr/", b"5", 0o40755, 0)],
            "dot-slash name": [("./usr/", b"5", 0o40755, 0)],
        }
        reasons = {"pax header": "type b'x'", "gnu long name": "type b'L'", "hardlink": "type b'1'",
                   "symlink": "type b'2'", "whiteout": "whiteout", "writable model": "unexpected file",
                   "world-writable dir": "unexpected directory", "extra file": "unexpected file",
                   "absolute name": "bad member name", "dot-slash name": "unexpected directory",
                   "file name ending in /": "ending in /"}
        for what, entries in cases.items():
            with self.subTest(what), self.assertRaisesRegex(self.m.Bad, re.escape(reasons[what])):
                self.run_check(self.layer(entries))

    def test_data_after_end_marker_is_refused(self):
        with self.assertRaises(self.m.Bad):
            self.run_check(self.layer(tail=ustar("opt/llama/x", size=0)))

    def test_size_field_starting_with_nul_is_refused(self):
        # Python's tarfile reads this size as 0, Go's archive/tar as 512.
        h = ustar("usr/share/doc/malibu-classifier/LICENSE.txt", size_field=b"\x0000000001000")
        with self.assertRaises(self.m.Bad):
            self.run_check(h + body(512) + b"\0" * 1024)

    def test_owner_prefix_and_gnu_magic_are_refused(self):
        for h in (ustar("models/", b"5", 0o40755, uid=65532), ustar("models/", b"5", 0o40755, magic=b"ustar  \0"),
                  ustar("llama-guard-3-1b-q8_0.gguf", prefix=b"models")):
            with self.subTest(h[:20]), self.assertRaises(self.m.Bad):
                self.run_check(h + b"\0" * 1024)

    def test_bad_checksum_is_refused(self):
        h = bytearray(ustar("models/", b"5", 0o40755))
        h[100:108] = b"0000777\0"
        with self.assertRaises(self.m.Bad):
            self.run_check(bytes(h) + b"\0" * 1024)

if __name__ == "__main__":
    unittest.main()
