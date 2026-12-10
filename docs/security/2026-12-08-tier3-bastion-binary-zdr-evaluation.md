# Confined ZDR Tier 3 Evaluation — Binary-Level ZDR Verification (`Bastion` / `provable-zdr`)

- **Date:** 2026-12-08
- **Issue:** `MalibuAI/malibu-core#15`
- **Status:** Prototype static ELF/symbol CI gate & manifest schema implemented; full machine-code formal verification tracked upstream.

---

## 1. Toolchain Maturity Assessment (`Bastion` / `provable-zdr`)

Daniel Kang's Lab (UIUC) and Intrinsic Technologies demonstrated **Bastion (`provable-zdr`)** proving mathematically over a compiled Linux ELF executable (`llama2.c` / Llama-2-7B) that the binary cannot create, modify, or delete files and can write output only to its designated private pipe.

| Target Malibu Binary | Binary Format & Linking | `Bastion` Feasibility Today | Build / Verification Overhead | Recommended Strategy |
| :--- | :--- | :--- | :--- | :--- |
| **`tee-router` (`gateway/cmd/tee-router`)** | Static Linux ELF64 (`CGO_ENABLED=0`, ~10 MiB unstripped `zdr_ramonly` build; symbols kept for the gate) | **High (best first target)** — zero C/C++ FFI, zero SQLite, pure Go stdlib + `ehbp` | Low for static symbol/ELF gate (<1 s in CI); moderate for full binary lifting | Run `scripts/release/verify_binary_zdr.py --require-static` in release CI now; nominate as a production target for upstream `provable-zdr`. |
| **`llama-server` (`malibu-node` GPU-TEE)** | Dynamic Linux ELF64 + C++/CUDA (`libcuda.so`, `libcudart`) | **Low today** — C++ templates + dynamic closed-source NVIDIA CUDA driver calls exceed `llama2.c`-scale verifiers | High | Enforce Tier 1 OS confinement (`seccomp-bpf` + `read_only` rootfs + `internal: true` network + `dm-verity` weights `#18`) until upstream handles C++/CUDA or pipe-only workers. |
| **`malibu-engine` (Apple Silicon MLX)** | Dynamic macOS Mach-O + Swift/Metal/IOKit/Foundation | **Not feasible for closed-binary proofs** — dynamically linked against closed-source Apple frameworks and dyld shared cache | N/A | Enforce macOS Seatbelt (`sandbox-exec` + `(vnode-type SOCKET)` from `malibu-apple#2732`) and static Mach-O symbol/entitlement checks. |

---

## 2. Prototype CI Gate & Release Manifest Integration

To bridge Tier 2 (formal state-machine proofs + reproducible builds) to Tier 3 (binary-level ZDR proofs), this repository now ships:

1. **`scripts/release/verify_binary_zdr.py`:**
   - Verifies static ELF64 linkage (`CGO_ENABLED=0`, no `PT_INTERP`).
   - Audits linked symbols (`go tool nm` / `nm`) against a banned list covering SQLite (`database/sql`, `modernc.org/sqlite`), shell execution (`os/exec.Command`), dynamic plugins (`plugin.Open`), `ptrace`, and file-creation APIs (`os.WriteFile`, `os.Mkdir*`, `os.CreateTemp`).
   - Emits a deterministic `malibu.binary-zdr-proof.v1` JSON artifact.
2. **`scripts/release/gen_confinement_manifest.py`:**
   - Accepts `--binary-zdr-proof` (`malibu.binary-zdr-proof.v1`) and `--weight-manifest` (`malibu.model-weight-manifest.v1`, `#18`) and embeds their digests into `malibu.confinement-manifest.v1` for Ed25519 release signing.
3. **End-to-End Verification (`#18` / `#15`):**
   - `tee-router` exposes optional `model_weight_root_hash` and `binary_zdr_proof_sha256` on `GET /v1/ehbp/attestation`, and `macprovider-verify tee` verifies them in constant time via `--expected-weight-hash` and `--expected-binary-proof`.
