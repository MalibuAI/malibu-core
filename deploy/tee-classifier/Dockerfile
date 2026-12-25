# Malibu TEE classifier image: Llama Guard 3 1B (Q8_0) served by llama.cpp's
# llama-server on CPU, for the gated-key safety gate in tee-router
# (deploy/tee-classifier/README.md).
#
# Build context is the repository root. Only build-classifier.sh builds images
# that may be pinned:
#
#   deploy/tee-classifier/build-classifier.sh build --target runtime-base   # no weights, no secret
#   HF_TOKEN_FILE=<file> deploy/tee-classifier/build-classifier.sh build    # full image
#
# Everything that enters the image is pinned: base images by index digest,
# CMake by sha256, llama.cpp by commit, Python wheels by sha256 and the
# Meta weights by revision, size and sha256 (fetch_weights.py). The C++ build
# and the conversion run with no network. SOURCE_DATE_EPOCH and
# rewrite-timestamp make the digest depend on content only.
#
# linux/amd64 only: the CMake tarball, the loader allowlist and the CPU
# backends are x86-64, and build-classifier.sh always builds that platform.

# gcc:14-bookworm (multi-arch index digest; GCC 14.3.0, glibc 2.36 like the runtime)
FROM gcc:14-bookworm@sha256:5e927c284bf55a7dc796262e311a0703344f62f41f5621eb56843111b1d37e15 AS server

ARG SOURCE_DATE_EPOCH=0
# CMake 4.5.2, Kitware's release tarball (sha256 from cmake-4.5.2-SHA-256.txt).
ADD --checksum=sha256:0a00a79ae6bf9f829d9b88a9b1a770db7a5d6fc188cc18cdec698916ec9c257a \
    https://github.com/Kitware/CMake/releases/download/v4.5.2/cmake-4.5.2-linux-x86_64.tar.gz /tmp/cmake.tar.gz
RUN mkdir /opt/cmake && tar -C /opt/cmake --strip-components=1 -xzf /tmp/cmake.tar.gz && rm /tmp/cmake.tar.gz

# llama.cpp release v1.2.0, pinned by commit.
ADD --keep-git-dir=false https://github.com/ggml-org/llama.cpp.git#7b923e60af99239b876f33c192b736623ab573cf /src/llama.cpp
COPY deploy/tee-classifier/launcher.c deploy/tee-classifier/backend_check.c /src/

# Never read llama.cpp's system or user config.ini files (/etc/llama.cpp,
# ~/.config/llama.cpp): a mounted file there could set any option the launcher
# does not pass (prompt logging, chat template, metrics). The build fails if
# the call is not removed exactly once.
RUN set -eu; \
    f=/src/llama.cpp/common/arg.cpp; \
    test "$(grep -c '^    common_params_apply_system_config(params, ctx_arg\.ex);$' "$f")" = 1; \
    sed -i '/^    common_params_apply_system_config(params, ctx_arg\.ex);$/d' "$f"; \
    test "$(grep -c 'common_params_apply_system_config(' "$f")" = 1

# CPU only, no network. Backends load as modules next to the binary; the image
# keeps four of them: x64 (baseline), haswell (AVX2; CI runners and local
# emulation), icelake (AVX-512 with VNNI, for a TDX guest whose AMX is not
# enabled) and sapphirerapids (AVX-512, VNNI, BF16, AMX: every Intel TDX host
# is Sapphire Rapids or newer). ggml picks the best one the CPU supports. No
# web UI (neither built nor downloaded), no OpenSSL, no subprocess tools, no
# llguidance. libstdc++ and libgcc are linked statically into the binary, the
# libraries and the backend modules (CMake links modules with the MODULE
# flags), and sonames are unversioned so each file is copied under the name
# the loader asks for. The closing check fails the build if any file needs a
# library outside /opt/llama other than glibc's.
RUN --network=none set -eux; \
    cd /src/llama.cpp; \
    flags="-ffile-prefix-map=/src/llama.cpp=. -fno-ident"; \
    link="-static-libgcc -static-libstdc++ -Wl,--build-id=none"; \
    /opt/cmake/bin/cmake -S . -B build -G "Unix Makefiles" \
      -DCMAKE_BUILD_TYPE=Release \
      -DCMAKE_C_FLAGS="$flags" -DCMAKE_CXX_FLAGS="$flags" \
      -DCMAKE_EXE_LINKER_FLAGS="$link" -DCMAKE_SHARED_LINKER_FLAGS="$link" -DCMAKE_MODULE_LINKER_FLAGS="$link" \
      -DCMAKE_PLATFORM_NO_VERSIONED_SONAME=ON \
      -DCMAKE_SKIP_BUILD_RPATH=OFF -DCMAKE_BUILD_RPATH_USE_ORIGIN=ON -DCMAKE_BUILD_RPATH='$ORIGIN' \
      -DBUILD_SHARED_LIBS=ON -DGGML_BACKEND_DL=ON -DGGML_CPU_ALL_VARIANTS=ON -DGGML_NATIVE=OFF \
      -DGGML_OPENMP=OFF -DGGML_CCACHE=OFF -DGGML_CUDA=OFF -DGGML_VULKAN=OFF -DGGML_METAL=OFF \
      -DLLAMA_BUILD_TESTS=OFF -DLLAMA_BUILD_EXAMPLES=OFF -DLLAMA_BUILD_APP=OFF \
      -DLLAMA_BUILD_TOOLS=ON -DLLAMA_BUILD_SERVER=ON \
      -DLLAMA_BUILD_UI=OFF -DLLAMA_USE_PREBUILT_UI=OFF -DLLAMA_CONNECT=OFF \
      -DLLAMA_OPENSSL=OFF -DLLAMA_SUBPROCESS=OFF -DLLAMA_LLGUIDANCE=OFF; \
    /opt/cmake/bin/cmake --build build -j"$(nproc)" --target llama-server; \
    mkdir -p /out/opt/llama /out/check; \
    cp build/bin/llama-server /out/opt/llama/; \
    for f in build/bin/lib*.so; do \
      case "$(basename "$f")" in \
        libggml-cpu-x64.so|libggml-cpu-haswell.so|libggml-cpu-icelake.so|libggml-cpu-sapphirerapids.so) cp "$f" /out/opt/llama/ ;; \
        libggml-cpu-*.so) ;; \
        *) cp "$f" /out/opt/llama/ ;; \
      esac; \
    done; \
    test -f /out/opt/llama/libggml-cpu-x64.so; \
    test -f /out/opt/llama/libggml-cpu-haswell.so; \
    test -f /out/opt/llama/libggml-cpu-icelake.so; \
    test -f /out/opt/llama/libggml-cpu-sapphirerapids.so; \
    gcc -O2 -Wall -Wextra -Werror -static -fno-ident -Wl,--build-id=none \
      -o /out/opt/llama/malibu-classifier-launcher /src/launcher.c; \
    gcc -O2 -Wall -Wextra -Werror -fno-ident -Wl,--build-id=none -Iggml/include \
      -o /out/check/backend-check /src/backend_check.c -L/out/opt/llama -lggml -lggml-base -Wl,-rpath,'$ORIGIN'; \
    strip --strip-unneeded /out/opt/llama/* /out/check/backend-check; \
    for f in /out/opt/llama/* /out/check/backend-check; do \
      for lib in $(readelf -d "$f" | sed -n 's/.*(NEEDED).*\[\(.*\)\]/\1/p'); do \
        case "$lib" in \
          libc.so.6|libm.so.6|libpthread.so.0|libdl.so.2|librt.so.1|ld-linux-x86-64.so.2) ;; \
          *) test -f "/out/opt/llama/$lib" || { echo "$f needs $lib, not in /opt/llama"; exit 1; } ;; \
        esac; \
      done; \
    done; \
    ls -l /out/opt/llama; \
    mkdir -p /out/licenses; \
    cp LICENSE /out/licenses/llama.cpp.LICENSE; \
    cp licenses/* /out/licenses/; \
    for f in $(find vendor -name 'LICENSE*' | LC_ALL=C sort); do \
      cp "$f" "/out/licenses/$(echo "${f#vendor/}" | tr / _)"; \
    done; \
    ls /out/licenses

# python:3.12-slim-bookworm (multi-arch index digest; Python 3.12.16)
FROM python:3.12-slim-bookworm@sha256:632b142d1919e68b62ff253ce73cec78dc0ea7ae7809f096f50e36311ac3d0b2 AS convert-env

ARG SOURCE_DATE_EPOCH=0
ENV PYTHONDONTWRITEBYTECODE=1 PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_NO_CACHE_DIR=1 \
    HF_HUB_OFFLINE=1 TRANSFORMERS_OFFLINE=1 HF_HUB_DISABLE_TELEMETRY=1
COPY deploy/tee-classifier/requirements-convert.txt /w/requirements-convert.txt
RUN pip install --require-hashes --only-binary=:all: --no-deps -r /w/requirements-convert.txt
COPY --from=server /src/llama.cpp/convert_hf_to_gguf.py /src/llama.cpp/
COPY --from=server /src/llama.cpp/conversion /src/llama.cpp/conversion
COPY --from=server /src/llama.cpp/gguf-py /src/llama.cpp/gguf-py
COPY deploy/tee-classifier/gguf.sha256 /w/

# The download runs in a plain Python image (standard library only, isolated
# mode), so no third-party package code runs while the token is readable.
# The token exists only in this step's secret mount: not in a layer, an
# argument or the cache key. Pull requests never build this stage.
FROM python:3.12-slim-bookworm@sha256:632b142d1919e68b62ff253ce73cec78dc0ea7ae7809f096f50e36311ac3d0b2 AS fetch

COPY deploy/tee-classifier/fetch_weights.py /w/fetch_weights.py
RUN --mount=type=secret,id=hf_token,required=true \
    python3 -I -S /w/fetch_weights.py --token-file /run/secrets/hf_token --out /w/hf

FROM convert-env AS weights

COPY --from=fetch /w/hf /w/hf
# The converted file must equal the committed digest (gguf.sha256), so a
# llama.cpp or wheel change that alters the served model cannot pass unseen.
# The computed digest is printed first, for updating gguf.sha256 (README).
RUN --network=none set -eux; \
    mkdir /out; \
    python3 /src/llama.cpp/convert_hf_to_gguf.py /w/hf --outtype q8_0 \
      --outfile /out/llama-guard-3-1b-q8_0.gguf; \
    cd /out; \
    sha256sum llama-guard-3-1b-q8_0.gguf; \
    sha256sum -c /w/gguf.sha256

# gcr.io/distroless/cc-debian12:nonroot (multi-arch index digest)
FROM gcr.io/distroless/cc-debian12:nonroot@sha256:9dac0a79194e45a7da0158a9c6da57b217585af0786db3845d1f0ec1a0dd182f AS runtime-base

COPY --from=server /out/opt/llama/ /opt/llama/
COPY deploy/tee-classifier/NOTICE /usr/share/doc/malibu-classifier/NOTICE
COPY --from=server /out/licenses/ /usr/share/doc/malibu-classifier/licenses/
USER 65532:65532
ENTRYPOINT ["/opt/llama/malibu-classifier-launcher"]

# Not part of the runtime image: proves on pull requests that the CPU
# backend modules load in the distroless runtime.
FROM runtime-base AS backend-check

COPY --from=server /out/check/backend-check /opt/llama/backend-check
ENTRYPOINT ["/opt/llama/backend-check"]

FROM runtime-base AS runtime

COPY --from=fetch /w/hf/LICENSE.txt /w/hf/USE_POLICY.md /usr/share/doc/malibu-classifier/
COPY --from=weights /out/llama-guard-3-1b-q8_0.gguf /models/llama-guard-3-1b-q8_0.gguf
