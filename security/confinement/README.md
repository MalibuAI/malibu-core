# Malibu Confined ZDR OS Confinement Profiles (`#13`)

This directory holds the canonical Linux `seccomp-BPF` and Docker Compose confinement profiles for **Confined ZDR (Tier 1)**:

- **`gateway-tee.seccomp.json`**: Minimal syscall allowlist (`defaultAction: SCMP_ACT_ERRNO`) for `macprovider-gateway` and `tee-router`. Blocks `ptrace`, `process_vm_readv`/`process_vm_writev`, `mount`, `kexec_load`, `bpf`, `keyctl`, `unshare`, `setns`, and filesystem creation/deletion syscalls (`creat`, `unlink`, `unlinkat`, `rename`, `renameat2`, `mkdir`, `symlink`). Thread creation only: `clone` is allowed only when none of the namespace flags `CLONE_NEWNS|NEWUTS|NEWIPC|NEWUSER|NEWPID|NEWNET|NEWCGROUP` is set (`SCMP_CMP_MASKED_EQ`, mask `0x7E020000` = 2114060288, value 0, as in Docker's default profile; Go threads use `CLONE_VM|FS|FILES|SIGHAND|SYSVSEM|THREAD`), and `clone3` returns `ENOSYS` (38) because seccomp cannot inspect its flag struct, so callers fall back to `clone`. `scripts/tests/test_check_tee_compose.py` (`SeccompProfileTest`) pins these rules. **Where it is applied:** `macprovider-gateway` and `tee-router` in the overlay; in the TEE staging deployment only `tee-router` (`deploy/tee/`, installed by `pre-launch.sh`). It is **not** applied to the gateway in `deploy/tee/`: the profile lacks `pwrite64`, `fsync`, `fdatasync`, `ftruncate`, `mkdirat`, `unlinkat` and `renameat`, which SQLite and the settlement journal need, so the staging gateway runs under Docker's default profile (deploy/tee/README.md, "Hardening").
- **`llama-server.seccomp.json`**: Minimal syscall allowlist (`defaultAction: SCMP_ACT_ERRNO`) for unmodified `llama-server` inference workers (includes `mremap` and `sched_setaffinity` for CUDA/ggml inference while blocking all persistent filesystem mutation, `ptrace`, and privilege escalation syscalls).
- **`malibu-core-tee.compose.confinement.yaml`**: Compose overlay enforcing `read_only: true` rootfs, `cap_drop: [ALL]`, `no-new-privileges:true`, `noexec,nosuid,nodev` `tmpfs`, `seccomp`, and `logging: driver: none` on ZDR inference containers.

## Binding to Intel TDX `report_data`

Compute the 64-hex SHA-256 of the active seccomp profile and pass it to `tee-router`:

```bash
sha256sum security/confinement/gateway-tee.seccomp.json
# pass to: tee-router --confinement-profile-hash <64-hex-sha256>
```

`tee-router` commits `SHA256(ohttp-keys) || confinement_profile_hash` into the 64-byte Intel TDX `report_data` exposed at `GET /v1/ehbp/attestation`.

## Zero-exception `zdr_ramonly` enclave build

`gateway/scripts/build-tee-router.sh` is the single owner of the enclave `tee-router`
build. `build-linux.sh` and CI (`tee-router-zdr`, required by `ci-required`) call it:

```bash
cd gateway && bash scripts/build-tee-router.sh
# dist/tee-router-linux-amd64                                  static zdr_ramonly binary
# dist/tee-router-linux-amd64.binary-zdr-proof.json            malibu.binary-zdr-proof.v1
# dist/tee-router-linux-amd64.confinement-manifest.json        malibu.confinement-manifest.v1
```

With `-tags zdr_ramonly`, `--key-file` / `ehbp.FromFile` is compiled out, so no code
path persists HPKE keys. Setting `--key-file` or `TEE_ROUTER_KEY_FILE` on this build
fails at startup. The script builds into a staging directory and runs
`verify_binary_zdr.py --require-static` with **no `--allow-symbol` exceptions**. Only
a passing binary is moved into `dist/`, so the shipped bytes are exactly the bytes the
gate inspected. Then `gen_confinement_manifest.py` attaches the proof and records
`-tags=zdr_ramonly` in `reproducible_build_flags`.

The manifest generator rejects a proof when any of these hold:
- it records exceptions or violations
- the binary is not static
- the banned policy is narrower than the default
- it has no real symbol scan
- its `binary_name` / `binary_sha256` match no `--artifact`

Scope of the gate:
- It bans `os.WriteFile`, the other write-only filesystem entry points, SQLite, exec,
  plugin and ptrace symbols.
- It cannot ban generic `os.OpenFile`, because `os.Open` needs it. A source-level
  heuristic in `scripts/golden/lint_guards.py` (Confined ZDR No-Write Guard) flags literal
  write-flag opens and raw open syscalls in `ehbp/` and `gateway/cmd/tee-router/`. It does
  not trace flags held in variables, aliased imports or numeric syscalls.
- It is a symbol-level heuristic, not a machine-code proof. Runtime confinement (seccomp,
  read-only rootfs) remains the enforcement layer.

To pin the deployed proof, pass the proof's SHA-256 to `tee-router
--binary-zdr-proof-sha256` (`TEE_ROUTER_BINARY_ZDR_PROOF_SHA256`). It is then exposed at
`GET /v1/ehbp/attestation`, and clients can check it with `macprovider-verify tee
--expected-binary-proof`.
