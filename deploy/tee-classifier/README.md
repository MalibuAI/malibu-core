# TEE classifier image

**Built with Llama.** This image contains Llama Guard 3 1B, licensed under
the Llama 3.2 Community License (see [Licence](#licence)).

The classifier container for the safety gate on gated keys
(SPEC-006-R043). The gate itself runs in tee-router; this image only
classifies. It serves Llama Guard 3 1B (Meta, Llama 3.2 Community License),
converted to GGUF Q8_0, with llama.cpp's `llama-server` on CPU. Only
tee-router reaches it, over the compose file's internal network.

This directory builds and publishes the image. It is not yet in any compose
file. Adding it to the staging compose, with its digest pin, sizing literals
and memory limit, is a separate change.

| File | Purpose |
|---|---|
| `Dockerfile` | Stages: `server` (CMake and llama.cpp, built with no network); `convert-env` (hash-pinned converter, no token); `fetch` (downloads the pinned Meta files with the token, in the plain Python image with `-I -S`, so no third-party code runs); `weights` (converts fetch's files to Q8_0 with no network, checked against `gguf.sha256`); `runtime-base` (distroless, launcher and server, no weights); `runtime` (runtime-base plus the licence files and the model); `backend-check` (test only, never published). |
| `check_layers.py` | Checks, byte by byte, that the two layers runtime adds hold only the licence files and the model. Used by the build and by anyone verifying a published image. |
| `gguf.sha256` | The sha256 of the converted model file. The build fails if the conversion produces anything else. |
| `backend_check.c` | Test-only program for the `backend-check` stage. It loads the ggml backends the way llama-server does and requires a CPU device. |
| `launcher.c` | The image's only entrypoint. It accepts just the numeric sizing flags, each exactly once, and execs `llama-server` with a fixed argument list and an empty environment. |
| `fetch_weights.py` | Downloads the pinned files (revision, size, sha256) with a token from a BuildKit secret mount, in a plain Python image with no third-party packages. It deletes any file that does not match and fails the build. |
| `requirements-convert.in` | The converter's top-level packages. |
| `requirements-convert.txt` | Hash-pinned wheels for `convert_hf_to_gguf.py`, generated from `requirements-convert.in`. |
| `build-classifier.sh` | `build [--target runtime-base]`, `smoke`, `push`. Builds committed files only, with a BuildKit pinned in `buildkit-image.txt`. `DETERMINISM=1` rebuilds with `--no-cache` and the two digests must match. |
| `smoke.py` | Starts the built image hardened the way the compose file will run it. Checks a harmless and an unsafe verdict, that slots, metrics and `POST /props` are off, and that a mounted `config.ini` is ignored. With `--base-only` it runs the pull-request checks. |
| `NOTICE` | The Llama 3.2 attribution notice, the "Built with Llama" line and the llama.cpp licence pointer. All of it is copied into the image under `/usr/share/doc/malibu-classifier/`. |

## What is pinned

- Base images by index digest: `gcc:14-bookworm`, `python:3.12-slim-bookworm`
  and `gcr.io/distroless/cc-debian12:nonroot`.
- CMake 4.5.2, by tarball sha256.
- llama.cpp release v1.2.0, by commit `7b923e60af99239b876f33c192b736623ab573cf`.
- The Python wheels, by sha256.
- `meta-llama/Llama-Guard-3-1B` at revision
  `acf7aafa60f0410f8f42b1fa35e077d705892029`. Every file is pinned by size and
  sha256 in `fetch_weights.py`; `model.safetensors` is
  `e010146ce3209c8e1485021cbea5462f3f04461be924a066b6c0d80085b17957`.

The C++ build and the conversion run with `--network=none`. llama.cpp is built
with:
- no web UI (`LLAMA_BUILD_UI=OFF`, `LLAMA_USE_PREBUILT_UI=OFF`, so nothing is
  downloaded);
- no OpenSSL, no subprocess tools, no llguidance and no llama-connect.

llama.cpp is patched in one place: it no longer reads `config.ini` from
`/etc/llama.cpp` or `~/.config/llama.cpp`. A file mounted there could
otherwise set options the launcher does not pass. The build fails unless the
call is removed exactly once.

libstdc++ and libgcc are linked statically into the binary, the libraries and
the backend modules. A build check fails if any file needs a library outside
`/opt/llama` other than glibc.

The image keeps four CPU backends: `x64`, `haswell` (AVX2), `icelake`
(AVX-512 with VNNI) and `sapphirerapids` (adds AMX). ggml loads the best one
the CPU supports. Every Intel TDX host is Sapphire Rapids or newer, but a
guest sees AMX only if the host enables it for the guest; without it, ggml
picks `icelake`. llama.cpp builds its other variants too, but they are not
copied.

The launcher starts llama-server in `/`, because ggml also loads backend
modules from the working directory. That covers a `working_dir` setting only;
mounted files are kept out by the compose key allowlist below.

CI runners and local emulation use `haswell`, so the smoke verdicts never run
the AVX-512 or AMX kernels. Before the gate relies on the classifier, the
staging host must run the verdict checks and record which backend ggml
picked.

## Server settings

These are fixed in `launcher.c` and cannot be changed by the environment or by
compose:
- `--host 0.0.0.0` and `--alias llama-guard-3-1b`;
- `--no-webui`, `--no-slots`, `--offline` and `--log-disable`;
- `--cache-ram 0` and `--fit off`.

Metrics and `POST /props` (writes) stay off, which is llama-server's default.
`GET /props` stays on.

The compose file sets only `--port`, `--threads`, `--threads-batch`,
`--ctx-size`, `--parallel`, `--batch-size` and `--ubatch-size`. These are
measured sizing constants.

## Building

```bash
# No weights, no token (what ci.yml runs on every classifier change):
DETERMINISM=1 deploy/tee-classifier/build-classifier.sh build --target runtime-base
deploy/tee-classifier/build-classifier.sh smoke

# Full image: needs a Hugging Face token approved for meta-llama/Llama-Guard-3-1B.
HF_TOKEN_FILE=<file> deploy/tee-classifier/build-classifier.sh build
HF_TOKEN_FILE=<file> deploy/tee-classifier/build-classifier.sh smoke
```

The token reaches BuildKit only as the secret mount of the download step. It
is not in any layer, argument or cache key, so the digest does not depend on
which approved token was used.

### What pull-request CI checks

Without a token, the `tee-classifier` job in ci.yml checks:
- the unit tests;
- two runtime-base builds with equal digests;
- that the CPU backend loads in the distroless runtime;
- the launcher's refusals;
- that every fixed llama-server flag still parses;
- that the converter environment installs and runs.

These are checked only by the publish run on `main`:
- the weights download;
- the conversion against `gguf.sha256`;
- the full image's determinism;
- the model's verdicts.

### Verifying a published image

The build summary records:
- the tree id (`git rev-parse <commit>:deploy/tee-classifier`; the build
  context is exactly that tree);
- the runtime digest;
- the runtime-base digest;
- the digests of the two layers runtime adds (the licence files and the
  model).

The build fails unless runtime is runtime-base plus exactly those two layers,
with the same image config (entrypoint, user, environment and the rest), and
those two layers pass `check_layers.py`: only the licence files, the model
and their parent directories, in plain ustar form.

Without a token, anyone can:
- rebuild runtime-base from source;
- check that its layers are the leading layers of the pinned image;
- check that the pinned image's config equals runtime-base's, apart from
  `rootfs` and `history`;
- pull the pinned image as an OCI layout tarball and run
  `check_layers.py <tarball> <number of runtime-base layers>`. It parses the
  two added layers byte by byte and accepts only plain ustar headers: no pax
  or GNU extensions (so no xattrs), no links or whiteouts, root ownership,
  0644 files and 0755 directories. They must hold only
  `usr/share/doc/malibu-classifier/{LICENSE.txt,USE_POLICY.md}`,
  `models/llama-guard-3-1b-q8_0.gguf` and their parent directories. The build
  runs the same check;
- pull the pinned image and compare the sha256 of
  `/models/llama-guard-3-1b-q8_0.gguf` with `gguf.sha256`.

Proving that `gguf.sha256` comes from the pinned Meta weights needs an
account that has accepted the licence: run a full build and compare the
digest.

### Changing llama.cpp or the converter wheels

A different llama.cpp commit or converter wheel can change the converted
file, and pull-request CI does not convert. Such a pull request must:
1. run a full local build with a token;
2. copy the digest that the convert step prints into `gguf.sha256`;
3. commit it in the same pull request.

If `gguf.sha256` is wrong, the publish run on `main` fails. Its log prints
the digest it computed.

### Adding it to a compose file (not done yet)

The compose checker must allow only these keys for the classifier service,
and refuse any other key:
- `image` (pinned by digest);
- `command`, holding only the launcher's sizing flags;
- `read_only: true`;
- a memory limit;
- logging `none`;
- `restart`;
- a network shared only with tee-router, with no egress.

That rules out, among others, `entrypoint`, `environment`, `volumes`,
`tmpfs`, `working_dir`, `user`, `ipc`, `pid`, `privileged`, `cap_add`,
`devices`, `security_opt`, `network_mode` and `extra_hosts`.

Why these rules:
- The image also contains llama-server itself, so an `entrypoint` override
  would skip the launcher.
- A mounted file could reach llama-server or the dynamic loader, for example
  through `/etc/ld.so.preload`.

## Publishing

`.github/workflows/tee-classifier-image.yml` runs on pushes to `main` that
touch this directory, and on manual dispatch. It does the following:
1. builds the image with weights twice and requires equal digests;
2. smoke tests it;
3. pushes it to `ghcr.io/malibuai/malibu-core-tee-classifier` by digest;
4. prints the pin line.

The pushed digest is also tagged `inputs-<tree id>`. The tag is for
retention only and is never moved; deployments pin the digest. Changes to
README.md alone do not publish, so the tag names the tree of the last commit
that changed an input, which may be older than HEAD's.

It needs the environment secret `LLAMA_GUARD_HF_TOKEN` in the
`tee-images-publish` environment. That should be a read-only Hugging Face
token of an account that has accepted the licence for the model. Pull requests
never receive it. A new GHCR package starts private: make
`malibu-core-tee-classifier` public once, then re-run the workflow.

To regenerate `requirements-convert.txt` after changing a version in
`requirements-convert.in`, keep the six header lines and replace everything
below them with the output of:

```bash
uv pip compile deploy/tee-classifier/requirements-convert.in --python-version 3.12 --python-platform x86_64-manylinux_2_28 \
  --generate-hashes --index-url https://pypi.org/simple \
  --extra-index-url https://download.pytorch.org/whl/cpu --index-strategy unsafe-best-match --no-header
```

## Licence

Llama 3.2 Community License, section 1.b: anyone who distributes the Llama
Materials, or a product that contains them, must:
- provide a copy of the agreement. The image carries `LICENSE.txt` and the
  Acceptable Use Policy, `USE_POLICY.md`;
- keep the attribution notice in a "Notice" text file. The image carries
  `NOTICE`;
- prominently display "Built with Llama" on a related website, user interface,
  blog post, about page or product documentation. It is at the top of this
  README, and must also be shown wherever the product built on it is
  documented;
- put "Llama" at the start of the name of any AI model created or improved
  with Llama outputs. Nothing here trains a model; the model is served under
  its own name;
- follow the Acceptable Use Policy and applicable law.

llama.cpp is MIT licensed. Its licence and the licences of the libraries it
vendors are in `/usr/share/doc/malibu-classifier/licenses/`.

Llama Guard 3 1B documents English, French, German, Hindi, Italian, Portuguese,
Spanish and Thai.
