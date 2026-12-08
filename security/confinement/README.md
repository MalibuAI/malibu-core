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
