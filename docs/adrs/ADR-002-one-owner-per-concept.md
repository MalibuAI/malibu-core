# ADR-002: One Owner Per Concept

- **Status:** Accepted
- **Scope:** Shared security, validation, and protocol primitives across Go services

## Law

Every shared concept has **one canonical owner** inside its module:

| Concept | Module | Canonical Owner |
|---|---|---|
| Gateway Bearer parsing | `gateway` | `router.extractBearerToken` (`internal/router/auth_helpers.go`) |
| Gateway CORS middleware | `gateway` | `(*Server).withCORSMethods` (`internal/router/cors.go`) |
| Gateway GitHub OAuth URL | `gateway` | `auth.GitHubProvider.AuthURL` (`internal/auth/oauth.go`) |
| Coordinator Bearer parsing | `coordinator` | `auth.ExtractBearerToken` (`internal/auth/tokens.go`) |
| Coordinator 64-hex token shape | `coordinator` | `auth.IsProviderTokenShape` (`internal/auth/tokens.go`) |
| Coordinator Provider ID grammar | `coordinator` | `providerid.Validate` (`internal/providerid/providerid.go`) |
| Coordinator EIP-55 address | `coordinator` | `payout.CanonicalizeEIP55` (`internal/payout/eip55.go`) |

Never copy-paste a private helper (`bearerToken`, `bearerFromHeader`,
`bearerFromRequest`, `bearerFromAuthorization`, `isLowerHexToken`,
`shardGroupProviderIDPattern`) into another package. Import and call the
canonical owner.

## Enforcement

- `scripts/golden/lint_guards.py` scans Go sources for banned duplicate helper
  declarations and fails with the exact canonical owner to use instead.
- `coordinator/.golangci.yml` enforces import boundaries (`depguard`)
  and bans fatal exits (`forbidigo`).
- **Fix on failure:** Replace the duplicate helper with the canonical owner
  named in the error output and delete the local copy.
