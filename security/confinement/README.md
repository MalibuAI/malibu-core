# Malibu Confined ZDR OS Confinement Profiles (`#13`)

This directory holds the canonical Linux `seccomp-BPF` and Docker Compose confinement profiles for **Confined ZDR (Tier 1)**:

- **`gateway-tee.seccomp.json`**: Minimal syscall allowlist (`defaultAction: SCMP_ACT_ERRNO`) for `macprovider-gateway` and `tee-router`. Blocks `ptrace`, `process_vm_readv`/`process_vm_writev`, `mount`, `kexec_load`, `bpf`, `keyctl`, `unshare`, `setns`, and filesystem creation/deletion syscalls (`creat`, `unlink`, `unlinkat`, `rename`, `renameat2`, `mkdir`, `symlink`).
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

The enclave `tee-router` is built with the `zdr_ramonly` tag:

```bash
cd gateway
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -buildvcs=false -tags zdr_ramonly -o dist/tee-router-linux-amd64 ./cmd/tee-router
python3 ../scripts/release/verify_binary_zdr.py \
  --binary dist/tee-router-linux-amd64 --name tee-router --require-static \
  --out dist/tee-router.binary-zdr-proof.json
```

With the tag set, `--key-file` / `ehbp.FromFile` is compiled out, so `os.WriteFile`
is never linked and HPKE keys exist only in RAM. Setting `--key-file` or
`TEE_ROUTER_KEY_FILE` on this build fails at startup. CI (`tee-router-zdr`, required
by `ci-required`) builds this binary, runs the binary ZDR gate with **no
`--allow-symbol` exceptions**, and attaches the resulting `malibu.binary-zdr-proof.v1`
to the `malibu.confinement-manifest.v1`. `gen_confinement_manifest.py` refuses any
proof with exceptions, a non-static binary, or a `binary_sha256` that matches no
manifest artifact.
