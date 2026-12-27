# Malibu app identity (event-log replay + app-id pin)

Every Malibu verifier (`sdk/js`, `sdk/python`, `verify/` = `malibu-verify tee`)
implements this rule the same way; `sdk/test-vectors/tee-app-identity-corpus.json`
holds the shared cases each one runs.

## Why not RTMR3

RTMR3 measures the application compose file, so it changes on every Malibu
release and cannot be a shipped default. The dstack OS image also writes the
app's **app-id** and its **key provider** (the KMS that releases the app's keys
and authorizes each new `compose_hash`) into RTMR3. Those stay the same across
releases.

## Rule

`app identity pinned` is true only when all of these hold:

1. The TDX quote passes DCAP verification and is bound to the served key
   (the existing checks).
2. MRTD and RTMR0-2 equal the reference image values. They identify the dstack
   OS image that writes the RTMR3 events; without them a modified image could
   write any app-id.
3. Replaying `event_log` with SHA-384 (per register: `acc = SHA384(acc || digest)`,
   starting from 48 zero bytes) reproduces RTMR0-3 of the quote exactly.
4. **Every** RTMR3 entry has `event_type` `0x08000001` (134217729) and a
   digest equal to `SHA384(uint32le(event_type) || ":" || event || ":" || payload_bytes)`
   (payload as hex, possibly empty). The replay binds only digests, so without
   this check the served log could relabel an event: rename the OS image's
   `app-id` and append a forged one.
5. RTMR3 has exactly one `compose-hash` event, exactly one `app-id` event and
   exactly one `key-provider` event. An app can append its own RTMR3 events
   after boot, but it can neither remove nor (by rule 4) relabel the OS
   image's, so a forged second event of these names fails.
6. The `app-id` payload (40 hex) equals the expected app-id.
7. The `key-provider` payload is hex of a UTF-8 JSON object whose `name` is
   `"kms"` and whose `id` (lowercase hex) equals the expected key-provider id.

## What it does and does not prove

It proves the endpoint is a CVM of Malibu's app (the app-id), on the
reference dstack image, configured to take its keys from the pinned KMS.
The key-provider id is the KMS's root public key (a P-256 SPKI): it names the
KMS instance (Phala's), which every app on that KMS shares, so the app-id is
what tells apps apart.

It rests on assumptions the client does not check:

- the reference dstack image measures these events honestly and stops boot
  when the KMS refuses keys for the app-id / `compose_hash` pair;
- the KMS releases keys only for compose hashes authorized for the app;
- whoever can authorize compose hashes for the app (Malibu's Phala Cloud
  account or the app's owner on the KMS) is trusted.
- no measured RTMR3 event can be re-split into a forged identity event. The
  digest preimage `type:event:payload` uses `:` as separator, so a served log
  could split one real event differently (name `app`, payload `-id:…`);
  forging `app-id` that way needs a real event whose name and payload begin
  with `app-id:`, which the OS image never writes and only an authorized app
  could emit.

Which `compose_hash` (which Malibu release) runs is decided by that
authorization, not by the client. Pin RTMR3 or `compose_hash` too for exact
code identity.

## Reference values

`sdk/reference/malibu-tee-reference.json` is the source of truth. The SDK and
verifier image-tuple lists (`MALIBU_TEE_IMAGES`, `MalibuImages()`) and presets
(`MALIBU_TEE_IMAGE_PINS`, `MALIBU_TEE_APP_IDENTITY`, `MalibuAppIdentityOptions()`)
must match all entries of `images[]`, and `key_provider_id` must equal
`deploy/tee/kms-key-provider-id.txt`; tests in each package enforce this. A
quote matches `expected_images` only when a single entry matches all four
registers (`MRTD`, `RTMR0-2`) simultaneously; when combined with explicit
single-register pins, both must pass (strict AND). The Go standalone image
constants (`MalibuImageMRTD`, `MalibuImageRTMR0..2`) continue pointing to
`images[0]`.

An empty expected value (or empty/malformed `expected_images` list) fails
closed; the Go CLI and `tee.VerifyOptions` treat an empty single-register
string as unset (while a non-nil empty `ExpectedImages` slice fails closed).

## Default-on

Not on by default yet. A dstack OS image upgrade changes MRTD/RTMR0-2, so a
default-on pin in a released SDK would reject the production gateway after
every image upgrade until buyers update. Revisit once the verifiers accept
every image listed in the reference file (current + next), so a next image
can be published before the upgrade, and image upgrades follow the
publishing step in `deploy/tee/README.md`.
