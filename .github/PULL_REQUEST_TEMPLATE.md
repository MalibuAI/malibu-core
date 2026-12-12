## Summary

<!-- What changes and why. Keep public PR descriptions free of internal hostnames, IPs, paths, secrets, supplier/margin details, and audit write-ups. -->

## Checks

- [ ] `make golden-affected` (or `make golden-check`)
- [ ] `make vet` / `make lint-coordinator` / `make fmt-check`
- [ ] Targeted unit/integration tests (`make test` via GitHub Actions CI)
- [ ] Private 4-lane audit at 0 C/H/M when touching sensitive paths (stored privately, never posted publicly)

## Post-Merge Live User-Facing Sync Check

<!-- Required for every buyer- or node-operator-facing change before declaring done or announcing. -->

- [ ] **Live endpoint / CLI verification:** After deploy, test live `https://api.malibu.tech` endpoints and run documented CLI commands verbatim.
- [ ] **Web + Docs + Console sync (`MalibuAI/malibu`):** Confirm public web (`malibu.tech`), Console (`malibu.tech/console`), and docs (`malibu.tech/docs`) match live production behavior (and `Malibu.app` where node-operator facing), verified in a live browser with 0 console/CSP errors.
