# DCAP test vectors

- `tdx_v4_quote.dat`: `tdx_prod_quote_SPR_E4.dat`, a TDX v4 quote from a production
  Intel platform.
- `tdx_v5_quote.dat`: `quote_sample_v5.dat`, a TDX v5 sample quote.

Both come from `testing/testdata` in
[google/go-tdx-guest](https://github.com/google/go-tdx-guest) (Apache License 2.0)
and are used unmodified. Each quote carries its own PCK certificate chain, which ends
at the Intel SGX Root CA pinned in `../../intel_sgx_root_ca.pem`.
