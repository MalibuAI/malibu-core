# DCAP test vectors

Binary fixtures (quotes and DER certificates) are stored as `<name>.hex`:
lowercase hex, 64 characters per line, so the whole directory is reviewable
text. The tests decode them on load.

## Real Intel quotes

| File | Upstream file | SHA-256 of the decoded bytes |
|---|---|---|
| `tdx_v4_quote.dat.hex` | `tdx_prod_quote_SPR_E4.dat` (TDX v4 quote from a production Intel platform) | `6dde5548bec99147fef832643301f113df99931547be26df8ac376c4eaa5b5a7` |
| `tdx_v5_quote.dat.hex` | `quote_sample_v5.dat` (TDX v5 sample quote) | `cf77a6e91e48291d5d338c5f3b5d0674225a4d13e7d83ff5e537a4914bf22e1d` |

Both files hold, hex-encoded, the exact bytes of the upstream files in `testing/testdata` in
[google/go-tdx-guest](https://github.com/google/go-tdx-guest) at commit
`e38a164ba10ea0d4f8ec5411e121fca73c8c47e7`. They are licensed under the Apache
License 2.0; the license text is in `LICENSE-APACHE-2.0`. The Intel
certificates inside the quotes are included as Intel published them.

Each quote carries its own PCK certificate chain, which ends at the Intel SGX
Root CA pinned in `../../intel_sgx_root_ca.pem`.

The upstream v4 file ends with a 39-byte non-zero test marker after the quote's
signature data. Verifiers reject the file as shipped (unsigned trailing data);
the tests trim it to its signed length before checking that it verifies. See
`trim_to_signed` in `vectors.json`.

## Generated quotes (not committed)

Files named `synthetic/…` and `adversarial/…` in `vectors.json` are not stored
here. Every test run generates them, freshly signed, from two test-support
packages that only tests import:

- `../../internal/dcapgen/synthetic` builds fully signed TDX v4 quotes under a
  throwaway test CA (`synthetic/test_root.der.hex`, subject names imitating
  Intel's, organization "Synthetic Test CA (not Intel)"). They exercise
  verifier policy that real quotes cannot: Intel TD Quoting Enclave identity,
  debug TDs, SEAM attributes, and the exact PCK chain shape. Their report_data
  is `SHA256("malibu dcap synthetic ohttp-keys") || 0^32`, so bundle-level
  tests can bind them to known key bytes.
- `../../internal/dcapgen/adversarial` builds certificates by hand under a
  second throwaway root (`adversarial/root.der.hex`) to cover DER, X.509 and
  PEM edge cases that a general-purpose certificate library would build or
  accept differently: non-minimal encodings, versions, critical extensions,
  name and time formats, compressed keys, trailing data, and PEM framing.

Keys and signatures differ on every run; the outcome and error code that
`vectors.json` pins for each vector do not. Both test CAs are trusted only
through test-only entry points; production verifiers trust only the pinned
Intel root, so every generated quote fails against it.

## Shared manifest

`vectors.json` lists every vector with its root, an optional single-byte
`flip`, and the expected outcome and stable error code. The Go tests
(`dcap_test.go:TestDCAPSharedVectors`) and the JavaScript tests in
MalibuAI/malibu (`test/tdx-dcap.test.mjs`) both run it, so the two verifiers
must agree on every entry.

`SHA256SUMS` lists the committed vector files and the manifest. After editing
any of them, rebuild it from this directory with:

```bash
find . -type f \( -name '*.hex' -o -name 'vectors.json' \) | sed 's|^\./||' | LC_ALL=C sort | xargs shasum -a 256 > SHA256SUMS
```

then copy the `.hex` files, `vectors.json` and `SHA256SUMS` to
`test/fixtures/dcap/` in MalibuAI/malibu. Both test suites check their own
sums. The copy also records the malibu-core commit it came from
(`test/fixtures/dcap/SOURCE`). MalibuAI/malibu's `Verify DCAP parity`
workflow checks the copy, generates the vectors and the differential corpus
at that commit, and runs the JavaScript verifier on them, on its pull
requests and daily against this repository's default branch.

## Differential corpus

`TestDCAPDifferentialCorpus` (`dcap_diff_test.go`) writes every single-byte
flip of `synthetic/good.dat.hex` and of the real v5 quote, plus newline variants
of each PEM line, with this verifier's outcome for each, and exports the generated vectors it
used under `fixtures/`. MalibuAI/malibu's
`scripts/dcap-differential.mjs` runs the JavaScript verifier on the same
corpus and fails on any difference (`now.txt` carries the verification time).

```bash
DCAP_DIFF_OUT=/tmp/dcap-diff go test -run TestDCAPDifferentialCorpus ./internal/tee
```
