# SPEC-006 - Buyer API Gateway: Mac Provider's first public buyer surface

**Version:** 0.9.238 (2027-01-02, video-to-video: multipart input_video clip billed by measured length, capabilities.video_input)
**Depends on:** SPEC-001 v1.9.56, SPEC-002 v1.6.54, SPEC-003 v0.7, SPEC-004 v0.3.2

**Change log v0.9.238 (2027-01-02):** `SPEC-006-R033` item 2b: a video model with `video_input: true` is a video-to-video model that takes an input video clip on `POST /v1/videos` as the multipart file part `input_video` (MP4 or MOV only, video only with no audio track; a WebM answers `400`; at most `router_backend.video_input_max_bytes`, default and maximum 50 MiB) and requires one: a create without a clip answers `400` before billing. It is never combined with `input_reference` or `end_reference`, and a static model needs a listed relay base. The gateway reads the clip's duration from its container metadata, checks it against the media's own timing (MP4 edit lists, sample tables and composition offsets; more than 0.5 s longer is refused; fragmented MP4, edit lists other than one rate-1 edit, a top-level box other than `ftyp`, `moov`, `mdat`, `free`, `skip`, `wide` and one XMP `uuid`, MP4 timing, fragment or compressed-movie boxes outside their canonical place anywhere in `moov`, chunk tables that do not hold exactly the sized samples, samples running more than 0.5 s past a single edit, a single edit starting more than its own length plus 10 s into its media, any track other than video or QuickTime timecode (so any audio, subtitle or data track), a clip without a video track, unknown video formats, boxes the ffmpeg 8.1.x mov demuxer applies to a track wherever they sit (an `hdlr` outside its places, `wfex`, `iacb` and the other codec configuration boxes) and video sample entry children outside an allowlist are refused), and bills `ceil` of it, truncated to milliseconds, as the job's `seconds`; a client `seconds` must match that value or be omitted (`400` otherwise). Clips live in their own memory store (`router_backend.video_input_max_total_bytes`, default 192 MiB, at most 512 MiB; one clip per account; a reservation is sized by the declared body when smaller than the cap). An upload slower than 256 KiB per 10 s, or than its rate floor (the larger of 20 s and 1 MiB/s of its declared size, plus 10 s), answers `408`; an upload that breaks off bars the account from clips for 10 minutes, and a clip refused after it was read (including an upstream `400`, but not a fault on the gateway's side, an upstream `429`, answered `429`, or any other upstream failure, answered `502`) for 4 times the time it was held, at least 1 minute and at most 10 (`429` `rate_limited`). The edge proxy allows 52 MiB bodies on `/v1/videos`. Clips are served on the start-frame route with the same 10-fetch cap and 15-minute TTL and a size-scaled write deadline. The upstream receives the text field `input_video=<url>` with `seconds`, and a clip create may take up to 75 s. Upstream clip refusals answer `400` `video_input_duration_mismatch`, `400` `video_input_rejected`, `400` `video_input_not_offered` or `503` `video_input_unavailable` (retryable), each refunded. Item 13's fail-closed rules refuse clips too (`503` `video_input_unavailable`). `GET /v1/models` reports `capabilities.video_input` and, when true, `capabilities.video_input_limits` `{formats, max_bytes, min_seconds, max_seconds}` (clips are video only). `video_relay_routes[]` entries take `video_input` (also in `schemas/gateway-policy-v1.schema.json`); a gateway older than this version refuses a policy that carries it, so roll gateways before the coordinator publishes it. A `video_input` model or route must list every whole second between its shortest and longest `seconds`. `/metrics` adds `gateway_video_input_clip_bytes` and `gateway_video_input_clips`.

**Change log v0.9.237 (2027-01-02):** `SPEC-006-R030` item 3: offline admit v3 adds `offline_class: "pass"`, enabled strictly from snapshots with `offline_admit_version >= 3` and `pass_applied: true` (deploy Coordinator before Gateway). Tracks per-`(account, key, model)` Pass offline snapshot (`pass_offline_units`, `pass_input_weight_ppm`, `pass_cached_weight_ppm`, `pass_max_concurrent_slots`, `pass_rpm_limit`, `pass_tier`), cleared on `pass_slots_busy`, `pass_slow_lane_paced`, `pass_period_cap_reached`, `pass_rolling_cap_reached`, `402`, revocation, or any non-Pass live admit (including PAYG fallback). During Coordinator outage, admits Pass locally with `offline_bound_credits: 0` inside the nearest-cap remainder, `passEntitledFor`, and the local per-account Pass slot pool (`passOfflineSlots`, counting both online and offline in-flight Pass streams against `max_concurrent_slots`). Writes an fsynced `EffectRoutedOfflineAdmit` record with `offline_class: "pass"` and `offline_bound_credits: 0`; refuses Pass offline on EHBP. Exposes `gateway_routed_offline_class_units{class="pass"}`.

**Change log v0.9.236 (2027-01-02):** The adoption marker lists the adopter segments the mirror held when it was written (`inherited_adopter_segments`, at promote; the forced route adds those present then; marker version unchanged): their seals are re-checked like the former primary's own and count toward the adopter headroom, and the adopter never writes into one; a marker without the field gets, at the first open, every adopter segment present then, recorded in `adopt.pending`. A promote (not a dry run) refuses with `409 journal_adoption_marker_stuck` before anything commits when a stale `adopt.pending` in the mirror can be neither blocked nor removed; a mirror it found marked ends blocked `stale_marker`. `gateway-roll.sh --mode roll|rollback` without `--standby-url` stops before deploying while the primary's adoption is pending. See "Settlement journal adoption".

**Change log v0.9.235 (2027-01-02):** `SPEC-006-R033` item 2a: a video model with `end_reference: true` (which requires `input_reference: true`) takes an end frame on `POST /v1/videos` as the multipart file part `end_reference`, alone or with `input_reference`. It gets the same checks, memory budget, serving route and fail-closed rules as the start frame, and each frame has its own reservation. The upstream receives it as the text field `end_reference=<url>` (`form_url`) or as a `metadata.content` item with `role: "last_frame"` (`metadata_content`). A model without it answers `400` `end_reference is not supported for this model` before any memory is reserved. Upstream refusals of an end frame answer `400` `end_reference_not_supported` (for example an end frame alone where the model needs a start frame too), `400` `video_frame_rejected`, or `503` `video_end_frame_unavailable`; every other upstream `400` stays `video_request_rejected`. The gateway does not decide itself which frame combinations an upstream takes. A frame may now be fetched 10 times (was 5). An account may hold 4 frames (was 2) only on a create whose model takes end frames, and at most two frames' reservations (20.5 MiB) at a time on any model, so at the default 64 MiB budget at least three accounts get room. A multipart create may declare room for two frames when some model the account may use takes end frames. The 429 for a full frame store now reads "Too many video frames are being processed". `GET /v1/models` reports `capabilities.end_reference`. `video_relay_routes[]` entries take `end_reference` (also in `schemas/gateway-policy-v1.schema.json`, where `end_reference: true` requires `input_reference: true`); a gateway older than this version refuses a policy that carries it, so roll gateways before the coordinator publishes it. Billing is unchanged.

**Change log v0.9.234 (2027-01-02):** A primary with journal replication on adds `gateway_settlement_journal_adoption_*` series to its operator `/metrics` (state, blocked reason, unsealed, re-checks left, quarantined, age since the promotion, held mirror, failed passes). The adoption marker records the mirror's lag (bytes, seconds) and the follower's last error code after the promote's final pull; `journal_adoption` shows them with the promotion time (absent for older markers; marker version unchanged). A fence refusal that reports the journal counters (`409`) also carries `journal_adoption`; `gateway-roll.sh` stops a switch or roll before it deploys or fences while an adoption is pending. Operator runbook: `docs/runbooks/gateway-journal-adoption.md`. See "Settlement journal adoption".

**Change log v0.9.233 (2027-01-02):** A standby start refuses to run when a stale `adopt.pending` can be neither blocked nor removed. The adopter's seal headroom is `max(2 × cap, non-adopter bytes at open + cap)`, saturated (also the blue/green peer sweep). A video admit the coordinator refused finally is sealed `refused` and is not re-checked by an adoption. Finishing an adoption keeps the newest `MACPROVIDER_GATEWAY_JOURNAL_ADOPTED_KEEP` (default 2, 1 to 16) adopted mirrors and removes older ones. See "Settlement journal adoption".

**Change log v0.9.232 (2027-01-02):** An automatic journal adoption also requires this primary's main database id to equal the mirror's source, else it blocks as `source_mismatch` (as after a database import under a pending mirror); an unreadable id adopts nothing and is retried. `gateway -journal-status <dir>` also reports the journal mirror beside `<dir>` and its held copy, and exits 3 when either awaits adoption. See "Settlement journal adoption".

**Change log v0.9.231 (2027-01-02):** With `MACPROVIDER_GATEWAY_JOURNAL_REPLICATION=on`, a standby promoted without a final sync while its primary was unreachable adopts the journal mirror (v0.9.230 mode); new route `POST /admin/replication/adopt-journal`; a standby holds a marked mirror aside. See "Settlement journal adoption".

**Change log v0.9.230 (2027-01-02):** The gateway gains the recovery mode that adopts a former primary's settlement journal mirror after an unplanned promotion; nothing uses it yet. See "Settlement journal adoption mode" in the replication section.

**Change log v0.9.229 (2027-01-01):** With `MACPROVIDER_GATEWAY_JOURNAL_REPLICATION=on` a standby mirrors the primary's served settlement journal into `settlement-journal-replica/` beside its main database, on its own 1 s long-poll loop, separate from the database passes. The standby `/readyz` and `/admin/replication/status` gain a top-level `journal_replica` object; the `databases` map and the parity keys are unchanged. Nothing adopts the mirror yet. See "Standby settlement journal mirror" in the replication section.

**Change log v0.9.228 (2027-01-01):** A primary gateway can serve its settlement journal's durable bytes to the standby over the peer channel (`GET /peer/v1/journal/segments[/{name}]`), behind `MACPROVIDER_GATEWAY_JOURNAL_REPLICATION` (default `off`). Only bytes covered by a successful fsync and ending in a complete record are served; after a failed fsync the next record starts a new segment. The manifest gains `journal_enabled` (omitted when off); the replication protocol version is unchanged. See "Settlement journal serving" in the replication section.

**Change log v0.9.227 (2027-01-01):** The gateway limits `POST /v1/balance/deposit-tx` per account and per client IP, by minute and by day (SPEC-053-R006), and answers `429 rate_limited` with `Retry-After`. Automatic crediting is not affected.

**Change log v0.9.226 (2027-01-01):** The gateway sends the coordinator keyed hashes of the account's sign-ins with requests that start, extend or show a plan (SPEC-005 v0.6.123 §2.1k), only while `features.subscription_ban_matching_enabled` is true (default false). When the sign-ins cannot be read, a request that starts or extends a plan answers `503 plans_unavailable`; cancelling is not affected. Clients send nothing new.

**Change log v0.9.225 (2027-01-01):** `plan_non_renewal` now names `source` from `GET /internal/plans/non-renewal-notices` and sends when a plan ends early under a `period_end` operator lock because its last payment failed (SPEC-005 v0.6.121 §2.1j item 7). No route or cache change.

**Change log v0.9.224 (2027-01-01):** The Pass entry in `GET /v1/plans` and the answer of `GET /v1/plans/pass/waitlist` can carry `leaderboard` (SPEC-005 v0.6.120 §2.1n). The gateway passes both through; no route or cache change.

**Change log v0.9.223 (2026-12-31, Related: MalibuAI/malibu-core#753):** §5.3.3 item 3: on `/v1/messages`, a model-id reasoning alias suffix now wins over `output_config.effort` when `thinking.type` is `adaptive`. Claude Code always sends `thinking: {"type": "adaptive", "display": "omitted"}` with `output_config: {"effort": "high"}`, so an alias such as `deepseek-v4.1-flash-1214-none` previously failed with `400 invalid_request` instead of applying its effort. Thinking block emission stays on; `thinking.type: "enabled"` conflicts are unchanged.

**Change log v0.9.222 (2026-12-31):** `GET /v1/plans/pass/waitlist` returns the account's number in the Pass waitlist, its friends, its referral code, whether it can buy now, and `email_missing` (SPEC-005 v0.6.117 §2.1m). `POST` answers `400 pass_email_invalid` for an address that is not one, and with the waitlist closed only stores the email of an account that already waits. With both, the gateway tells the coordinator whether the account may buy a Pass and when it was created. The Pass tiers in `GET /v1/plans` can carry `sale`; while one runs, or is about to start, the catalog is cached for a shorter time than 5 minutes. Adds the emails `pass_waitlist_joined`, `pass_waitlist_connect`, `pass_waitlist_connect_reminder`, `pass_waitlist_friend`, `pass_waitlist_offer` and `pass_waitlist_sale`; `notifications.pass_waitlist_disabled` turns them off. Remove that key before rolling the gateway back, because an older gateway refuses unknown keys.

**Change log v0.9.221 (2026-12-31):** Adds the transactional `pass_nonstop_slowdown` email (SPEC-005 v0.6.114 §2.1l item 8): sent once when the coordinator slowed a Pass because of nonstop use, regardless of the notification opt-out, and read again right before the send. `notifications.pass_nonstop_disabled` turns it off. No route changes; `pass_slow_lane_paced` can carry a `Retry-After` up to the next UTC clock hour.

**Change log v0.9.220 (2026-12-31):** Plan routes and `POST /v1/balance/stripe/checkout` with a `plan` can answer `403 plan_not_renewed` (not retryable) when Malibu does not renew the plan for the account, or `403 subscriptions_unavailable` (not retryable) when the account can have no plan, and plan summaries can carry `renewal_locked` and `subscriptions_unavailable` (SPEC-005 v0.6.109 §2.1j, §2.1k). Adds the transactional `plan_non_renewal` email, sent once before the period ends, or after Malibu ended the plan, regardless of the notification opt-out; `notifications.plan_non_renewal_disabled` turns it off.

**Change log v0.9.219 (2026-12-30):** The files of a retired seller database can be removed without access to the machine. `MACPROVIDER_GATEWAY_REPLICATION_REMOVE_RETIRED_DATABASES=seller` makes every start, as a primary or a standby, remove `seller-market.db` and its side files for good, before any database is opened. It is off by default. The gateway refuses to start with it unless `seller` is in `MACPROVIDER_GATEWAY_REPLICATION_RETIRE_DATABASES`, the marketplace is off, and the path belongs to no database in use; `-check` removes nothing. `GET /admin/replication/status` lists what is left on disk in `retired_seller_files`, in every role with replication on: `[]` means none. It lists every name that starts with `seller-market.db`, also one that no start removes, such as a backup copy or a link. The field is missing while the marketplace is on.

**Change log v0.9.218 (2026-12-29):** New `SPEC-006-R047` and §5.16a: an owner can delete their account in the Console after proving a fresh sign-in (`GET`/`POST /v1/account/deletion` and its wallet and email proof routes). An API key alone never deletes. New error codes `account_deletion_unknown`, `deletion_sign_in_required`, `deletion_wallet_mismatch`, `account_deleted`, `account_deletion_changed`, `account_deletion_needs_support` and `promo_sign_in_held`. A deletion that billing refuses after the account is shut, a staff one included, opens an urgent support ticket. After any deletion, staff ones included, a sign-in of the deleted account opens accounts without free offers for 30 days. Additive tables `account_deletion_tickets`, `deleted_sign_in_holds` and `sign_in_hold_accounts`. §5.16 item 4: a deletion also cleans the database of a seller marketplace that is switched off.

**Change log v0.9.217 (2026-12-29):** Adds `POST /admin/support/grants/lookup` behind the same dedicated `support.grant_token` bearer and `supportGrantLimits` limiter (`20/min`, `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `1 KiB` body cap, strict duplicate-key/case-sensitive JSON `{"email"}`, `2s` query timeout). Performs a single-query, snapshot-consistent exact case-insensitive match against `account_identities.email` via `readStore()` backed by the new idempotent partial expression index `idx_account_identities_lower_email` (`CREATE INDEX IF NOT EXISTS`). Returns `{"matches":[{"account_id","status","created_at","providers","unverified"}],"has_more":bool}` (up to 10 matches, sorting active and verified accounts before blocked and `instant_email`-only unverified matches). No Coordinator changes required.

**Change log v0.9.216 (2026-12-29):** `POST /v1/balance/stripe/checkout` also accepts `{"plan":"unlimited","wallet":"alipay"|"wechat_pay","seats"?: number}` (SPEC-005 v0.6.103). It needs the same recoverable sign-in as every Unlimited purchase (`403 unlimited_sign_in_required`), answers `plan` and `seats` with the session, and relays `400 invalid_seats`, `409 plan_already_active`, `409 plan_sold_out`, `409 mode_unavailable`, `409 balance_owed` and `503 plan_sales_closed`. Adds the `unlimited_renewal_reminder` email: one message per balance-funded period within 3 days of its end, honouring the notification opt-out; `notifications.unlimited_renewal_reminder_disabled` turns it off.

**Change log v0.9.215 (2026-12-28, Related: MalibuAI/malibu-core#675):** `SPEC-006-R046` item 4: a written free-lane message (guest keys and unfunded linked accounts) is now given back for a Malibu-side failure with no answer: tee-router transport error, `5xx` (including `safety_check_unavailable`), `429`, `401`/`402`/`403`, missing gated acknowledgement, `422` key mismatch, any other `4xx`, or a `200` cut off before its first content frame (frame lengths only; an attested stream's evidence frame is not content). Answers that delivered content, gated `400` pass-through refusals, `413` `upstream_response_too_large`, client disconnects after the write and the `free_max_seconds` limit stay counted. Give-backs stay capped by `max_give_backs_per_device`; written requests stay in the daily cost row. No response, store call or `handoff.Contract` change. Matches SPEC-IOS-001 0.26.1 R053.

**Change log v0.9.214 (2026-12-28, Related: MalibuAI/malibu-core#672):** SPEC-006-R030 item 6: an `X-Malibu-Spillover` opt-out (an explicit refusal value; duplicate or unrecognized values fail closed as opt-out, as for spillover) now also keeps primary dispatch of an `allow_spillover: true` model on the Apple Silicon pool when the coordinator reports no online provider. `willDispatchRouted` returns not-routed before the `/poolz` lookup, after the free-access, TEE-routed and `X-Malibu-Trust` `tee`/`zdr` checks, so those stay routed. An opted-out caller (retail, Unlimited or wholesale) with no local provider online receives the pool's retryable `no_provider_available` instead of routed service or a routed-lane refusal such as `403 routed_model_billing_unsupported`, takes no routed admit and causes no upstream dispatch. Routed-only models (`allow_spillover: false`) and requests without the header are unchanged.

**Change log v0.9.213 (2026-12-28, Related: MalibuAI/malibu-core#658):** After `POST /auth/handoff/exchange` consumes a handoff, the gateway posts the account's stored verified GitHub, Google and wallet identity headers to Coordinator `POST /internal/affiliate/identity` (SPEC-005 v0.6.99) in the background; the exchange never waits for it or fails on it. `GET /v1/plans/me` (after its rate limit) and `GET /v1/balance` (not for demo tokens) do the same at most once per account per 6 h per gateway process. Accounts with no such identity make no call. A transient failure (including `408` and `429`) is retried no sooner than 5 min later; another `4xx` (e.g. an older Coordinator without the route) waits the full 6 h. No response changes. Deploy Coordinator before Gateway.

**Change log v0.9.212 (2026-12-28, Related: MalibuAI/malibu-core#670):** Classifies the three `writeFreeAccessRefusal` gateway error codes in `gateway/internal/router/server.go`: `free_model_requires_subscription` in `gatewayPermanentCodes` (`retryable: false`) and `free_model_daily_limit` / `free_model_unavailable` in `gatewayRetryableByCode` (`retryable: true`). Keeps all three out of `gatewayRetryAfterByCode` so dynamic `Retry-After` headers from `writeFreeAccessRefusal` pass through unchanged, and out of `coordinatorPassthroughCodes` so untrusted upstream hops (`TrustGatewayCodes: false`) still cannot spoof them or bypass `403 -> 502` remapping. Adds canonical fallback messages in `canonicalMessageForCodeOrStatus` (`gateway/internal/router/upstream_error_sanitize.go`) and explicit fallback mappings in `anthropicErrorTypeFromOpenAI` (`gateway/internal/router/anthropic_messages.go`: `permission_error` / `rate_limit_error`), preserving status, code, message, `Retry-After`, and `X-Malibu-Paid-Alternative` on streaming and non-streaming `/v1/responses` and `/v1/messages`.

**Change log v0.9.211 (2026-12-28, Related: MalibuAI/malibu-core#668):** In `mergeRouterBackendModels` (default buyer/public `GET /v1/models` with `router_backend.enabled` and no explicit pool selector), remaining un-upgraded offline zero-provider coordinator entries (`available: false`, explicit integer `provider_count: 0`, empty `objective`) are omitted from `data` and excluded from alias collision tracking so they do not shadow live routed entries; coordinator routing-class entries (`objective != ""`) are preserved and their `members` list is pruned of omitted offline IDs. Active coordinator entries (`available` omitted or `true`, empty `objective`) matched to a configured routed model whose breakers are not all open omit local-only capacity fields (`provider_count`, `ready_provider_count`, `total_slots`, `slots_free`) on a cloned map (preferring active rows over duplicate offline rows sharing a lowercase or normalized key) so hybrid models do not advertise a local-only ceiling when backed by healthy routed capacity (including TEE/ZDR/outage routing even without `allow_spillover: true`); those fields are retained if all routed breakers are open. Pool-selected `GET /v1/models`, `router_backend.enabled: false`, demo mode, wallet-session callers, wholesale accounts, and `GET /v1/status` are unchanged.

**Change log v0.9.210 (2026-12-27):** `SPEC-006-R046` item 9: adds the five answer-path App Attest / free-lane store calls (`AppAttestOverride`, `AppGuestDeviceForAccount`, `AppLinkedDeviceForKey`, `ReserveAppFreeMessage`, `SettleAppFreeMessage`) to `handoff.Answers` and the six App Attest / free-lane error sentinels (`ErrAppAttestReplay`, `ErrAppAttestBlocked`, `ErrAppAttestLimit`, `ErrAppFreeDeviceLimit`, `ErrAppFreeGlobalLimit`, `ErrAppFreeDuplicate`) to `handoff` wire sentinels, updating `handoff.Contract`. Auth, quota, admin, and pruner calls remain local. `features.app_attest_guest.enabled` stays `false` until the updated contract is deployed on both gateways and enabled separately.

**Change log v0.9.209 (2026-12-27):** Adds optional `support.grant_token` (`>= 32` bytes, strictly distinct from `support.agent_token`, `support.approver_token`, `support.webhook_secret`, `coordinator.operator_key`, `coordinator.service_token` / `UpstreamCoordinatorBearer()`, `coordinator.payout_token`, `auth.key_hash_secret`, and all `admin.*` keys) and two scoped grant routes (SPEC-005 v0.6.98): `POST /admin/support/grants/credit` (`1`–`$25` whole dollars, `idempotency_key` `<= 128` bytes) and `POST /admin/support/grants/unlimited` (`idempotency_key` `<= 119` bytes). Both fail closed `401 invalid_operator_token` when unset or mismatched, enforce a dedicated non-evictable 5/min limiter (`supportGrantLimits`, `503 service_unavailable` if nil), decode strict JSON (`DisallowUnknownFields` plus trailing-data check), return `Cache-Control: no-store`, and forward re-marshaled requests to Coordinator `/internal/plans/support-grants/*` using `GatewayServiceToken` (masking upstream `401` as `502 upstream_error`). Deploy Coordinator before Gateway (older Coordinator answers `404`).

**Change log v0.9.208 (2026-12-27):** Unlimited busy behavior (SPEC-005 v0.6.97 Appendix I.17). New `GET` (30/min) and `PUT` (10/min) `/v1/plans/unlimited/busy-behavior`, proxied to the coordinator route with the account taken from the authenticated key; `PUT` body `{"busy_behavior": "wait" | "fail_fast" | "payg_overflow", "slow_lane_overflow"?: bool}`, refused with `403` `key_budget_locked` for a restricted key (a credit budget, a model allowlist or a spend alert; SPEC-052-R006), except the only active key of a prepaid or instant-signup account, which also manages its own controls; other methods `405` with `Allow: GET, PUT`. A request without `X-Wait-For-Slot` follows the account's stored behavior (`wait` by default, unchanged); an explicit header always wins. With `payg_overflow`, a covered request that would get `429 plan_slots_busy` (or, with `slow_lane_overflow`, `plan_slow_lane_paced`) runs as an ordinary PAYG request on the same key and carries `X-Malibu-Billing-Mode: payg_overflow` (added to `Access-Control-Expose-Headers`); without the balance or key budget for it the buyer gets the same `429` body and headers as a busy or paced refusal, at once (an opted-in account does not wait for a slot or in the slow lane when the overflow cannot be funded). Deploy the coordinator before the gateway: an older coordinator answers the new route with `405`. `GET /v1/activity` rows gain `billing_mode` (`"payg_overflow"` or `null`).

**Change log v0.9.207 (2026-12-27, Related: MalibuAI/malibu-core#648, #649):** §5.3 (superseding v0.9.205 regarding `expires_at` omission): `GET /v1/models` `free_access` always emits `expires_at` (`string` RFC 3339 UTC when a rotation end is scheduled, or explicit `null` when open-ended) so clients can distinguish open-ended entries from legacy API responses where `expires_at` is absent. `starts_at` remains optional and omitted when unset. `expires_at` stays advisory metadata (no hard routing cutoff), supporting a 24-hour overlap window when rotating `-free` IDs. No JSON schema in `schemas/` models the `GET /v1/models` `free_access` object.

**Change log v0.9.206 (2026-12-27):** `SPEC-006-R033` item 13: the gateway sends a keyed, non-reversible per-account reference, `X-Malibu-Buyer-Ref`, on the upstream video create to configured relay video upstreams, so the upstream can apply per-account limits without learning the account id. Relay bases come from `router_backend.video_relay_base_urls` (or `MALIBU_RELAY_BASE_URLS`) and match a model's base exactly. Without a valid secret (`router_backend.video_buyer_ref_secret` or `MALIBU_RELAY_BUYER_REF_SECRET`, at least 32 bytes), start frames to relay models are refused with `503` `video_start_frame_unavailable`; text-to-video is unaffected. New optional `video_models[].buyer_ref` makes that a startup error instead. Item 2a: a start frame's width and height are capped by `router_backend.video_input_reference_max_dimension` (default 4096, 256 to 8192), read from the image header (`400` past it), and a frame whose structure could be read at two sizes (several JPEG SOFs, a JPEG segment whose length does not match its contents, a second PNG IHDR, a second WebP image chunk or a `VP8X` canvas that differs from its image) is refused; an animated PNG or WebP is refused as not a still image. Only the validated image is stored and served (bytes after a JPEG's EOI or a PNG's IEND are cut off). `gateway-roll.sh` checks that the gateway env files carry the same relay buyer reference secret and bases (`--peer-env` for `deploy-prod` and `deploy-standby`).

**Change log v0.9.205 (2026-12-27, Related: MalibuAI/malibu-core#648):** `router_backend.free_access.models[]` entries accept optional `starts_at` and `expires_at`, RFC 3339 timestamps of a scheduled rotation window. Config load rejects a value that is not RFC 3339 and a window whose `starts_at` is not before `expires_at`. Values are normalized to UTC at second precision (`2027-01-15T08:00:00+08:00` → `2027-01-15T00:00:00Z`). `GET /v1/models` adds them under each listed `-free` model's `free_access` (`{ min_tier, requires, paid_alternative, starts_at?, expires_at? }`) and omits each one that is not set; a missing timestamp means open-ended (no scheduled start or expiry). The fields are informational: listing, routing, admission and refusals are unchanged, so a `-free` model is still served before `starts_at` and after `expires_at` until the operator changes the config. Clients that use `-free` routes as a backup can switch to `paid_alternative` before `expires_at`. The legacy single-model fields take no window. The existing `free_access` fields are unchanged.

**Change log v0.9.204 (2026-12-27):** New `SPEC-006-R046`: guest chat for the Malibu iPhone app behind `features.app_attest_guest` (default off). A signed-out app proves with Apple App Attest that it is a genuine copy of the app (`POST /v1/auth/appattest/challenge`, `POST /v1/auth/appattest/guest`) and gets a gated guest key valid 24 hours with a small free daily quota on one sealed TEE model, paid by Malibu: a per-device daily count, a global daily cap and a share for devices new that day. A signed-in iPhone links its device (`POST /v1/auth/appattest/link`), and an unfunded linked account key is served by the same free lane, so it never has less than a guest. `GET /v1/app/free-quota` reports the count; operators read, block and lower limits under `/admin/app-attest/*`. `SPEC-006-R043` changes: Apple, Email and Google handoff sign-in mint a gated key when the request names `client_name: malibu-iphone`, and the gated allowlist adds the free-quota route, the link route and the Hop-2 evidence fetch. The block ships off. Before it is turned on, a later release adds the free-lane store calls to the handoff answer set (item 9).

**Change log v0.9.203 (2026-12-26, Related: MalibuAI/malibu-core#623):** §5.4a: `POST /v1/messages` and `POST /v1/messages/count_tokens` accept `citations` on `role: "assistant"` `text` blocks when `null` or a JSON array of objects, and drop it before forwarding to both OpenAI-compatible upstreams and native Claude routes. Malformed non-array or non-object-element assistant `citations` return `400 unsupported_content_shape`. On `role: "user"`, `role: "system"` (top-level or in `messages[]`), and `tool_result` `text` blocks, `citations: null` is tolerated while any non-null value returns `400 unsupported_content_shape`.

**Change log v0.9.202 (2026-12-26):** §5.4.7: `GET /v1/models` advertises `capabilities.ehbp_required: true` when `features.ehbp.enabled` is `true` for models that refuse plaintext requests with `400 ehbp_required`: any gated-key model (`SPEC-006-R043`, even when `features.ehbp.tee_sealed_only` is `false`), and—when `features.ehbp.tee_sealed_only` is also `true`—any `-tee` slug or any routed model whose config is TEE-only (creating `capabilities` if absent after normalization and public-ID rewriting, preserving `capabilities.ehbp` semantics, and keeping `-tee` slugs listed). When `features.ehbp.enabled` is `false` (or `tee_sealed_only` is `false` for non-gated models), `ehbp_required` is stripped/omitted, and the coordinator capability allowlist always excludes `ehbp_required` so upstream cannot spoof it.

**Change log v0.9.201 (2026-12-26):** §17.1: a request body that timed out or was cut short is no longer answered `413 request_too_large`.
- **Routes:** the plans, balance deposit, payout, affiliate, creator, promo, stake and FLOP `POST` routes, and `/v1/images/generations`. A body over the route's limit is still `413`. A body that timed out is now the retryable `408 request_body_timeout`, and one that was cut short is `400`.
- **`POST /v1/balance/account`:** a body that is too large (`>4 KiB`), timed out or cut short is now refused the same way and creates no account. The read error used to be ignored, so the answer was a server error or an account without its referral. An absent body (`nil` or `http.NoBody`), and a whole one that is not the expected JSON, still create an account.

**Change log v0.9.200 (2026-12-26):** §5.16 (new): permanent account deletion by an operator, `POST /admin/accounts/deletion/lookup` and `POST /admin/accounts/deletion`. Forwards `waive_referral_earnings` to the coordinator only when unpaid referral earnings were present in preview and recorded in the audit event; records `billing_blocked` if the coordinator refuses closure with `409 account_deletion_blocked`. An OAuth sign-in to a blocked account now returns `?error=account_blocked` instead of a key that cannot be used. New error codes: `account_deletion_unavailable` (retryable), `account_deletion_blocked`, `deletion_not_confirmed`, `deletion_account_not_found`, `invalid_account_deletion`, and `seller_account_deleted` when a wallet signs in for a seller key after its seller account was deleted. New gateway table `account_deletions`. `audit_events` stays append-only except that the wallet, device name and network in the payloads of a deleted account are removed.

**Change log v0.9.199 (2026-12-26):** Adds flag-gated Layer 2 cross-model auto-routing (`SPEC-006-R044`) behind `router_backend.auto_routing_enabled` (default `false`).

**Change log v0.9.198 (2026-12-26):** Adds coordinator internal `GET /internal/billing/recent-payment-events` and gateway transactional payment confirmation emails (`payment_email_log`):
- **Contract `GET /internal/billing/recent-payment-events` (coordinator internal listener):** Requires internal gateway bearer auth (`GatewayServiceToken`, fails closed if unset). Read-only (`s.reader()`), returns no PII (`{"object":"list","events":[{event_id,kind,account_id,rail,amount_credits,tier,event_type,reference,occurred_at_utc}]}`). Query params: `max_age_minutes` (integer `5..1200`, default `60`, leaving a 4h safety margin inside Resend's 24h `Idempotency-Key` window), `limit` (integer `1..500`, default `100`), optional composite cursor pair `after_ts` (RFC3339/RFC3339Nano) + `after_event_id` (`<=512` bytes; both required together). Covers credited `prepaid_payments` (`card`, `auto_recharge`, `base_usdc`, `tron_usdt`, `x402`; excludes fully refunded and open/lost disputed Stripe payments), `plan_events` (`subscribe`, `upgrade`, `renew`), and paid `unlimited_subscription_invoices` (`monthly`, `annual`, `seat`; excludes `$1` trials and revoked charges) inside `[now - maxAge, now + 2m]`, sorted ascending by `(occurred_at_utc, event_id)` (numeric tiebreak for `plan:<id>`).
- **Gateway polling & idempotency:** Enabled by default when `notifications.enabled: true` (`payment_emails_disabled: false`, `payment_emails_poll_minutes: 2`, `payment_emails_max_age_minutes: 60`). Uses `payment_email_log` (`PRIMARY KEY(event_id, template)`, status `claimed|sent|failed|skipped`, 10m stale `'claimed'` reclaim) and sends with `Transactional: true` and deterministic bounded `Idempotency-Key` (SHA-256 hashed past 256 chars), unaffected by `quota_refill_enabled = 0`. Releases claims on confirmed non-delivery (`ErrProviderStop`) and retryable `ErrTransientSend` (stops pass after 3 consecutive transient errors); keeps `'claimed'` on `context.Canceled`/`context.DeadlineExceeded`; keeps terminal `failed` rows permanently. Counts appear in `GET /admin/notifications/stats`.

**Change log v0.9.197 (2026-12-25):** Unlimited slow-lane pacing and request budget parity:
- Clamps `upBudget` on Unlimited-admitted plaintext requests (both streaming and non-streaming) to `max(0, 20m - elapsedSinceAdmit)` (`unlimitedMaxRequestBudget`), anchoring `admitCompletedAt` right after admit succeeds so pre-dispatch waits plus `upBudget` never exceed `20m`, and bounds the inline close retry loop to `30s` (`closeAllCtx`), leaving `>4m` margin under the `25m` coordinator reaper. Paid/prepaid request budgets remain unchanged. **Rollout/rollback:** backward-compatible with older coordinators (omitted `pace_reason` falls back to `retryAfter == 2s`, and the `20m` cap is strictly tighter than the `3h` reaper). Deploy **gateway before coordinator**, or set `MALIBU_UNLIMITED_HOLD_REAPER_ENABLED=false` on the coordinator if rolling out coordinator-first.
- Reads closed-vocabulary internal `pace_reason` from coordinator `429 plan_slow_lane_paced` JSON for gateway `unlimited_paced_refusal` logging and exact busy-retry backoff classification (`daily_boundary_open_hold`, `slow_lane_inflight`, `slow_lane_provisional` back off; `slow_lane_bucket` and `slow_lane_clock` never trigger busy backoff even at `2s`; older coordinators without `pace_reason` fall back to `retryAfter == 2s`). `pace_reason` is strictly internal and never emitted to buyer-facing HTTP or SSE responses.
- Shares `computeUnlimitedPacedTiming` between HTTP `429` headers and post-200 inline SSE `plan_slow_lane_paced` error payloads (`wait <= 0` or `< 1s` normalized to `1s`, `retry_after_ms` clamped to `[1000, 3_600_000]`, `next_admit_at` / `X-Malibu-Next-Admit-At` formatted as `now.Add(wait)` rounded up to whole RFC 3339 UTC seconds, preserving uncapped full wait semantics; `callRoutedBillingJSON` caps wire waits at `3_600_000 ms`), emitting `retry_after_ms` and `next_admit_at` across `/v1/chat/completions`, `/v1/messages`, and `/v1/responses` strictly when `code == "plan_slow_lane_paced"` (omitted on all non-paced errors).

**Change log v0.9.196 (2026-12-25):** Gateway multi-model tiered `free_access` (Phase 2, part 2/2, paired with SPEC-005 v0.6.89 / #589): extends `router_backend.free_access` with optional `models[]` (`model_id`, `paid_model_id`, `upstream_id`, `min_tier`) while keeping legacy single-model fields backwards compatible; validates lowercase bare `-free` `model_id`s, non-`-free` `paid_model_id`s, uniqueness, and valid `min_tier`. Adds `HasVerifiedIdentity` (`provider IN ('github', 'google')`; excludes bare `evm`/`solana` wallets and `instant_email`), wired read-only through `handoff.Answers` (later removed from `handoff.Answers` in #594 to preserve `handoff.Contract` compatibility), and forwards `account_verified` only on free-access admits for authenticated non-demo/non-wallet accounts (with a compat retry dropping `account_verified` on `400 invalid_request_body` during rollout skew). Claims configured free models (failing closed if `paid_model_id` is absent from `router_backend`), their `-free` spellings, and any unconfigured `*-free` spelling whose base matches a known routed paid model (without shadowing exact registered `-free` models) as unroutable `429 free_model_unavailable` routes naming `X-Malibu-Paid-Alternative`. Advertises all active free models in `/v1/models` with `free_access: { min_tier, requires, paid_alternative }`, guards legacy `st.freeGlobal` zeroing against multi-model responses (`FreeAccessTier != ""`), and narrows `free_access_requires_subscription` refusal clearing to `snap.freeAt`. Deploy binaries before switching YAML configs to `models[]`; deploy both gateway colours in lockstep for the `handoff.Answers` contract update.

**Change log v0.9.195 (2026-12-25):** Routed prompt-cache write billing (split Part B of #546).

- **Cache writes:** when a routed `/v1/messages` request forwards `cache_control` breakpoints to a Claude upstream (§5.4a, v0.9.111), prompt tokens the upstream reports as written to its cache (`cache_creation_input_tokens`) bill at 1.25x the prompt rate (the usual price of a five-minute Claude cache write; `ttl` is not forwarded) instead of the input rate. The gateway sends `cache_write: true` at admit only when breakpoints will be forwarded, and the hold reserves every prompt token at the write rate (up to 25% higher reservation); requests without breakpoints and non-Claude routes are unchanged. Cache-read tokens keep the cache-hit rate. The close carries `cache_write_prompt_tokens` (journaled for redrives). Breakpoints are dropped for any hold without a write rate (offline admit, zero multiple, or older strict coordinator rejecting `cache_write`); if rebuilding without breakpoints fails, the gateway closes any hold and fails closed with `503`. If a close compat retry drops a nonzero `cache_write_prompt_tokens` on `400 invalid_request_body`, the gateway logs a warning and increments `routedCloseCompatCacheWriteDrops`. Deploy coordinator before gateway.

**Change log v0.9.194 (2026-12-25):** Routed tool allowlist (split Part A of #546).

- **Tool types:** routed `/v1/chat/completions` accepts only `function` tools (and `custom` tools where the route serves them). Any other `tools[].type` (web search, code execution, file search, computer use, text editor, and the like), or a `tool_choice` naming another type, is refused before admission with `400 unsupported_tool_type`. Function tools are rebuilt from `name`, `description`, `parameters`, and `strict` only (other fields, including tool-level `cache_control`, are not forwarded); a typeless or `type: null` entry with a `function` object (or flat `name`) is normalized strictly as a function tool, `tool_choice: null` is treated as absent, and `tool_choice` strings (`none`, `auto`, `required`) are matched case-insensitively. A tool entry that is not an object, or a function tool without a name or with a wrongly typed field, is refused with `400 invalid_tools`. `/v1/messages` already refused server tools before reservation; it now reports them as `400 unsupported_tool_type` (`param: tools[i].type`) instead of `unsupported_content_shape`, whatever other keys the tool carries. `/v1/responses` is unchanged (it already refuses non-function/non-custom tools with `400 unsupported_tool_type` before admission via `responsesUnservableToolError`).

**Change log v0.9.193 (2026-12-25):** Extends `SPEC-006-R036` (`macprovider.gateway-policy.v1`, schema `schemas/gateway-policy-v1.schema.json`) so standard unsealed Relay-routed text models can be onboarded without binary rebuilds, coordinator restarts, or TEE CVM redeploys:
- Adds optional `routed_rate_card` (explicit non-negative `int64` `prompt_credits_per_mtok`, `prompt_cache_hit_credits_per_mtok`, `completion_credits_per_mtok`, canonical keys matching `^[a-z0-9][a-z0-9._/+-]{0,255}$`, `cache <= prompt`, no `default`/`malibu/`/`pool`, no collision with native `autotune-candidates.json`, signed `rate-card.json`, `rewards.rate_card`, or conflicting static `billing.routed_rate_card`; static/native rows always win on overlap).
- Adds optional `relay_routes` carrying non-secret text model descriptors only (`id`, `upstream_id`, `relay_path` allowlisted strictly to `/_relay/{mlx,gpt,claude,gemini,or,text}`, `aliases`, `owned_by`, `max_output_tokens`, `context_window`, capability flags, `zdr`, `created_at`, `header_timeout_s`, `disable_anthropic_native`). Structurally excludes `ehbp_upstream_url`, `ehbp_enabled`, `ehbp_inbound_token`, `api_key`, `base_url`, and `upstreams` via strict decoding. Every dynamic route requires a positive `routed_rate_card` row.
- Coordinator adds `gateway_policy.poll_interval_s` (`5..300`, default `20s`) background reload polling serialized with `SIGHUP`, persists a new `billing_config_snapshots` row when the effective routed rate card digest changes, and threads `public_model_ids` overlay through billing/key-budget/rate-card/funnel/routedbilling lookups (persisting immutable canonical IDs for overlay-only `allowed_models` entries).
- Gateway adds optional `router_backend.relay_base_url` (bare `scheme://host` origin) and `router_backend.relay_api_key` (`env:VAR` supported) to hydrate dynamic `relay_routes` strictly in memory with origin-bound credentials (`MALIBU_RELAY_API_KEY` fallback only when origin is verified Relay), validates and swaps routes atomically with `runtimePolicy` under `reloadMu`, fails closed on sealed TEE route collisions or `public_model_ids` targeting sealed routes, preserves unfiltered dynamic route descriptors across snapshot reloads for dual-run cutover, threads `RuntimePolicy` overlay through all lookup paths, and reports `relay_routes_count` on `GET /admin/policy`.

**Change log v0.9.192 (2026-12-25, Related: MalibuAI/malibu-core#18):** §5.4.7. With `features.ehbp.tee_sealed_only` on, a model is TEE-only when its requested name, id or an alias ends in `-tee` (any case), or when it is TEE-routed (`ehbp_enabled` with an `ehbp_upstream_url`). Its `upstream_id` no longer counts: that is the backend's own model name, and a backend may call a model `-TEE` while the route is a plain, non-TEE product, which was refused with `ehbp_required` although it has no TEE route. Supersedes the "`upstream_id`" in the v0.9.155 entry.

**Change log v0.9.191 (2026-12-24):** Routed omitted `max_tokens` default (`SPEC-006-R030` items 3 and 4, §5.4). A plaintext routed request that names no output limit no longer gets the model's full output ceiling.

- **Knob:** new `router_backend.default_omitted_max_output_tokens` (default `16384`, `0` = default, at most `262144`; set it to `262144` to keep the full ceiling). An older gateway refuses to start with the new key; remove it before rolling back. Unset needs no config change.
- **Plaintext routed lane:** when Chat Completions omits both `max_tokens` and `max_completion_tokens` (absent or `null`), or Responses omits `max_output_tokens`, on a model with a configured `max_output_tokens`, the request's output cap is `min(default_omitted_max_output_tokens, ceiling)`, where the ceiling is the value the gateway resolved before (the one `/v1/models` advertises). That one value is the upstream output cap (`max_completion_tokens` in the rebuilt body) and the admit's `max_output_tokens_bound`, so the hold is never below what the upstream may generate. `/v1/messages` requires `max_tokens` and is unchanged. A model without a configured `max_output_tokens` (including one limited only by `limits.model_max_output_tokens` or the discovery default) keeps the ceiling.
- **Why a routed-only knob:** §5.4's omitted default (`limits.max_tokens_per_request`) sizes a quota reservation on the coordinator path; on the routed lane the same value is a prepaid credit hold priced at the routed model's rate, so routed models get their own, lower default. §5.4 now says so.
- **EHBP routed lane: unchanged.** Without `X-Malibu-Max-Tokens` the lane keeps its previous cap (the ceiling, lowered to `limits.max_tokens_per_request` as before). The gateway cannot read the sealed body, so it cannot tell an omitted limit from an explicit body `max_tokens`, which tee-router would clamp to the header value; applying the default there would silently cut explicit limits. The hold bound and the cap sent to tee-router remain one value.
- **Unchanged:** `/v1/models` `max_output_tokens` (top level and `capabilities`); an explicit client limit up to the ceiling is honoured as before, above it is clamped as before; the balance-clamp retry, offline admit, Unlimited fair-use reservation and routed close all size from `max_output_tokens_bound`, so an omitted plaintext request on a high-ceiling model now reserves less and no longer trips the offline per-hold cap on the ceiling alone.

**Change log v0.9.190 (2026-12-24):** Large inference uploads (#537). A buyer's upload of a large request body no longer fails with `408` `request_body_timeout` only because it took longer than the gateway's flat `60s` `http.Server.ReadTimeout`.

- **Read deadline:** on `/v1/chat/completions`, `/v1/responses`, `/v1/messages` and `/v1/messages/count_tokens`, once the caller is authenticated with an API key or a wallet session, the body read follows the upload: each read that returns bytes moves the connection's read deadline to `60s` from then, never past `300s` from the start of the body read. On all four it is also never past the SPEC-019 admission budget (`timeouts.coordinator_admission_seconds`, default `120s`, body read included) less `20s` left for parsing and admission: about `100s` by default. The cap is counted on the same clock as the admission phase itself, which starts when the gateway handler starts (SPEC-019's "first byte of the request"; after headers are read, and after any switch-hold wait); count_tokens, which has no admission phase, counts from its own handler start. An upload that keeps sending is read to its end; one that sends nothing for `60s`, or is still sending at its ceiling, gets `408` `request_body_timeout` rather than an admission timeout after the read. When the cap leaves less than `60s`, the read keeps the server deadline. SPEC-019's clock is unchanged; raising `coordinator_admission_seconds` raises the chat upload ceiling, up to `300s`. Demo tokens, unauthenticated requests and every other route keep the server deadlines unchanged (`ReadHeaderTimeout: 10s`, `ReadTimeout: 60s` from the start of the request), as do the media routes with their own per-route deadlines. A body the switch hold already read in full is read as before.
- **Retry signal:** every gateway `408` `request_body_timeout` (OpenAI and Anthropic error shapes) now also carries `X-Should-Retry: true`, next to `Retry-After: 1`, `Connection: close` and `retryable: true`, so SDKs and agent harnesses send the request again instead of ending the session. `error.type` stays `invalid_request_error`, unchanged for clients that already match on it; the OpenAI and Anthropic SDKs retry a `408` by status and honour `X-Should-Retry`.

**Change log v0.9.189 (2026-12-24):** Adds `POST /v1/plans/unlimited/resume`, proxied to the coordinator route of SPEC-005 v0.6.82 (Appendix I.11) with the same authentication and 10 requests/min per account limit as `POST /v1/plans/unlimited/cancel`. It turns renewal back on for a card subscription set to end at its period end.

**Change log v0.9.188 (2026-12-24):** Gateway memory budgets and visibility. No change for a request that fits.

- **Request-body budget:** new `limits.inflight_request_body_bytes` (default `201326592`, 192 MiB; at least `limits.request_body_bytes`, at most 16 GiB) bounds the request-body bytes that in-flight `/v1/chat/completions` requests hold together, including `/v1/responses` and `/v1/messages`, which pass the request to it. Those bodies stay in memory until the request ends; the per-request limit bounds one request, not their sum (256 routed slots at the 32 MiB body limit could hold 8 GiB). Bytes are charged as they arrive, never from a declared `Content-Length`, so a client that declares a large body and sends nothing holds nothing. A gzip body is charged at its decoded size, chunk by chunk as it is decoded, so decoding stops at the budget; while it is decoded the compressed bytes, still in memory, count too, and are returned once decoding ends. Once the gateway holds more than half the budget, a request gets no more while its account's other requests hold bytes and the account holds a quarter of the budget (all demo identities together count as one account), so one tenant cannot fill the budget; below half, no per-account share applies. Both limits count only what other requests hold: a request alone on the gateway always fits, and a single request is never stopped by its account's share, so a body within the per-request limit is never refused for good. A request whose next bytes do not fit is refused with `503` and the new retryable code `gateway_busy` (`type: server_error`, `Retry-After: 1`, `Connection: close`; Anthropic shape `overloaded_error`) and gives back what it held. Requests whose body is already read are never affected. The share of a chat body shrinks to its length once read and is returned when the request ends. `/v1/images/generations` and `/v1/images/edits` uploads, held for the whole job, have their own budget of a third of the setting (64 MiB by default) with the same rules, so long image jobs never take chat's room. Not counted: copies a request makes while it is translated or parsed, `/v1/messages/count_tokens`, and audio and video uploads. The routed slot queue's 256 MiB cap on queued bodies (v0.9.138) is now always within this budget, because queued bodies have already been read and charged; its per-account and per-waiter caps still apply.
- **Dedupe capture budget:** the id-less dedupe capture (up to 1 MiB of each winning response kept so an identical retry can be replayed) is bounded to 32 MiB across in-flight requests. A capture that does not fit stops exactly as an oversize response already does: the buyer gets the answer unchanged, and only the replay copy is skipped. A capture's share is returned when its request ends; what the dedupe cache then keeps stays under the cache's own 32 MiB bound.
- **Metrics** (`/metrics`, internal readers only): `gateway_request_body_budget_bytes`, `gateway_request_body_inflight_bytes`, `gateway_request_body_budget_refused_total`, `gateway_image_body_budget_bytes`, `gateway_image_body_inflight_bytes`, `gateway_image_body_budget_refused_total`, `gateway_dedupe_capture_inflight_bytes`, `gateway_dedupe_capture_budget_overflows_total`, and Go process memory: `go_memstats_alloc_bytes`, `go_memstats_heap_inuse_bytes`, `go_memstats_heap_idle_bytes`, `go_memstats_heap_released_bytes`, `go_memstats_heap_objects`, `go_memstats_sys_bytes`, `go_memstats_stack_inuse_bytes`, `go_memstats_next_gc_bytes`, `go_goroutines`, `go_gc_cycles_total`, `go_gc_pause_seconds_total`, `go_gc_last_pause_seconds`, `go_memlimit_bytes` (when `GOMEMLIMIT` is set) and `process_resident_memory_bytes` (Linux). The `go_memstats_*`, `go_goroutines` and `process_resident_memory_bytes` names are the Prometheus Go client's; the GC and memory-limit series are the gateway's own. The runtime snapshot is reused for one second.
- **Demand retention:** raw `demand_events` default retention drops from 72 to 24 hours (`storage.demand_retention_hours`, still `[1, 336]`). `/v1/usage` and `/admin/demand-latency` clamp to the retained window, so `7d` and `30d` now return at most two daily buckets unless an operator raises the key. Pruning is unchanged: 2,000-row batches with a pause between them, a time budget per pass, and a passive WAL checkpoint when the budget runs out, so the first passes after the change remove the older rows over several passes instead of in one long write.
- **TEE compose:** the public `caddy` service sets `GOMEMLIMIT: "256MiB"` in production, standby and staging (a soft limit; no `mem_limit` is set). `caddy-ops` (64 MiB), `gateway` (1024 MiB) and `tee-router` (900 MiB) are unchanged. This changes the compose hash of each app.

**Change log v0.9.187 (2026-12-24):** Amend SPEC-006-R026: the keepalive of a SPEC-049 privacy-class stream is a bare empty line on all three endpoints, never a `: keepalive` comment or an `event: ping` frame, and blank upstream lines reach that buyer as bare empty lines (SPEC-049 v0.11.1 §4.8). Strict privacy buyer clients refused the comment, so a privacy stream slower than one keepalive interval failed. Every other stream is unchanged. The gateway also never arms the Unlimited early SSE keepalive hold for a privacy-class or relay-blind request; the routed lane already refuses those.

**Change log v0.9.186 (2026-12-24):** `SPEC-006-R030` item 3, settlement journal: a recovery pass no longer reads the whole journal. No buyer-visible API change; which effects are re-driven, sealed or quarantined is unchanged.

- **Index:** the gateway reads its own journal once, when it opens it, into an in-memory index. Every record it appends (effects, seals, quarantines, and the records prune carries forward) and every segment it prunes then update the index. A recovery pass, a prune and the replication fence's journal status answer from it. An adopted peer journal is still opened, and so read once, on each peer sweep (before: read twice). Before every scan the index is checked against a directory listing (segment names and sizes; no segment is read). If a segment appeared, vanished or changed size, or a record could not be applied exactly, the gateway reads the directory again without holding the journal lock and swaps in the result only if the directory still matches it. Any record appended during such a read changes a size, so on a busy gateway the three reads usually fail and a fourth read holds the lock, so journal writes wait for that read (seconds for a journal of a few hundred MiB). Such rebuilds happen only after an outside change to the directory or a failed write. After a failed or short write, the partial line is cut off the segment; if that fails, the next record starts a new segment (a numbered name if the millisecond's name is taken), so an acknowledged record never merges on disk with a torn line. A full read of a directory (`gateway -journal-status`, and every rebuild) uses the same reduction, so both views give the same result.
- **Memory:** the index keeps every key of the retained journal, where its effect records are, and its seals and quarantines. The payload of an unsealed effect is kept in memory up to 64 MiB in all and dropped at the seal; past that budget a scan reads it from its segment. Measured heap per key: about 490 bytes for an effect and its seal, about 440 bytes for an unsealed effect past the payload budget; a test caps both at 640. At the 300,000/h common case below (about 370,000 requests retained, counting the margin and two segments) the index holds about 175 MiB. A journal at its cap holding only unsealed effects (sealing stalled for hours) needs about 0.5 GiB plus the 64 MiB payload budget, resident. Before, every pass briefly held about 2.5x the journal size (about 1.3 GB for a full journal). A scan still decodes every unsealed effect, as before, and a recovery pass keeps them for the pass: measured about 1,240 bytes allocated per unsealed record. Normally a few records are unsealed. During an outage backlog (offline admits stop at half the journal cap, about 600,000 records) a scan allocates about 0.7 GiB on top of the index. A journal at its cap holding only unsealed effects would need about 1.4 GiB per scan, more than the gateway's memory limit; that was already so before this version. Measured on a developer machine, a scan of a journal of 50,000 sealed routed requests takes about 44 µs and allocates about 5 KB; the full read took about 610 ms and allocated 363 MB.
- **Prune:** works from the index. Before removing a segment it writes again to the active segment every seal or quarantine in it whose key still has an effect record in any other segment, including one the same pass may remove next. So a key whose records are out of order (a duplicate effect record after its seal, or a clock that went back) never turns unsealed. Each segment is re-checked under the journal lock just before it is removed, so a quarantine written during the pass still keeps it.
- **Retention:** `settlement.journal_retention_hours` defaults to `1` (was `6`). Recovery prunes a sealed segment 5 minutes after the retention, so a written ambiguous-admit cancel (which keeps its request id from offline admit after a restart) outlives the 3,600 s id-less dedupe window by the same margin as the in-memory block (65 minutes). The planning load is now 300,000 routed requests an hour. A routed request journals 679 bytes in the common case (dispatch effect and its seal, identifiers at their maximum lengths) and 2,007 bytes in the worst case. At the 300,000/h common case that is 194 MiB/h, so the retained journal (retention, margin and two segments) is 242 MiB. At 100,000/h worst case it is 191 MiB/h and 239 MiB retained. Both are under half of the unchanged 512 MiB cap. With the old 6 h default the common case at 300,000/h would have filled the cap. If nothing could be pruned, the cap holds about 2.6 hours of common-case records at 300,000/h.
- **Metrics:** `/metrics` adds `gateway_settlement_journal_index_rebuilds_total` (reads of the directory that replaced the index, `0` in normal operation; the read at open is not counted) and `gateway_settlement_journal_index_keys` (keys in the index at the last scan, including keys with only a seal or quarantine).

**Change log v0.9.185 (2026-12-24):** New `SPEC-006-R043`: gated keys. Device sign-in with the client name `malibu-iphone` mints a key that starts with `mp_gatedkey1` and may call only sealed chat to a code-constant list of tee-router models, `GET /v1/models`, `GET /v1/balance`, `GET /v1/plans/me` and the revoke route for itself. Ordinary keys never start with the marker. Gated requests write no demand telemetry, are capped per account, and get tee-router's own refusals with their codes. A listed model, for any key, is served only by the tee-router listener.

**Change log v0.9.184 (2026-12-23):** `SPEC-006-R030` item 3, offline admit (the gateway side of SPEC-005 v0.6.81): routed requests keep being served through a coordinator outage of minutes.

- **Classes:** Unlimited (fast lane, bounded by the coordinator's fair-use headroom), free access (bounded by the daily requests left), wholesale (member rates) and long-context requests (priced with the coordinator's prefill tiers) are admitted offline, from admit answers with `offline_admit_version >= 2`; a coordinator before v2 keeps the v0.9.150 behaviour. A bound above the coordinator's `late_admit_max_credits` is refused.
- **Drain:** offline replay has its own pacing (`router_backend.offline_admit.recovery_batch_limit` 2000, `recovery_concurrency` 4, `recovery_max_per_second` 50), probes with one late admit, stops at the first unavailable answer and starts the next pass 1 s after the last while a backlog drains (about 45 records per second per gateway). `max_open_holds_per_account` defaults to 500 (was 50) and `max_open_holds_total` to 50000 (was 5000).
- **Outage dispatch:** with offline admit on, a routed model keeps routed dispatch when `/poolz` has no recent answer because the coordinator looks down (failed dial, refused connection, timeout or `5xx`), and a routed admit stops paying the coordinator retry budget once the coordinator is known down.
- **Orphaned holds:** every first routed or EHBP admit carries a gateway `hold_id`, also with offline admit off; an ambiguous first admit (transport error other than a failed dial, or `5xx`) that is not admitted offline journals a zero cancel of that hold, so a hold the coordinator committed is closed at zero rather than reaped at its bound; that request id is then never admitted offline.
- **Metrics:** `gateway_routed_offline_class_units{class}`, `gateway_routed_offline_replay_pending`, `gateway_routed_offline_replay_rate_hz`, `gateway_routed_offline_replay_passes_stopped_total{reason}`.

**Change log v0.9.183 (2026-12-23):** With the automatic role, a handoff no longer waits for running answers. They end on the gateway where they began, and what they still read and write runs on the new primary's databases.

- **Answers:** requests to `/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/images/{generations,edits}`, `/v1/audio/{speech,transcriptions}`, `/v1/swarm/completions`, `/v1/swarm/batch/completions` and `/v1/videos`. A fence still waits for all other requests, for background writers and for the end of realtime sessions.
- **When:** only if the standby's `GET /peer/v1/databases` has the same `answers` value, which names all the store calls and their shapes. Otherwise the fence waits for the answers as in v0.9.182 and says so in `warnings`.
- **Handoff:** the last step of the fence closes the database for writes, in SQLite too. From then on an answer's writes wait, for at most about 90 s, and its text goes on to the buyer. The calls that keep the hold of an answer whose charge is unknown wait for up to 15 min, because no journal has them. Once the peer serves a newer generation, every store call of an answer goes to `POST /peer/v1/answers` on its peer listener. A call has an id and is repeated until it is answered, and the peer runs it once. It takes a fixed list of calls, only for the same database identity and the same `answers` value, only with the peer key and only while it serves. If the new primary restarts, a call whose answer was lost can reach a process that does not know its id. A settlement is then idempotent by request, as for a repeat from the settlement journal; a new reservation can fail as existing already, which refuses that step of the request; and the spend of a seller offer can count twice. A call that finds no primary in time fails like a failed database, and the settlement journal keeps its effect.
- **Counters:** `in_flight` and the journal counters in `GET /peer/v1/databases` leave out the answers and their unsettled effects. The status has `running_answers` and `answers_go_on`. A quarantined, malformed or torn journal record still refuses the fence.
- **Unfence:** opens the database again, and the waiting writes run here. Once this gateway saw the peer serve, an unfence is refused with `409 replication_superseded`, also with `force`. After an undone handoff a waiting write runs even if its own time limit passed meanwhile. No request and no background writer starts before the databases are open.
- **demote-reset:** waits until the last answer and forward ended (at most 3720 s), settles what is left in the journal on the peer (at most 15 min; a failure leaves the databases, and the call can be repeated), tells the peer to release the reservations that are left, and removes the databases. After 20 s, and to a second call while it runs, it answers `202` with `demote_running: true` and `running_answers`. This replaces the limit of 55 s in v0.9.182. The public listener's grace period is 3720 s; a container stop still ends after 60 s.
- **Owners:** each gateway of an automatic pair marks its reservations with a random name of its own, kept in `<gateway db>.pair-owner`, so that a start releases only its own orphans. A standby that is promoted without the final pass while the former primary does not answer releases the former primary's reservations at its first start.
- **Held gateway:** one that restarted after such a handoff, while the peer serves newer databases, settles its journal on the peer by itself. `answers_pending` in its status is `true` until that is done, and `answers_pending_reason` says what it waits for. Until then a demote-reset is refused with `409 replication_answers_pending`, unless `accept_pending_journal` is set. An unfence or demote-reset call stops the attempt.
- **Front door:** the supervisor of `docker-compose.prod.yaml` opens the public listener again as soon as the gateway is the primary again, also when a client still holds a connection of the old listener.

**Change log v0.9.182 (2026-12-23):** With the automatic role, buyer requests that arrive during a handoff wait and then go to the new primary, instead of getting `503 replication_fenced`. The other roles keep the 503.

- **Hold:** from the fence on, a primary whose peer answers as a standby and says `forwards: true` in `GET /peer/v1/databases` holds new requests for the drain timeout plus 20 s, at most 65 s. It asks at most twice, right before the fence; without that answer nothing is held (a standby before this version never gives it) and the fence response says so in `warnings`. Bounds: 512 requests, 32 MiB for one body, 128 MiB for all bodies, in memory; for one client (an IPv4 address or an IPv6 /64) 128 requests and 64 MiB. Not held either: headers above 64 KiB, and a body that is not complete within 10 s of its arrival. A relay-blind request waits at most 20 s, because its route reservation ends after 30 s. Past a bound, at the end of that time and at shutdown the answer is today's `503 replication_fenced` with `Retry-After`. A held request is not in flight, was not authenticated and touches no database; a client that leaves frees its place. Not held: `/admin/*`, internal and operational routes, and requests to upgrade the connection.
- **Undone handoff:** an unfence serves the held requests on this gateway, once the peer was asked for the second time. If the peer took over by then, they stay held and are forwarded.
- **Forward:** once the peer is a newer primary of the same databases and reports `serving` in `GET /peer/v1/databases`, held and later requests go to `/peer/v1/forward/<path>` on its peer listener, at most 1024 at a time and 256 for one client, and the answers are streamed back. That path needs the peer key, serves buyer routes only and only while the gateway serves, and takes the client address from `X-Malibu-Peer-Client-IP`, which counts nowhere else. A forwarded request is never held or forwarded again. A peer that does not serve answers `503 replication_fenced` there.
- **At most once:** a request is sent again only while no connection to the peer was made. When the connection breaks later, the answer is `502 replication_forward_failed` with `retryable: false` and `X-Should-Retry: false`, because the request may have been processed. A body that the client did not send whole gets the usual body-read error instead.
- **demote-reset:** after the front door closed, it waits up to 55 s for running forwards before the databases close. New forwards are refused from then on.
- **Shutdown:** a primary waits for forwarded requests as for its own, within the same shutdown budget, before it closes the peer listener, the journal and the databases.
- **Limit:** the drain still waits for running answers, and held requests wait with it.
- **Status:** `hold` and `demote_running` in `GET /admin/replication/status` of a primary with the automatic role.

**Change log v0.9.181 (2026-12-23, Related: MalibuAI/malibu-core#511):** `SPEC-006-R030` items 3, 4 and 5: large uploads to a routed backend no longer share TCP connections, and a backend's `408` is a transient failure.

- **HTTP/1.1 pool:** requests to routed chat backends (plaintext and EHBP) use HTTP/1.1 keep-alive connections, one per request in flight (two while a hedged pair runs). Idle connections are kept for 50 s, at most 256 per host and 512 in all for each transport; the end of a stream is read (at most 4 KiB and 50 ms) so that its connection can be used again. Coordinator, media, support and tee-router outbound connections are unchanged.
- **Backend `408`:** it used to reach the buyer as a permanent `408` `invalid_request_error`. It now fails over to the next upstream; when no later upstream is usable, the same one gets the request once more. A connection that breaks before the request body is fully sent is treated the same way, because a backend that answers `408` and closes at once often shows up like that. If the last attempt fails so, the buyer gets `502` `routed_backend_unavailable`, `retryable: true`. A backend `408` on a sealed request is not retried by the gateway and gets the same `502`. The gateway's own `408` `request_body_timeout` for a buyer's slow upload, and backend `400`, `413`, `415`, `422` and `context_length_exceeded`, are unchanged. A rejection that a backend sends during the upload can be lost when it closes the connection at once; it then counts as a broken upload.
- **Compressed uploads (off by default):** `router_backend.relay_request_gzip: true` sends plaintext chat bodies of 64 KiB to 32 MiB to relay targets (`/_relay/` base URLs) with `Content-Encoding: gzip`. Turn it on only when every relay decodes it. Earlier versions refuse the key, so remove it before a rollback.
- **Metrics:** `gateway_routed_upload_timeouts_total` (plaintext backend `408`s and broken uploads), `gateway_routed_upload_retries_total` (extra attempts at the same upstream) and `gateway_routed_request_gzip_total{outcome}` (`applied`, `busy`, `no_gain`), next to the routed slot series.

**Change log v0.9.180 (2026-12-23):** Two replicated gateways can swap roles without a deploy. Opt-in: only `MACPROVIDER_GATEWAY_REPLICATION_ROLE=auto` turns it on. For the roles `primary` and `standby`, these entries below also apply: preparation, repeated fence, final pass, the seller ledger check and the `/internal/front-door` route.

- **Automatic role:** `auto` needs both the peer listener and the peer URL, and `MACPROVIDER_GATEWAY_STANDBY_LISTEN`, which may be the buyer address. The databases on disk decide the role at start: a verified primary identity starts a primary, a replica marker or no database a standby. After a promotion the standby process goes on as the primary by itself; after a demote-reset the process ends, and the container runtime starts it again as a standby.
- **Handover record:** a primary writes `<gateway db>.handover` next to its database when a fence is complete and removes it with an unfence. After a restart, a gateway with a record, or whose peer serves newer or the same databases, is `held`: it opens no database and no buyer route until an operator decides; what the peer reports later never starts it. A standby removes a record left from former databases. It answers `GET /admin/replication/status` (`role: held` with a `reason`), `unfence` and `demote-reset` on the control listener. A peer that does not answer keeps no gateway without a record from serving.
- **Checks with the peer:** a demote-reset is refused unless the peer serves a newer generation of the same databases; a fence when the peer answers as anything but a standby (no answer refuses `prepare_only` and is a warning on a fence); an unfence once the peer took over. An unfence further needs a peer that says it is a standby; one whose promotion was asked for says `promoting`, and after a `conflict` no answer is enough. `force: true` in the body goes on without that, but never while the peer serves or has taken over. The peer is asked again after an unfence; if it took over meanwhile, the primary fences again. A held gateway whose serving peer has no newer generation is demoted only with `force: true`.
- **Before the buyer listener opens:** a starting primary asks the peer once more, after its own peer listener is up, and stops if the peer serves.
- **Empty volume:** a standby writes nothing before a primary offers the database, so the volume can still be imported into.
- **Front door:** `GET /internal/front-door` answers `closed` from the moment a demote-reset begins and on a standby or held gateway, otherwise `open`. A supervisor of the public listener opens it on `/readyz` and closes it on `closed` only. A demote-reset waits up to 5 s until `closed` was read. The route is internal and not for the public origin.
- **Preparation:** `POST /admin/replication/fence` with `prepare_only: true` hashes the databases while the primary serves, and does not fence. The full hash of an earlier fence preparation is reused only while every change since is tracked.
- **Repeated fence:** a fence call on a primary that is already fenced and drained answers 200 and changes nothing.
- **Final pass:** the final pass of `POST /admin/replication/promote` goes on from what the running standby has verified (its whole copy read at most 20 min ago, and the file untouched since) and asks for the last changes only. `-sync-final` still reads the whole copy.
- **Seller marketplace:** the startup check of the seller ledger is tried up to four times within its 10 s.
- **Status:** `automatic_role: true` in `GET /admin/replication/status` of a gateway with the automatic role. `scripts/ops/gateway-roll.sh --mode switch` requires it on both and runs the whole swap; until the standby is promoted, a failure unfences the primary again. When it is unknown whether the promotion happened, the primary stays fenced and the script says what to check.

**Change log v0.9.179 (2026-12-23):** Amend §5.4 gateway request caps and SPEC-006-R036. A `limits.model_shared_concurrency` entry may also limit how many of its shared places long prompts hold (`long_prompt_tokens`, `long_prompt_max_in_flight`). Off unless configured.

- **Why:** a long prompt occupies a provider slot for much longer than a short one, so a few accounts sending long prompts could keep short requests out of a model.
- **Signed policy:** both fields are optional in the runtime policy. An omitted field keeps the measured value for that model. A gateway or coordinator older than this version rejects a policy that contains them; a coordinator then does not start, and a restarted gateway runs on measured values only. Upgrade both before signing such a policy, and before rolling either back publish a higher policy version without the fields.

**Change log v0.9.178 (2026-12-22):** A replication primary checkpoints the gateway database's WAL on a connection of its own instead of the single write connection. Buyer behavior, gateways without a replication role and the seller database are unchanged.

- **Why:** the commit that takes the WAL past `wal_autocheckpoint` copies the pages back and fsyncs the database while it holds the write connection, so on a slow disk every other writer and `/healthz` wait for it.
- **Background checkpointer:** a second after its last look it asks SQLite how many WAL frames there are and how many are copied (`PRAGMA wal_checkpoint(NOOP)`, which copies nothing). From 4000 frames (about 16 MiB at 4 KiB pages, the former threshold of the write connection) and with frames left to copy, it runs a `PASSIVE` checkpoint, at most ten in a row, because commits during one leave a tail and the WAL restarts only after one without a tail. No pass holds the write connection. `PASSIVE` never waits for the writer or a reader and takes no lock they wait for. The disk is still shared, so its fsyncs can still slow reads and commits.
- **Page tracking:** the replication source reads new WAL frames right before every such checkpoint. A pass runs only while frames are left to copy, and until they are copied the WAL cannot restart, so it restarts at most once between two reads unless the write connection checkpoints as well.
- **Write connection:** while the checkpointer works, commits checkpoint by themselves only at 65536 frames (about 256 MiB), so a replication snapshot that closes over a long WAL leaves the copying to the checkpointer. After three failures in a row (errors or panics) the write connection gets its 4000 frames back, and the checkpointer tries on until a pass succeeds. `wal_autocheckpoint` is now limited to 65536 pages and also applies to a write connection opened later; before, a replaced connection fell back to SQLite's 1000.
- **Hung pass:** nothing else can checkpoint while a pass runs. When one has run for a minute and the WAL has 65536 frames, writes wait until it ends (`limitWAL` in `gateway_db_write_hold_*`).
- **Remaining limits:** an open read snapshot still keeps the WAL from restarting, whatever its length. When the write connection does checkpoint, after a hand-back or at 65536 frames, that one commit copies and syncs all that is left, which can take longer than a checkpoint at 4000 frames did. A restart cuts the WAL file to `journal_size_limit`, and page tracking is lost as `cut` when the WAL was longer. The write connection's limit is therefore 64 MiB or a quarter more than its checkpoint threshold (about 320 MiB while the checkpointer works), so the file can keep that size on disk. A replication pass that holds its snapshot while more than that is written still loses tracking, and the WAL grows as long as the snapshot is open. A tracking that was lost starts again once the WAL holds less than 64 MiB.
- **Retention prune:** while the checkpointer works, the prune no longer checkpoints on the write connection. It has the checkpointer copy the whole WAL, whatever its length.
- **Configuration:** `storage.background_wal_checkpoint` (default `true`). `false` leaves all checkpoints to the write connection at 4000 frames. It has no effect without a replication role. Earlier versions refuse the key, so remove it before a rollback.
- **Lifecycle:** it stops, and its connection closes, before the store closes, at shutdown and in a demotion. A close that takes a second or longer is logged; it copies what is left in the WAL. If it cannot start, the write connection checkpoints at 4000 pages as before.
- **Metrics:** next to `gateway_db_write_hold_*`, on a replication primary only: `gateway_db_wal_checkpoint_active` (0 while the write connection has its 4000 frames back), `gateway_db_wal_checkpoint_runs_total`, `_busy_total` (refused because another connection was checkpointing; not a run), `_failures_total`, `_elsewhere_total` (checkpoints of another connection that a look noticed), `_last_seconds`, `_max_seconds` and `_last_complete_timestamp_seconds`; `gateway_db_wal_frames`, `gateway_db_wal_copied_frames` and `gateway_db_wal_bytes` (the file size, which stays when the WAL restarts). Failures in a row are logged once a minute.

**Change log v0.9.177 (2026-12-22):** New `SPEC-006-R042`: the gateway's operator routes take one of three keys from a new `admin` config block, each with its own scope: `admin.operator_key` for the general `/admin/*` routes and the operator branch of buyer routes, `admin.replication_key` for replication control (fence, unfence, demote-reset, standby promote) and `GET /admin/replication/status`, and `admin.read_key` for `GET` on the status and metrics routes. A set key holds at least 32 bytes and all keys differ from each other and from `coordinator.operator_key`, or the gateway does not start. `admin.accept_legacy_operator_key` (default `true` in this release) keeps `coordinator.operator_key` accepted on every operator route; with `false` it is only the credential the gateway presents to the coordinator. `/metrics` (internal readers) adds `gateway_admin_auth_failures_total{class}`, `gateway_admin_legacy_key_accepted_total{class}` and `gateway_admin_legacy_key_enabled`. In the TEE production deployment the public origin forwards only `/admin/tickets`, `/admin/tickets/*` and `GET` on three read routes and `/admin/seller/analytics`; every other `/admin/*` path is served on the instance origin only. Buyer routes are unchanged.

**Change log v0.9.176 (2026-12-22):** Standby replication keeps up with a steadily written primary. Off by default; the wire protocol, buyer behavior and non-replicated gateways are unchanged, and older and newer peers work together.

- **Tracking across WAL restarts:** between passes the primary reads new WAL frames every 2 s, without a database connection or lock, and collects the changed pages. One WAL restart between two reads is followed when the header is exactly one restart later and the last frame read is still in the file, which proves that the rest of the old WAL is intact. Anything else (two restarts, an overwritten or cut file, a failed read) drops the tracking, and the next pass that is not deferred by a rest hashes everything, as before. Any completed checkpoint lets the next commit restart the WAL, so frequent checkpoints can lose tracking at any write rate. `wal_autocheckpoint` is limited to 8192 pages.
- **Page reads:** page ranges are read by one `sqlite_dbpage` lookup per page. A range condition made SQLite walk every page number of the database for each range.
- **Rest policy:** an incremental pass of any width runs inside a full hash's rest and rests by its own cost. Hashing rests `HashRest` times its length. The rest of the time a read snapshot is open, mostly streaming to the standby, rests its own length, because an open snapshot keeps the WAL from restarting. An incremental pass under 250 ms that touched at most 10% of the blocks earns no rest, and a failed full hash rests like a finished one. Full hashes and incremental passes have separate hashing budgets of `1/(1+HashRest)` of the time (10%), about 20% together. One rest is at most 5 min after a full hash and 2 min after an incremental pass, so a full hash over about 33 s and an incremental one over about 13 s take more than their share. The `> 50%` and `> 10%` dirty-block limits of v0.9.165 are gone.
- **Periodic check:** an hour after the last full hash the primary hashes the whole database again, also when nothing was written, and compares the result with the tracked pages in the same snapshot. A difference means a change was missed; it is counted, logged and repaired.
- **Handoff:** `POST /admin/replication/fence` first makes sure that every database was hashed in full within 5 min, while traffic is still served (at most 120 s). If that fails the primary is not fenced and the answer is `409` `replication_fence_prepare_failed`. The tracked pages stay in use, but a retry hashes an unfinished database from its start. `skip_full_hash: true` in the request (`gateway-roll.sh --skip-full-hash`) fences without the hash and is logged; use it when the hash cannot finish in time, for example on a slow disk. The answer then has `warnings` for each database whose changed pages are not tracked, because the final pass hashes it while traffic is stopped. A primary that is already fenced skips this step.
- **Metrics:** next to the existing primary replication series, `gateway_replication_source_tracking`, `gateway_replication_source_tracking_lost_total{reason}` (`restart`, `overwritten`, `cut`, `too_large`, `read_error`, `geometry`, `pass_failed`), `gateway_replication_source_hash_mismatches_total`, `gateway_replication_source_snapshot_open_seconds` and `gateway_replication_source_snapshot_open_max_seconds`. Each loss is logged once.

**Change log v0.9.175 (2026-12-22):** Periodic settlement work uses the single database write connection less, and its steps are timed. No buyer API or settlement outcome changes.

- **Reads off the write connection:** the periodic SPEC-022 reconciler lists due holds and counts its backlog through the read-only handle. Each hold is still re-checked as active and held inside its own write transaction before anything acts on it. The stale wallet-session claim pass first probes `wallet_session_replays(state, updated_at)` and takes no write lock when no stale claim holds an active reservation. When one does, a partial index on active wallet reservations and a lookup driven by the stale claims keep the refund from reading either reservation table whole.
- **Staggered loops:** journal recovery, the reconciler and the dead-peer sweep tick a third of the shorter configured interval apart instead of together; the spacing holds when the intervals are equal or multiples of each other. Their startup passes and their order are unchanged. The first periodic tick comes between half an interval and one and a half intervals after the loop's startup pass ends.
- **Step timings:** `/admin/metrics` adds `gateway_background_step_last_seconds` and `gateway_background_step_max_seconds` with a fixed `step` label (`journal_scan`, `stale_dispatch_arms`, `stale_claims`, `journal_prune`, `list_due_holds`, `reconcile_holds`, `backlog_stats`, `peer_sweep`), shown only where the other operator-only series are. Durations include waits for a database connection. A reconcile pass an operator starts is timed too.
- **Write connection holds:** the same internal readers see `gateway_db_write_hold_max_seconds` (`phase` `begin`, `body` or `end`), `gateway_db_write_hold_seconds_total` and `gateway_db_write_hold_slow_total` (500 ms or longer), by store operation, for `BEGIN IMMEDIATE` transactions, the demand-event batch insert and the prune's WAL checkpoint. Waiting for the connection is not counted. `begin` includes a wait for another process's SQLite write lock, also when it fails (for the batch insert that wait shows in `body`), and `end` includes a WAL checkpoint the commit runs. Other single statements and `database/sql` transactions, such as API-key changes, are not measured.

**Change log v0.9.174 (2026-12-22):** `/healthz` waits up to 4 s, not 1 s, for the single database write connection before it answers `503` `unavailable`, so a prune batch or WAL checkpoint that holds the connection for a second or two no longer reads as an outage. A `200` still means that the connection answered; as before, it does not prove that writes succeed when another process holds SQLite's write lock. At most one ping at a time is queued for the connection; concurrent checks share it. `/metrics` (internal readers) adds `gateway_db_write_probe_busy_total`, `gateway_db_write_conn_waits_total` and `gateway_db_write_conn_wait_seconds_total`. `/readyz` is unchanged.

**Change log v0.9.173 (2026-12-22, Related: MalibuAI/malibu-core#424):** SPEC-006-R029: `POST /v1/swarm/completions` and `POST /v1/swarm/batch/completions` answer `400` `unsupported_parameter` for a non-empty `provider`, at the top level or on an agent, before any seat runs. It used to be dropped silently, as on the chat endpoints before v0.9.171.

**Change log v0.9.172 (2026-12-22, Related: MalibuAI/malibu-core#419):** Gateway error codes and messages no longer name the coordinator. `503 coordinator_unavailable` becomes `503 service_unavailable` with one shared message, still `retryable: true` with `Retry-After`; the status is unchanged. On the EHBP attestation and upstream-evidence endpoints `error.type` also changes, from `api_error` to `service_unavailable`. The `502` codes `coordinator_models_error`, `coordinator_rate_card_error`, `coordinator_receipt_error`, `coordinator_stats_error` and `coordinator_sticky_error` become `models_error`, `rate_card_error`, `receipt_error`, `stats_error` and `sticky_error`, classified as before. Clients that match the old codes must switch.

**Change log v0.9.171 (2026-12-22, Related: MalibuAI/malibu-core#424):** §5.4.6 item 5: a non-empty top-level `provider` field on `/v1/chat/completions`, `/v1/responses` and `/v1/messages` is `400` `unsupported_parameter`, before any reservation, dispatch or charge. It used to be dropped silently, so a constraint such as `{"data_collection":"deny"}` looked accepted. On `/v1/messages` this is the one exception to ignoring unknown top-level keys (§5.4a).

**Change log v0.9.198 (2026-12-26):** `POST /v1/auth/apple/exchange`, `POST /v1/auth/email/verify`, and `POST /auth/handoff/exchange` include optional `"email"` in `200 OK` JSON responses (resolved via `PrimaryAccountEmail`: `google > email > apple > github`, oldest first; omitted when empty or matching `@users.noreply.github.com`).

**Change log v0.9.170 (2026-12-22):** Add `SPEC-006-R041` and §5.15, routed voice: `POST /v1/audio/speech` (per input character), `POST /v1/audio/transcriptions` (per second of audio) and the WebSocket `GET /v1/realtime` (per session second), served by the operator-configured `router_backend.audio_models` and billed on the media lane (SPEC-005 §2.1e item 12). `GET /v1/models` gains the modalities `speech`, `transcription` and `realtime`; the media rate card gains `audio` rows; `GET /v1/activity` accepts the three kinds. New codes: `audio_model_not_found`, `audio_request_rejected`, `audio_upstream_error`, `audio_upstream_timeout`, `websocket_required`. With no `audio_models` configured the voice routes serve nothing (`404` `audio_model_not_found`).

**Change log v0.9.169 (2026-12-22):** `POST /v1/plans/unlimited/checkout` forwards the gateway-derived buyer IP (`s.clientIP(r)`, canonicalized without zone suffix, unmapped IPv4-mapped IPv6) as `X-MacProvider-Buyer-IP` on its own upstream request only on that route (caller-supplied copies are ignored). The coordinator stores and forwards `client_ip` exclusively when `marketing_consent` is true and `webhook.PublicAddr` holds (see SPEC-005 v0.6.72).

**Change log v0.9.168 (2026-12-22):** `POST /auth/handoff/exchange` returns additive boolean `is_new_account` (persisted on `oauth_handoffs`, matching wallet verify). `POST /v1/plans/unlimited/checkout` forwards the buyer's trimmed `User-Agent` header (invalid UTF-8 stripped, truncated on a rune boundary to 512 bytes) only on that route; attribution persistence and webhook dispatch follow in Parts 2–3.

**Change log v0.9.167 (2026-12-22):** TEE production and standby compose alignment for primary/standby promotion (`#188` item 2, phase 4b); no Go code or non-replicated buyer API changes.

- **Shared volume naming:** `deploy/tee/docker-compose.prod.yaml` and `deploy/tee/docker-compose.standby.yaml` both declare explicit volume names `malibu-tee-prod_gateway-data` (for `gateway-data`) and `malibu-tee-prod_caddy-data-v2` (for `caddy-data`) so promoting a standby CVM onto the prod compose file reuses the replicated database and C1 certificate volumes directly.
- **Non-root prod Caddy & C1 ownership:** Prod `caddy` runs as `65532:65532` with `XDG_DATA_HOME: /var/lib/malibu-caddy-data`, binds internal `https_port 8443` (`servers :8443`, `@@TLS_DOMAIN@@:8443`, explicit `alt_tlsalpn_port 8443` in `issuer acme`) with Docker port mapping `"443:8443"` (preserving external TLS-ALPN-01 and `phala.prod.toml`), and mounts `caddy-data:/var/lib/malibu-caddy-data` alongside prod `gateway` (which seeds `malibu-tee-prod_caddy-data-v2` with `65532:65532` `0700` dirs from `Dockerfile.gateway`). `config-init` writes `caddy-mtls` client credentials with mode `0444` for non-root Caddy (its sole runtime consumer, mounted read-only).
- **Primary replication compose & image repin:** `docker-compose.prod.yaml` wires `peer-key-init`, tmpfs `peer-key` pinned on `netns`, and literal primary env vars (`MACPROVIDER_GATEWAY_REPLICATION_ROLE=primary`, `MACPROVIDER_GATEWAY_PEER_LISTEN=0.0.0.0:9444`, `MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE=/run/malibu-peer/seed`, `MACPROVIDER_GATEWAY_CADDY_DATA_DIR=/var/lib/malibu-caddy-data`). All three TEE compose files (`staging`, `prod`, `standby`) are repinned to the published `0bd86eeabe1bfb2c92469d632afcb6ddc87fdd0e` build (`image-inputs-id: 64691fa7c89421620f27d898513a3fd3434cb9f0bdb2b3be55436b64ad93e39d`). `scripts/check_tee_compose.py` enforces shared volume names, `peer-key-init`/`peer-key` invariants, cross-service `caddy-mtls`/`dstack.sock`/`peer-key`/`gateway-data` mount isolation across prod and standby, and refreshed `PROD_CANONICAL_SHA256` / `STANDBY_CANONICAL_SHA256`. `deploy/tee/README.md` records the standby promotion sequence (stop follower before `-sync-final` and `-promote`, check all four journal counters, `/usr/local/bin/malibu-gateway`, standby->prod env diff including empty `DB_IMPORT_*`, internal-only `/readyz`, and clearing the former primary's DB/marker files before re-joining as standby) and replicated-primary upgrade rules.

**Change log v0.9.166 (2026-12-21):** Standby-to-primary promotion engine, primary fenced final-pass mode, `-sync-final`, and pair-atomic C1 certificate directory swap (`#188` item 2, phase 4a). Replication remains off by default; non-replicated buyer behavior is unchanged.

- **Promotion engine (`replica.Promote`, `replica.PromoteBatch`, `-promote`, `-promote-dry-run`, `-promote-min-generation`):** Acquires exclusive `O_NOFOLLOW` copy locks across all configured DBs in sorted order, verifies `<db>` and `<db>.replica` are regular files with a known non-refused identity, verifies `<db>.unverified` is absent, checks `PRAGMA application_id == marker.Epoch` (positive 31-bit), enforces generation overflow headroom (`Generation < math.MaxUint64-1`, `MinGeneration < math.MaxUint64`), and runs read-only schema version gates (`sqlite.CheckSchemaVersionReadOnly`, `sellermarket.CheckSchemaVersionReadOnly`, preserving non-schema-ahead errors distinct from `ErrSchemaAhead`). Preflights every configured DB while holding all locks before atomically writing `<db>.replica-source` (`0600`, bumped `Generation`, unchanged `Epoch`), removing `<db>.replica`, and fsyncing the parent directory; re-running after a crash between write and remove completes cleanup idempotently when `ID`/`Epoch`/`Generation` match. Emits structured JSON `report` (`promoted`/`failed`/`untouched`) on partial failure and runs `replica.RecoverCertsSwap` when `MACPROVIDER_GATEWAY_CADDY_DATA_DIR` is set. Refuses when `MACPROVIDER_GATEWAY_REPLICATION_ROLE=primary` (trimmed, case-insensitive); operators must stop the standby follower first.
- **Pair-atomic C1 cert swap (`replica.InstallCertBundle`, `replica.RecoverCertsSwap`):** Serialized by an exclusive `O_NOFOLLOW` `flock` (`caddy/certificates.lock`). Stages complete updated `caddy/certificates/` trees into a sibling timestamp-tagged `0700` temp directory (`0600` files, bottom-up directory fsync, SHA-256 re-verified) and swaps via directory rename with rollback and symlink-safe crash recovery of leftover `.staging-*`/`.prev-*` directories (restoring newest by monotonic timestamp tag). Fast-path diff checks `0600` file modes, `0700` dir modes, entry caps, and stray files without mutating live permissions.
- **Primary fence & `-sync-final`:** Adds a linearizable `replicationFence` gate (distinct from rollout `buyerHold`) making `/readyz` return HTTP `503` (`"status": "fenced"`) while fenced, restoring `200` on unfence unless shutdown has begun. Blocks buyer routes (`503 replication_fenced`, `retryable: true`, `Retry-After: 2`), `POST /v1/notifications/unsubscribe`, mutating `/admin/*` outside `/admin/replication/*`, internal-header audit writes, notification sends, and background DB writer loops (`EnterBackgroundWriter` across reapers/pruners/video poller/seller report worker/journal/reconciler/peer sweeper). Operator-authenticated primary endpoints `GET /admin/replication/status`, `POST /admin/replication/fence` (strict JSON body; omitted or `1..300` `drain_timeout_seconds`, default `45s`, drains buyer requests + background writers, flushes async `demandTelemetry` and `sellerRouting` queues, and runs fenced settlement journal recovery bypassing HTTP-request grace windows at `500ms` backoff while failing on malformed/torn/quarantined entries; keeps fence active with `drained: false` and returns `409` on timeout), and `POST /admin/replication/unfence` (never blocks behind an active drain; cancels drain epoch immediately). `GET /peer/v1/databases` emits explicit `fenced` (true only once drained and `Source.SetFenced(true)` active), `in_flight` (buyer + background writers), `journal_pending` (unsealed + quarantined + malformed + torn), and optional `generations`; `-sync-final` enforces symmetric `configured`/`certs_enabled` parity and re-verifies the manifest after each DB pass and after cert sync so any unfence or primary restart mid-sync fails closed.

**Change log v0.9.165 (2026-12-21):** Standby replication protocol v2 WAL-frame page tracking (`#188` item 2, phase 3b follow-up) and standby C1 `caddy-data` mount ownership fix; off by default, buyer behavior is unchanged.

- **WAL-frame page tracking (protocol v2):** Adds `ProtocolVersionDelta = 2` (`mode 0`: full block-diff carrying monotonic `seq` + `manifest_digest`; `mode 1`: page-delta carrying only updated `(block_idx, hash)` entries and individually dirty `pgno` frames), while preserving full v1 backwards compatibility (standbys fall back automatically to v1 on HTTP `400` from v1-only primaries). Primaries sample the WAL anchor (`wal.go`, `O_RDONLY|O_NOFOLLOW|O_NONBLOCK`, checksum- and salt-verified committed frames only) strictly before opening the read snapshot, scan committed frames after acquiring the snapshot read-mark, re-hash only dirty blocks (falling back to a full hash on WAL reset, shrink, `> 50%` dirty blocks, or frame cap overflow), keep a bounded delta history (`64` entries / `131,072` pages), and bypass `HashRest` cooldown on incremental passes. Unknown/expired `base_seq`, mismatched `base_hash`, or post-`base_seq` shrink return HTTP `409 Conflict` (`X-Malibu-Replica-Status: need-full-sync`). Standbys validate the candidate `manifest_digest`, apply deltas in one `BEGIN IMMEDIATE ... COMMIT` transaction (page 1 last), re-hash touched blocks via a fresh read-only connection, track `(dev, ino, size, mtime)` fingerprints on DB+WAL, and run a periodic full block-hash scrub every `10m` (`FullVerifyInterval`).
- **Primary WAL retention and metrics:** Replicated primaries raise `PRAGMA wal_autocheckpoint = 4000` (`~16 MiB` at 4 KiB pages; non-replicated gateways unchanged) and expose `gateway_replication_source_incremental_passes_total{db=...}` and `gateway_replication_source_incremental_duration_seconds{db=...}` on `/admin/metrics` and loopback `/metrics`.
- **Standby C1 `caddy-data` ownership fix:** `Dockerfile.gateway` pre-creates `/var/lib/malibu-caddy-data/caddy/certificates` (`0700`, `65532:65532`), and `docker-compose.standby.yaml` mounts `caddy-data:/var/lib/malibu-caddy-data:ro` with `XDG_DATA_HOME: /var/lib/malibu-caddy-data` on standby Caddy (avoiding `caddy:2.11.9-alpine` seeding root-owned `/data/caddy` into a fresh named volume). Refreshes `STANDBY_CANONICAL_SHA256`.

**Change log v0.9.164 (2026-12-21):** TEE standby compose wiring and peer-channel hardening (`#188` item 2, phase 3b). Production compose keeps `MACPROVIDER_GATEWAY_REPLICATION_ROLE` unset (replication off by default) and defers `peer-key-init` until the gateway image is repinned; buyer behavior is unchanged.

- **Peer seed derivation (`-peer-key-init`):** New one-shot gateway mode derives the 32-byte Ed25519 peer seed from the local dstack guest agent using the pinned v0 KDF family (`/GetKey`, `/v0/GetKey`, `/prpc/Dstack.GetKey`; never mixing `/v1/GetKey`, falling back only on HTTP 404, redirects disabled), path `malibu-gateway-peer/v1`, purpose `peer-mtls`, algorithm `ed25519`, and writes it owner-only (`0400`, 64 lowercase hex chars, atomic replace, no symlinks, owner-only parent dir) to a tmpfs-backed volume (`peer-key:/run/malibu-peer/seed`), printing only the KDF version and public-key fingerprint while zeroing sensitive buffers. Gateways accept `MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE` and `MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS_FILE` (regular file, `O_NOFOLLOW|O_NONBLOCK`, owner-only mode `0600`/`0400`, mutually exclusive with raw env seeds). TEE prod and standby compose checkers (`scripts/check_tee_compose.py`, `deploy/tee/verify_app_compose.py`, `deploy/tee/check_env_file.py`) reject `MACPROVIDER_GATEWAY_PEER_KEY_SEED` and `MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS` (including duplicate/overwrite and `export\t` forms in env files, and escapes/multi-doc YAML across targets).
- **Standby compose and measured peer port:** Dedicated measured peer port `9444` (`pp = false`, TLS 1.3 mTLS passthrough via `<instance-id>-9444s`) is declared in `phala.prod.toml` and `phala.standby.toml` and published only on prod `netns`. Separate `deploy/tee/docker-compose.standby.yaml` (pinned by `STANDBY_CANONICAL_SHA256`, checked alongside `PROD_CANONICAL_SHA256` and supported by `verify_app_compose.py --target standby`; requires repinning `*gateway_image` to a build containing `-peer-key-init` before deployment) runs `peer-key-init`, omits `db-import` (`-import-db` also refuses non-primary replication settings), omits `tee-router`, publishes no ports (standby Caddy runs as `65532:65532`, never binds `:443`, and disables ACME), includes the prod model-fragment env vars for `config.Load` parity, and switches Caddy's startup wait loop from `/healthz` to `/readyz` across staging, prod, and standby. Note: prod `caddy` stays unchanged while replication is off; switching prod to C1 primary requires aligning `caddy`/`caddy-data` ownership to `65532:65532`.
- **Standby health, metrics, and parity:** Optional `MACPROVIDER_GATEWAY_STANDBY_LISTEN` (loopback or private container-network IP only) serves `GET`/`HEAD /readyz` (`503`, `Cache-Control: no-store`, `role: "standby"`, per-DB verification state, `lag_seconds`, cert sync state, `manifest_parity`, `serving_parity`, `certs_parity`, sanitized error codes), `GET`/`HEAD /healthz` (`200`), and `GET /metrics` (`gateway_replication_*`). Primaries expose `gateway_replication_source_*` (including full-hash duration) on operator-authorized `/admin/metrics` and loopback `/metrics`. Peer mTLS adds `GET /peer/v1/databases` (configured vs opened database manifest and `certs_enabled`) so standbys detect config/serving/cert mismatches (including manifest fetch failures); `scripts/check_tee_compose.py` also verifies `config-init` template anchors, image source/inputs pins, and `storage`/`seller_marketplace` parity between prod and standby.
- **C1 certificate replication:** Optional `MACPROVIDER_GATEWAY_CADDY_DATA_DIR` enables in-TEE replication of Caddy's `caddy/certificates/` subtree (`.crt`, `.key`, `.json`) over peer mTLS (`GET /peer/v1/certs`, serialized with `TryLock` and `stallWriter`, generic HTTP 500 errors). Both sides open files with `O_NOFOLLOW|O_NONBLOCK`, enforce regular files, size/entry/depth caps, and `DecodedLen` pre-checks; standbys verify SHA-256 digests, install files atomically (`0600` files, `0700` dirs) into `caddy-data` (pre-created `65532:65532` in `Dockerfile.gateway`, mounted read-only on standby Caddy), and prune obsolete cert files.
- **Settlement journal serving (ship-dark):** `MACPROVIDER_GATEWAY_JOURNAL_REPLICATION` (`off` default, or `on`; any other value, or `on` without a replication role, is refused at startup). When `on` and the gateway runs as primary, the peer listener serves `GET /peer/v1/journal/segments` (JSON `{"segments":[{"name","size","mtime"}]}`, oldest first, segments being pruned left out) and `GET /peer/v1/journal/segments/{name}?from=&max=&wait=` (`max` at most 1 MiB, `wait` long-poll at most 1000 ms; headers `X-Journal-Start`, `X-Journal-End` (chunk end), `X-Journal-Durable` (served end) and `X-Journal-SHA256` of the chunk), or with `?verify_to=N` the SHA-256 of the prefix `[0,N)` (`204`; `416` past the served end). Only bytes covered by a successful fsync and ending in a complete record are served; a failed fsync caps that segment at the last successful fsync and the next record starts a new segment, so an effect whose `WriteEffect` failed is never served; a writer whose later fsync on that same segment succeeds is still told the record was not journaled, because that success does not prove its bytes reached disk. Caps are held for the life of the process. The offset tracking, the forced rotation after a failed fsync and that not-journaled answer apply whether or not serving is on. A listing that keeps changing under a rotation answers `503` with `X-Malibu-Replica-Status: busy`; a chunk request for a segment the journal does not serve (absent or being pruned) answers `404` with `X-Malibu-Replica-Status: segment-gone`, unlike the plain `404` of a primary without the routes. Names are checked against the segment name pattern; files are read with a fresh read-only `O_NOFOLLOW` descriptor. The manifest adds `journal_enabled` (omitted when off); `replica.ProtocolVersion` stays `1` and no parity check reads the flag. Off: the routes return `404`.
- **Standby settlement journal mirror (ship-dark):** With `MACPROVIDER_GATEWAY_JOURNAL_REPLICATION=on`, a standby (including an automatic-role standby) copies the primary's served journal into `<dir(storage.db_path)>/settlement-journal-replica/` (directory `0700`, files `0600`, an exclusive lock file) over the peer mTLS client, on its own goroutine with a 1 s long-poll, never waiting for or delaying the database passes. Each chunk is written only at the mirror file's size, after its `X-Journal-Start` and SHA-256 match and every line of it decodes as a journal record of a known version and kind (only whole records are written), then fsynced; new segments are created exclusively and the directory fsynced. At start and after a write error every mirror segment is cut back to its last newline. Segments are checked against the primary's prefix hash every 5 minutes; a mismatch fetches the segment again into a temp file renamed over it. A segment absent from the listing is deleted only at the end of a pass in which every listed segment reached its listed size, after the primary's identity was checked in that pass, and only when the mirror shows no unsealed or quarantined effect in it; otherwise the deletion is held (the primary may not have fsynced the seals yet) until the primary serves more bytes, and if the segment still shows such effects then, the whole mirror is archived (also, on the safe side, after a standby absence longer than the journal retention). While such an archive is refused (`delete_blocked` in `source.json`, kept across restarts) the follower writes nothing and retries the archive on each pass (a promote's final pull leaves such a mirror as it is). A chunk `404` never deletes. Every segment name from the wire must match the segment name pattern, and a listing with any other name is refused whole. `source.json` records the primary main database's id and generations: another id, a newer generation whose listing shares no segment with a mirror that still shows unsealed or quarantined effects (the other gateway after a switch), or a mirror holding files the follower does not write (desktop metadata such as `.DS_Store` excepted), renames the mirror to `settlement-journal-replica.<unix-ts>` and starts a new one; an older generation writes nothing. A mirror whose `source.json` carries `closed: "planned_promote"` with `closed_segments` (written when the gateway was promoted with `sync_final`: the old primary settles its own effects) is not archived for a generation change or a pass-end deletion of those segments; segments copied later are checked as usual, an id change or foreign files still archive, any other `closed` value is no mark, a promote without `sync_final` drops the mark, and it is cleared once those segments are gone. Archiving happens at most every 10 minutes and stops at 8 archives (only `<dir>.<unix-ts>[-N]` names count) (`last_error` `rotate_wait` / `archive_limit`, nothing written; `archives` counts them, and an operator removes settled ones); the follower never deletes an archive. The follower caps the listed segments at 512 MiB + 10 % (segments waiting for the pass-end deletion are not counted); past it the follower stops writing and reports `last_error: "full"`. A primary without `journal_enabled` or answering a plain `404` gives `supported: false` and is asked again every 60 s. Promote pauses the mirror with the database passes within the same pause budget (a mirror pass that does not stop answers `409 journal_pause_timeout`), makes one last pull (copy only, no deletions) of at most 2 s (skipped when the primary was unreachable or unsupported), and stops it for good with the follower; nothing adopts the mirror yet. The standby's `/readyz` and `/admin/replication/status` carry a top-level `journal_replica` object `{enabled, supported, source_database, segments, lag_bytes, lag_seconds, verified, verified_at, unsealed, archives, last_error}` (`enabled`: the flag is on and the follower has not been stopped by a promotion; `unsealed` from a periodic read-only scan); it is not an entry of `databases` nor a parity key, so `gateway-roll.sh` reads the status as before. Standby `/metrics` adds `gateway_settlement_journal_replica_lag_seconds`, `_lag_bytes`, `_verify_failures_total`, `_archives` and `_pull_errors_total{code}`. The mirror is never opened as a journal.
- **Settlement journal adoption mode (ship-dark, not wired yet):** A recovery pass over a former primary's journal mirror, opened with its own writes in adopter segments. It treats the former primary as dead but keeps the windows in which a request there could still be running: a routed hold without its close (dispatch-only, or an offline admit) is closed at the bound (`crash_recovery`, unchanged) only after the longest routed request bound (stream ceiling, non-stream and router timeouts) plus 2 minutes, never before the Unlimited budget plus 2 minutes (the journaled funding does not tell Unlimited or Pass from prepaid); an ambiguous-admit cancel after its grace; a media admit without its close after the longest job of its kind plus a margin (for video, the 4 h video model limit plus 10 minutes, under the coordinator's 6 h media hold reaper). Decided effects re-drive at once. Settle effects and video media admits whose newest seal is at or after a cutoff re-drive once through the same ladders, since a seal proves only that the former primary's database had them: a video admit with no close record in the journal is marked checked at once when its job row is in this database copy (the poller here owns the job, whether or not the admit's seal reached the mirror), and otherwise has its hold refunded after its grace; other media admits are only marked checked. Settle re-checks come before media admits. Any adopter journal handle, including the same-host blue/green peer sweep that exists today, may write its seals and quarantines past the size cap, up to `max(2 × cap, bytes at open of every segment but its own adopter segments + cap)` (saturated; since v0.9.233, also for the blue/green peer sweep; an adopter segment the handle is told it inherited counts as not its own since v0.9.236), so a full journal can still drain; new effects stay under the normal cap. Each effect is re-driven at most once per recovery interval. While an adoption is pending, the primary's `/admin/replication/status` counts it in `journal_pending` (at least 1, also when the fence carries answers) and `journal_quarantined`, and shows `journal_adoption`; fence answers `409 journal_adoption_pending` before fencing and demote-reset refuses. The record format is unchanged.
- **Settlement journal adoption (ship-dark; wires the mode above):** Once the database promotion commits, an automatic-role standby promoted without `sync_final` while the peer stayed unreachable writes `adopt.pending` into the mirror (fsynced): source database id, promote time, start of the last verified main-database pass. Otherwise it writes `adopt.blocked` with a reason: `stale_marker` (a marker is already there), `promote_retried` (finished on a retry after a partial commit), `peer_answered`, `not_automatic_role`, `source_unknown`, `source_mismatch` (also at open: this primary's main database id is not the mirror's source, as after a database import under the marker; an unreadable id adopts nothing and is retried), `archived_during_promote`, or at open `planned_mark_present`; `sync_final` writes neither. Blocked wins over pending; an unreadable marker is `marker_unreadable`. Before listening, the new primary locks a pending mirror, runs one adoption pass (at most 30 s), then loops (every second while effects remain), re-checking settle effects and video admits sealed since the watermark less max(5 min, 3 × the replication interval) (all without one). Settled, the mirror becomes `settlement-journal-replica.adopted.<unix-ts>` (no archive) without its marker; then only the newest `MACPROVIDER_GATEWAY_JOURNAL_ADOPTED_KEEP` (default 2, 1 to 16; set without a replication role it is refused) adopted mirrors, live and held ones together and ordered by the time in their name, are kept: an older one is removed unless it still carries a marker or another process holds its lock, and the live mirror, held copy, archives and discarded mirrors are never touched. The adopter's seal headroom is in the adoption mode bullet above. A video admit sealed `refused` is not re-checked: every gateway, flag on or off, seals a video admit the coordinator refused finally as `refused` (it answers a stored request id with its hold before any refusing check, so no hold exists); older binaries read it as any seal and re-check it. Segment names ending in `-adopt` from the primary's listing are copied like any other: blue/green peer recovery writes them into an instance's journal, which that instance later serves. Since v0.9.236 the marker records, as `inherited_adopter_segments`, the `-adopt` segment names the mirror holds when the promotion writes it (at most 512; more, or a listing error, leaves the field out), and the forced route adds every `-adopt` segment present then (an adoption cut short by a role change leaves its own, whose rows only that database had); the follower never writes into a marked mirror. The adopter decides ownership by that set, not by time: a seal in a listed segment is re-checked like the former primary's own seals, the listed segments count as inherited bytes for the headroom, and the adopter never creates a segment under a listed name. A marker without the field (older binaries, operator-written, rewritten after it was unreadable) makes the adopter list the `-adopt` segments present at its first open, treat them as inherited and record the list in `adopt.pending` (when at most 512) for later opens. Older binaries ignore the field. Blocked adds nothing to `journal_pending`. `POST /admin/replication/adopt-journal` (replication key; primary only; not while fenced or demoting) with `{"confirm":"former-primary-stopped-adopt-journal","force":true}` (the operator states the former primary is stopped; a silent peer proves nothing, so there is no unforced adopt) makes an unmarked or blocked mirror of this primary's main database pending, keeping a blocked marker's watermark; never one blocked as `source_mismatch`, `archived_during_promote`, `source_unknown`. `"discard":true` with `discard-blocked-journal-mirror` renames a blocked mirror to `<mirror>.discarded.<unix-ts>[-N]` (no archive) without its marker, for settlement by hand. A gateway starting as a standby, with the flag on or off, blocks any pending marker (`stale_marker`; an existing blocked marker keeps its reason), and removes the pending marker even when the block cannot be written; when neither works (or the block marker cannot even be looked up) it does not start. A promote that is not a dry run does the same to the live mirror before anything commits and, when neither works, answers `409 journal_adoption_marker_stuck` and promotes nothing; a mirror directory it found marked ends with `adopt.blocked` (`stale_marker`, written from this promotion when the pending marker could only be removed), after a planned promotion too, and is never marked pending or planned by it. A standby never archives a mirror carrying a marker: it blocks a pending one, moves it to `settlement-journal-replica.held` and starts a new mirror; with that slot taken it writes nothing (`last_error: "adoption_held"`). A planned promotion does not mark a mirror carrying a marker. As primary, the held mirror shows blocked with its own reason (`held_while_standby` if it was pending) and `held_mirror: true`; it is next once the live one is adopted or discarded, and an operator's adoption of it resumes after a restart. `journal_replica` gains `held_for_adoption` and `held_source_database`, standby `/metrics` `gateway_settlement_journal_replica_held`; this amends the mirror rules above. `gateway -journal-status <dir>` also prints the mirror beside `<dir>` (the default layout, journal and mirror beside the main database) (`adoption=none|pending|blocked`, reason, source database, counts for information) and its held copy, and exits 3 when the mirror carries a marker or a held copy exists; a standby mirror without a marker passes. Since v0.9.234 the marker also records, after the promote's final pull, `mirror_lag_bytes` (as of the follower's last successful listing: a lower bound when the final pull failed), `mirror_lag_seconds` (seconds since the mirror last had every byte; absent if it never did; what the former primary wrote in that window may be missing) and `mirror_last_error` (the follower's code); `journal_adoption` shows them as `promote_mirror_lag_bytes`, `promote_mirror_lag_seconds`, `promote_mirror_last_error`, with `promoted_at`, for any state but `none` (absent when the marker has none; the marker version stays 1 and older readers ignore the fields). A fence `409` that reports the journal counters (`writeFenceConflict`) carries `journal_adoption` like the status. With the flag on, the primary's operator `/metrics` (loopback or read key) has `gateway_settlement_journal_adoption_state{state}` (1 for the current of `none`, `blocked`, `pending`, `done`), `gateway_settlement_journal_adoption_blocked{reason}` (1 while blocked; a reason this build does not write is `other`), `_unsealed`, `_revalidate_remaining`, `_quarantined` (after the last successful pass; 0 before one), `_age_seconds` (since `promoted_at`, while pending or blocked), `_held_mirror` and the counter `_pass_failures_total`. Record format, `replica.ProtocolVersion` and the handoff contract are unchanged.

**Change log v0.9.163 (2026-12-21):** Operational gateway hot-path and slot scaling: (1) Settlement journal (`SPEC-006-R030` item 3) coalesces concurrent `WriteEffect`/`WriteQuarantine` fsyncs through a group-commit barrier without holding `j.mu` across `Sync()` (preserving strict durability before returning `nil`, fanning out `Sync()` errors to all waiters in the batch, draining pending waiters on rotation/`Close()`, and preventing writer starvation during rotation), and `Scan()` streams segment-by-segment with a 64 KiB reader dropping resolved `Record` payloads immediately on seal/quarantine. Default cap (512 MiB), segment size (16 MiB), and retention (6 h) are unchanged. (2) Demand telemetry inserts asynchronously through a bounded 4,096-event queue with a background batch flusher (256 rows or 250 ms per SQLite transaction via `BatchInsertDemandEvents`, isolating validation and row-level errors), dropping non-blockingly with operator-only `gateway_demand_telemetry_dropped_total` when full and draining concurrently with support background work inside `postHTTPDrain` (`3s`, fitting within `stop_grace_period: 75s`: `45s + 3s + 25s + 2s`). Default raw `demand_events` retention lowers from 14 days to 3 days (`storage.demand_retention_hours`, default `72`, validated `[1, 336]`); `/v1/usage` and `/admin/demand-latency` clamp `since` to the retained window, while `swarm_usage_events` remains at 14 days. Demand prune raises batch size (`1000 -> 2000`), hourly budget (`10s -> 30s`), and lowers batch pause (`10ms -> 5ms`). `gateway.db` adds `cache_size(-16384)` (writer), `cache_size(-4096)` (read-only pool), and `mmap_size(67108864)` while preserving `secure_delete=ON`, WAL, and `foreign_keys=ON`. (3) Routed and `tee-router` SSE replace 64 KiB `bufio.NewScanner` with 16 KiB-initial line readers (`streamLineReader`, and ZDR-zeroed `teeStreamLineReader` preserving LF/CRLF/bare-CR splitting, zeroing replaced accumulator backing arrays, capping growth to `maxSSELineBytes`, clearing on overflow, and guarding empty reads); `stallDeadlineWriter.arm()` throttles `SetWriteDeadline` updates to at most once per `min(stall/4, 1s)` monotonically. (4) `outbound.NewTransport()` raises idle pools to `512` per host / `1024` total (`90s` timeout); `routedSlotQueuePerKeyWaiters` rises `2 -> 8` with a new `8 MiB` per-account queued-body cap (`routedSlotQueuePerKeyMaxBytes`); production compose raises routed slots to `256` global / `128` per model / `128` queue depth, adds `ulimits.nofile: 65536/65536` on `caddy`/`gateway`/`tee-router`, Caddy `keepalive_idle_conns_per_host 512`, and `GOMEMLIMIT: "900MiB"` on `tee-router`.

**Change log v0.9.162 (2026-12-21):** Gateway `http.Server.ReadTimeout` rises from `30s` to `60s` (`ReadHeaderTimeout: 10s`, `IdleTimeout: 120s`), and the TEE edge Caddy `handle @gateway` transport sets `keepalive 90s` strictly below Go's `120s` idle timeout. Gateway request-body read timeouts (`os.ErrDeadlineExceeded` / `net.Error.Timeout()`) now return retryable HTTP `408` with `code: "request_body_timeout"`, `retryable: true`, `Retry-After: 1`, and `Connection: close` (distinct from permanent `request_timeout`, which remains the billed stream-ceiling cutoff; never trusted from untrusted upstream hops or mid-stream SSE frames). Plaintext gateway inference routes (`/v1/chat/completions`, `/v1/messages`, `/v1/responses`, `/v1/messages/count_tokens`) accept single-member `Content-Encoding: gzip` bounded by `RequestBodyBytes` on both compressed wire bytes and decompressed output, rate-limited before decompression and gated by a bounded decode concurrency semaphore (`503 routed_backend_busy` when full); EHBP, wallet-session-signed, relay-blind envelopes, and coordinator routes remain identity-only (`415 request_content_encoding_unsupported`), and unsupported encodings are rejected before buffering for non-wallet-session callers. `statusWriter`, `anthropicMessagesAdapter`, and `responsesAdapter` implement `Unwrap()` so `oversizeBodyDrainTimeout` (`5s`) applies cleanly.

**Change log v0.9.161 (2026-12-20):** `POST /v1/balance/stripe/checkout` forwards optional `promo_code` and `Idempotency-Key` to the coordinator, enforces `verifiedSignInGate` (`403 promo_signin_required`) and the shared `promo_code_check` rate-limit bucket whenever `promo_code` is non-empty, exposes `promo_code`, `pending_bonus_credits`, and `pending_bonus_usd` on `201 Created`, and passes through structured coordinator `promo_*` errors (`400`/`403`/`409`) with `no-store`. `GET /v1/promos/active` passes through additive `pending_grants`. Deploy coordinator before gateway.

**Change log v0.9.160 (2026-12-20):** Adds `POST /v1/promos/claim`, `GET /v1/promos/active`, and `DELETE /v1/promos/claim/{claim_id}` proxying to coordinator `/internal/promos/{claim,active,claim/{claim_id}}` through the shared `proxyPromoRequest` path (`no-store`, `rejectEphemeralTokensForBilling`, `verifiedSignInGate` returning `403 promo_signin_required` for keyless/instant-signup accounts, 4 KiB body cap on POST, safe `[A-Za-z0-9_-]{1,64}` `claim_id` check on DELETE, and per-IP 20 RPM + per-account 10 RPM rate limits via `programRateLimiter()`). `POST /v1/promos/validate` now forwards `applies_to: "payg_topup"` payloads (`rail`, `amount_credits`/`amount_usd`). Deploy coordinator before gateway.

**Change log v0.9.159 (2026-12-20):** Adds `POST /v1/promos/validate` (proxying to coordinator `/internal/promos/validate` with `no-store`, `rejectEphemeralTokensForBilling`, generalized `verifiedSignInGate` returning `403 promo_signin_required` for keyless/instant-signup accounts lacking a recoverable GitHub/Google/wallet identity, 4 KiB body cap, and per-IP 20 RPM + per-account 10 RPM rate limits via `programRateLimiter()`). `POST /v1/plans/unlimited/checkout` passes optional `promo_code` and `Idempotency-Key` through to the coordinator and returns structured `promo_*` errors directly. Deploy coordinator before gateway.

**Change log v0.9.158 (2026-12-20):** Adds coarse latency observability, routed concurrency rate-limit headers, and explicit SSE identity encoding:

- **`Server-Timing`:** Plaintext routed and fleet chat responses (suppressed on relay-blind/privacy paths and never emitted on EHBP) carry a coarse W3C `Server-Timing` header containing only clamped integer millisecond durations (`[0, 3600000]`) and no upstream/provider identifiers: `admit` (gateway pre-dispatch), optional `hop` (routed gateway-to-relay header-arrival overhead when the internal relay timing header is present), `upstream` (coordinator/provider call duration or remaining routed call/TTFT duration), and `total`. Upstream-supplied `Server-Timing` and `X-Malibu-Relay-Timing` headers are stripped in `copyCleanHeadersFiltered`. On routed responses, `X-Malibu-Relay-Timing` is parsed strictly for the first valid non-negative integer `upstream=<ms>` token (across bounded header values) and never forwarded raw; `hop` uses header-arrival timing so pre-token thinking/prefill and post-body settlement RPCs are not misattributed to `hop`. On fleet responses, `admit` (pre-coordinator gateway time) and `upstream` (coordinator + provider time including coordinator queue wait) are disjoint so `coordAdmissionMS` is never double-counted.
- **Routed & Unlimited `X-RateLimit-*-Requests`:** Admitted routed and Unlimited Plan 200 responses now emit `X-RateLimit-Limit-Requests` and `X-RateLimit-Remaining-Requests` (matching the fleet path), and initial `account_concurrency_exceeded` 429 refusals emit `Remaining=0`, `X-RateLimit-Reset-Requests`, and `Retry-After`. `clearSpilloverHeaders` clears `X-RateLimit-*-Requests` alongside unsuffixed quota headers so stale fleet headers never survive spillover.
- **CORS exposure:** `Access-Control-Expose-Headers` now includes `Retry-After`, `Server-Timing`, `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset`, `X-RateLimit-Limit-Requests`, `X-RateLimit-Remaining-Requests`, and `X-RateLimit-Reset-Requests`.
- **Streaming & HTTP/2:** Routed streaming requests send `Accept-Encoding: identity` to prevent upstream gzip buffering, and `outbound.NewTransport()` sets `ForceAttemptHTTP2 = true` explicitly.

**Change log v0.9.157 (2026-12-19):** Standby database replication, off by default; nothing changes for buyers. `MACPROVIDER_GATEWAY_REPLICATION_ROLE`: empty (off), `primary` or `standby`; neither can be a blue/green instance.

- **Primary:** serves as before, plus page-diff sync passes for `storage.db_path` and (when on) `seller_marketplace.db_path` on `MACPROVIDER_GATEWAY_PEER_LISTEN` (`IP:port`). Each database has an identity (random ID, a generation bumped at every primary start, a random epoch per start) in `<db>.replica-source`; the epoch is also written to the database header (`PRAGMA application_id`), so a database replaced, reset, imported or restored without the file gets a new ID. A database the primary did not open (seller market failed its check) is not served (`404`); the standby keeps the others.
- **Standby:** never opens the store, takes no instance lock, runs no background loop, opens no buyer listener. Every `MACPROVIDER_GATEWAY_REPLICATION_INTERVAL_SECONDS` (`[5, 3600]`, default `30`) it brings each copy to one consistent primary snapshot from `MACPROVIDER_GATEWAY_PEER_URL` (`https://host[:port]`). A copy that needs an operator (refused source, page size change, not a replica) stops being followed and the others continue; the process exits `1` when none is left.
- **A pass:** the standby locks the copy and sends SHA-256 block hashes of it (via `sqlite_dbpage`). The primary answers from one read transaction with its identity, geometry, block hashes and the pages of differing blocks; one pass per database at a time; a reader stalled 30 s, one averaging under 512 KiB/s after 30 s, or any pass over 30 min, is ended. It rehashes only after a commit (`PRAGMA data_version`), and after a full hash of duration d and streaming of duration t rests full hashes for min(9d + t, 5 min); `503` carries `busy`, `resting` or `empty` in `X-Malibu-Replica-Status` and the standby retries. Before writing, the standby refuses another ID, an older generation, or the same generation with another epoch (a restored primary); the followed identity and any refusal are kept in `<db>.replica`, and a refusal holds until an operator reseeds. Pages are written in one transaction, page 1 last; every changed block must arrive whole and match its hash, and page 1 must be a WAL-mode header of the pass's page size, or the pass rolls back. The commit is not cancellable; after it the copy is checkpointed, cut to size, and re-hashed through a fresh connection (as is an unchanged copy before it counts as verified). `<db>.unverified` exists until a pass verifies (a missing or empty copy counts as unverified); a flagged copy must not be promoted. Page-1 bytes 24-27 and 92-99 (per-file bookkeeping) are hashed as zero; the lock-byte page (offset 1 GiB) is never written. A first seed must fit one 30-minute pass.
- **Peer channel:** TLS 1.3 with client certificates both ways; both peers derive one Ed25519 key from `MACPROVIDER_GATEWAY_PEER_KEY_SEED` (64 hex, dropped from the process environment once read) and accept only that key. Any seed holder can read the databases or act as a source (hashes prove a stream whole, not honest): deliver the seed as a secret; rotate it by setting the new seed and `MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS` (the old one, whose key is then also accepted) on both gateways, restarting them, then dropping the old one; never publish the peer port beyond the standby (an unspecified bind address logs a warning).
- **Guards:** the standby refuses an existing database without `<db>.replica` (created before a new copy, owner-only); a non-standby gateway refuses to open a database with `<db>.replica` or `<db>.unverified`.
- **Not in this version:** promotion and handoff (clear the markers, write the identity file with a higher generation), the settlement journal, one snapshot across both databases, a lag endpoint, TEE deployment wiring.

**Change log v0.9.156 (2026-12-19):** Gateway readiness, for running more than one gateway behind a health gate inside a deployment. New `GET /readyz` (and `HEAD`): `200` `{"status":"ready","version":...}` while the gateway accepts new work and its database answers a ping (1 s bound, through the read-only pool when the gateway has one, so a long write on the single writer connection does not read as an outage; it therefore does not cover writer health, which `/healthz` still checks); `503` `{"status":"draining"}` once shutdown has begun (it never returns to ready in that process); `503` `{"status":"unavailable"}` when the ping fails. It is sent with `Cache-Control: no-store`, needs no credentials and carries nothing beyond `/healthz`'s `version`. It is for health gates inside the deployment: the public host MUST NOT expose it (§4.2 list). Like `/healthz` it stays served under the all-public kill switch and the rollout buyer hold (`SPEC-006-R027`): an operator pause is not an outage, and reporting it as one would move traffic or, with every gateway paused, make a health gate fail open. `/healthz` stays the liveness check and is unchanged. New `-pre-drain-seconds` / `MACPROVIDER_GATEWAY_PRE_DRAIN_SECONDS` (`[0, 30]`, default `0`): at SIGTERM the gateway answers `/readyz` with `503` at once, then keeps its listener open and serves new requests for this long before the existing HTTP drain (`-shutdown-drain-seconds`) closes the listener, so a health gate can move new connections away first. Every loop that stops with the signal (for example settlement journal recovery and reconciler, reservation reaper, peer sweeper, video poller, runtime policy, router snapshot and discovery pollers, seller report worker) is already stopped during the pre-drain, as during the HTTP drain, so requests admitted then run with the last policy and snapshot; hence the 30 s cap. The pre-drain is skipped when the listener never came up. A second SIGTERM or SIGINT ends the process at once. A deployment that sets a pre-drain MUST give the process a stop grace of at least pre-drain + HTTP drain + 25 s seller-report drain + 2 s (checked for the values written in the shipped systemd units and TEE compose files by `TestShutdownSequenceFitsEveryStopGrace`; a value set in a host env file is not covered). With the default `0` the listener closes at the signal exactly as before; no deployment sets it yet.

**Change log v0.9.155 (2026-12-19, Related: MalibuAI/malibu-core#18):** §5.4.7 and §5.4.8. New gateway setting `features.ehbp.tee_sealed_only` (default `false`; the TEE CVM turns it on together with the attested-upstream tee-router). When it is on, a `-tee` model is served only over EHBP to its attested TEE route: a plaintext request for a model whose requested name, id, `upstream_id` or alias ends in `-tee`, or that is TEE-routed (directly or through a reasoning alias or a trust-tier rewrite), is refused with `400` `invalid_request_error` `ehbp_required` before any routing decision, whatever `X-Malibu-Trust` or `X-Malibu-Sort` says; so `X-Malibu-Trust: tee` on plaintext, and `zdr` landing on a TEE route, answer `ehbp_required`, and no plaintext response carries `X-Malibu-TEE`; a sealed request or key discovery for a `-tee` model with no TEE route is refused with `503` `service_unavailable` `tee_route_unavailable` and never reaches the coordinator. `X-Malibu-TEE` gains `upstream=gpu-tee-attested`, sent on a sealed TEE response when tee-router reports that it served the request through an attested upstream (the backend instance's CPU TEE quote and GPU evidence verified with a fresh nonce); that response also carries `X-Malibu-Upstream-Evidence: sha256:<64 hex>`. New `GET /v1/ehbp/upstream-evidence/sha256:<64 lowercase hex>` (needs a Malibu API key; selected like `/v1/ehbp/attestation` by `X-Malibu-Model` or `?model=`; rate-limited per IP) returns the evidence bundle after checking that it hashes to the digest. Only an upstream `200` is attested content: any other upstream status is answered with a generic error (a request-shaped `400`/`413`/`415`/`422` stays a client error and does not count against the route's breaker) and never carries evidence or `upstream=gpu-tee-attested`. An attested route serves only `/v1/chat/completions` (`400` `enclave_cache_route_unsupported` elsewhere). Framing and envelope: SPEC-054-R010. The evidence's `cpu.tcb_status` says whether the backend platform's TCB was appraised; `not_appraised` means the client must appraise it. New codes: permanent `ehbp_required`, `invalid_evidence_digest`, `upstream_evidence_not_found`, `upstream_evidence_route_absent`; retryable `tee_route_unavailable`, `upstream_evidence_unavailable`.

**Change log v0.9.154 (2026-12-19):** `SPEC-006-R030` item 3 and §14.3b. A direct routed request no longer takes and refunds a zero-token `quota_reservations` claim before routed admission; it writes no local row. Request-id dedupe is kept without a write: a second request with the same account and request id while the first routed dispatch is running is answered `409` `invalid_request_error` `duplicate_request_id` before routed admission, also while admission is down; an id the account already used on a path that holds a local quota reservation is answered the same `409` after one read; every later replay of a routed id is refused by the coordinator's routed hold, as before. A routed spillover keeps its claim. A WS-pool, EHBP or relay-blind request whose id this gateway is dispatching as a direct routed request at that moment is answered the same `409` after its own hold is refunded. The one visible difference: a request id first used on a direct routed request that has already finished is no longer refused when the same account later sends it to a WS-pool, EHBP or relay-blind model; each lane bills its own request. The in-flight check is per gateway process. The paid daily quota's use (§14.3b) is read from a running per-day total instead of being summed over the day's `usage_events` on every reservation; quota decisions are unchanged.

**Change log v0.9.153 (2026-12-19):** `SPEC-006-R031`: newly created `POST /v1/signup/instant` accounts (`acct_inst_*`) start with `quota_class: "prepaid"`, `free_daily_tokens: 0` (derived via `resolveQuotaAndBillingClass`), and `billing_class: "prepaid"` (zero daily free token quota; inference requires funding a prepaid/promo balance, while OAuth sign-in provisions a `default` free-tier account). `CreateInstantSignupAccountReserved` defaults an empty `quota_class` to `prepaid`. A one-shot startup backfill gated by `runtime_config` (`migration.instant_signup_prepaid_quota.v1`, no schema version bump) moves pre-existing instant-signup accounts (`substr(account_id, 1, 10) = 'acct_inst_'` or `instant_email`-only identities with `LOWER(quota_class) = 'default'`, intentionally covering bare `acct_inst_*` rows without non-`instant_email` identities) from `default` to `prepaid` once while preserving any dual-identity accounts and subsequent manual `quota_class` overrides across restarts. `next_steps` tells callers to add prepaid balance via the Console or sign in with GitHub (or Google when `auth.google_oauth_enabled` is true) for free daily quota. Unfunded `acct_inst_*` accounts continue to run under `quotas.instant_signup_concurrency` and `quotas.instant_signup_request_rate_per_second` until confirmed spendable funding; their synchronous balance probes are capped at 2 of the 8 shared probe slots (`instantFundingProbeSem`) and fail closed locally with `429 quota_exhausted` when saturated (and bypass shared model slot queuing), preventing probe amplification and cross-endpoint media saturation. Optimistic `prepaidMarker` entries do not bypass `instantFundingProbeSem` or saturation fail-closed for `acct_inst_*` accounts, and confirmed zero-balance probes clear `prepaidMarker` for `acct_inst_*` accounts. Live waiters on a `syncProbeFlights` entry whose leader canceled while waiting on a probe semaphore retry instead of inheriting `(false, false, false)`. Rollout: keep `kill_switch.instant_signup_off = true` (or drain instant signups on older colors) across any blue/green overlap or temporary rollback to a pre-v0.9.153 binary, and run a post-cutover SQL sweep if any `acct_inst_*` accounts were created on an older binary after the one-shot marker was written. `scripts/station-schema-compat.py` flags the `ensureInstantSignupPrepaidBackfill` data migration on `accounts` for release review.

**Change log v0.9.152 (2026-12-19):** §14.3a: a request whose id already has a `usage_events` row for the account is refused with `409` `invalid_request_error` `duplicate_request_id` ("Request ID was already settled for this account") on the chat, EHBP and relay-blind paths, instead of `500` `concurrency_reservation_failed` (relay-blind answered `429` `account_concurrency_exceeded`). The check runs before the account concurrency count, so an account at its limit also gets the `409`, not a retryable `429`. The quota hold taken before admission is refunded and nothing reaches upstream. A fallback attempt (`<id>:fb:<n>`) whose derived id already settled gets the same `409`, which ends the fallback chain; before, the `500` let the chain move on. The EHBP path also answers a request id that still has a quota reservation (in flight, or finished within the last 7 days) with `409` `duplicate_request_id`, as the plaintext chat path already did, instead of `500` `quota_reservation_failed`. `duplicate_request_id` was already a permanent, documented code, so clients that handle it need no change.

**Change log v0.9.151 (2026-12-18):** §4.8, §14.3 and the new §14.3a: `usage_events` rows may be deleted once older than 35 days and finished `concurrency_reservations` rows once older than 8 days (decision log Entry 77A, which supersedes Entry 77 for these two tables only). A migration without a schema version bump replaces both tables' always-abort delete triggers with triggers of the same names that let a delete through only past those fixed floors (and, for `concurrency_reservations`, never for an `active` row); the no-update trigger is unchanged and every other event table stays append-only. Before a usage row is deleted it is folded into `usage_daily_rollups` (per account, day, token source and outcome) in the same transaction. The pruner runs in the background off the request path and is off by default: `storage.retention.usage_events` and `storage.retention.concurrency_reservations` take `off` (default), `dry_run` or `delete`; `interval_minutes` default `60` (`[5, 1440]`), `batch_size` default `250` (`[1, 1000]`), `batch_pause_ms` default `250` (`[0, 10000]`), `max_rows_per_pass` default `100000` (`[batch_size, 10000000]`). New operator metrics (internal): `gateway_retention_mode`, `gateway_retention_rows_deleted_total`, `gateway_retention_dry_run_eligible_rows`, `gateway_retention_errors_total`, `gateway_retention_last_pass_timestamp_seconds`, `gateway_retention_oldest_retained_created_at_seconds`, `gateway_sqlite_db_size_bytes`, `gateway_sqlite_freelist_pages`, `gateway_sqlite_auto_vacuum`. SPEC-040 account-key usage detail ranges now start no earlier than the 35-day floor. Concurrency admission refuses a request id that already has a `usage_events` row for the account (as the `concurrency_reservations` primary key did before its rows could be pruned), so a request id stays unusable for as long as its usage row is kept. Rollout: Rollback stays a plain binary swap: the schema version is unchanged (no bump), an older gateway keeps the guarded triggers (they keep their names, so its `CREATE TRIGGER IF NOT EXISTS` is a no-op), never deletes from either table, and ignores `usage_daily_rollups`. The zero-downtime checks flag it: `scripts/station-schema-compat.py` marks the new trigger text and the pruner's deletes for review, and the station updater's runtime schema check treats any changed trigger as incompatible, so the release that carries this takes the snapshot (full-restart) path rather than the zero-downtime one. That is accepted because it happens once, the changed triggers only let through deletes that an older binary never issues, and the other schema addition (the new `usage_daily_rollups` table) is compatible. Those review items must not be acknowledged in `scripts/station-schema-compat-reviewed.json`: the script files the new trigger text as unanalyzable rather than as a changed trigger, and an acknowledged release would try the zero-downtime path and fail the updater's runtime check. After a rollback to a gateway without the settled-request-id check, request ids whose concurrency rows were already pruned can be admitted again (served, then refused at settlement) for as long as that gateway runs; keep `concurrency_reservations` in `off` or `dry_run` while a pre-change gateway is a rollback target. Run each table in `dry_run` before `delete`, and switch to `delete` off-peak, watching settle latency and `SQLITE_BUSY`, because the first pass may meet a large backlog.

**Change log v0.9.150 (2026-12-18):** `SPEC-006-R030` item 3 and EHBP routed dispatch: routed offline admit, the gateway side of SPEC-005 §2.1d item 6 (v0.6.59). New `router_backend.offline_admit` (`enabled` default `false`; `max_credits_per_account` default `1000000` = $1, `[1, 1000000000]`; `balance_percent` default `10`, `[1, 100]`; `snapshot_max_age_seconds` default `900`, `[1, 86400]`; `max_open_holds_per_account` default `50`, `[1, 10000]`; `max_open_holds_total` default `5000`, `[1, 1000000]`; `max_prompt_tokens_bound` default `128000`, `[1, 10000000]`). Only a request id the gateway generated for the request is admitted offline, and at most once per account. While it is on, every first routed admit carries a gateway-generated `hold_id`, and an admit that fails with a transport error or a coordinator `5xx` (never a `404` or another `4xx`) may be admitted locally for a funded account; the late-admit replay, its dispositions, and the order of close and seal are in item 3. Turn it on only after the coordinator runs with `routed_billing.late_admit.enabled`. `/internal/routed-billing/late-admit` joins `close` as a path the coordinator retry transport re-sends after a broken connection. Operator `/metrics` adds `gateway_routed_offline_admits_total{outcome}`, `gateway_routed_late_admit_replays_total{disposition}`, `gateway_routed_offline_exposure_credits`, `gateway_routed_offline_holds`, `gateway_routed_offline_overdraft_closes_total` and `gateway_routed_offline_overdraft_credits_total`, printed while the flag is on or while this process has seen offline holds or replays (so a drain with the flag off stays visible). With the flag off and no offline records nothing changes (the new metric families are not printed; the config object exists with its defaults). Roll back only after the drain in item 3.

**Change log v0.9.149 (2026-12-18):** Operational gateway changes for a planning load of 300,000 requests/day; no buyer-visible API change. (1) The capacity tier behind the account daily token limit (§7) is read through the gateway's read-only database pool instead of the single writer connection; it reads committed rows, so a tier change applies from the next request. (2) The gateway's outbound HTTP transports (coordinator, coordinator routed/media billing, routed and media upstreams, and the TEE router's upstream) keep up to 64 idle connections per host (256 per transport, 90 s idle timeout) instead of Go's default of 2, so concurrent calls to one host reuse connections instead of opening a new TCP and TLS connection each. (3) Settlement journal (`SPEC-006-R030` item 3): `settlement.journal_retention_hours` defaults to 6 (was 168); `settlement.journal_max_total_bytes` stays 512 MiB and `journal_segment_max_bytes` 16 MiB. Only fully sealed segments with no quarantined effect, other than the active segment, are removed once last written longer ago than the retention; unsealed and quarantined effects are never pruned. New in this version: seals and quarantines usually land in a later segment than their effect, so before a segment is removed, every seal or quarantine record in it for an effect in a kept segment is written again to the active segment and fsynced (not counted against the cap, since the removed segment is larger). Pruning therefore never makes a settled effect look unsealed again or drops a quarantine marker, and a pinned segment does not pin the segments after it. Sizing counts routed records (fleet chat settle effects are smaller; media records are capped at three quarters of the journal), measured by writing records to a journal (`TestJournalDefaultsHoldPlanningLoadWithinRetention`): a routed request in the worst case journals a dispatch effect, a close effect with seller and video fields, and a seal for each, 2,007 bytes in all (the common case, dispatch plus its seal, is about 555 bytes). At 300,000 requests/day that is 574 MiB/day worst case (159 MiB/day common case). The unit is one routed attempt: a request whose earlier `models[]` fallback candidates failed before streaming adds a dispatch effect and seal (about 690 bytes) per failed candidate; even with every request walking four failed candidates (about 3.3 KB per request at the common case) the retained journal stays near 268 MiB, under the cap. Retained bytes are at most the retention window plus two segments (the one the age check has not yet passed and the active one): 574 MiB x 6/24 + 32 MiB = 176 MiB worst case, 2.9x under the cap (common case 72 MiB, 7x). If nothing could be pruned at all (for example every segment pinned by unsealed effects), the cap holds 21 hours of worst-case records (77 hours common case) before the journal refuses records and routed and TEE requests are answered `503` `routed_billing_unavailable`. The cap is deliberately not raised: every recovery pass (every 30 s, twice: recovery and prune) reads the whole journal and holds about 2.5x its size in memory (measured on a developer machine: 387 MiB live heap and about 5 s for a 158 MiB journal), so a larger cap or a long retention would not fit the gateway VM's memory and would take most of its CPU; the 6 h retention keeps the steady-state journal near 72 MiB. `/metrics` adds `gateway_settlement_journal_oldest_segment_age_seconds`: seconds since the least recently written segment other than the active one was last written, as of the last recovery pass (0 with none); well past the retention it means a segment is pinned by an unsealed or quarantined effect. (4) Production routed slots (`SPEC-006-R030` item 5): `router_backend.max_concurrency` 64 (was 32) and `per_model_concurrency` 32 (was 16); the slot queue settings are unchanged. They are not raised further without re-measuring the gateway VM.

**Change log v0.9.148 (2026-12-18):** `SPEC-006-R008`: the full merged view `GET /v1/rate-card?include_routed=1`, when the coordinator marked the body routed, answers `Cache-Control: public, max-age=60` with `Vary` naming `Accept-Encoding` and `Origin` (also when the request has no `Origin`) and `X-Malibu-Rate-Card-Merged: routed`, instead of `no-store`. A signed body served under the merged URL keeps `private, max-age=60`, so shared caches never store it there. Site pages read this view to show routed prices; `no-store` sent every page view through the site's rewrite proxy to the gateway, where they all share one per-IP public-stats bucket. A routed price change now reaches readers within 120 s (60 s gateway cache plus 60 s shared cache), inside the 300 s window the merged view and the signed pair may already disagree. `?model=` and `?expand_aliases` keep their headers.

**Change log v0.9.147 (2026-12-18, Related: MalibuAI/malibu-core#380):** §5.4a `/v1/messages` accepts the request shapes current Claude Code sends. A `messages[]` entry with `role: "system"` (string or `text` blocks only) is accepted; its text joins the nearest user message: it is appended to the user message directly before it, otherwise merged into the next user message after that message's `tool_result` blocks and before its own content, or, when only assistant turns follow, appended to the last user message so an assistant prefill stays last. No `system` role reaches the middle of the translated chat messages, so chat templates that only allow a leading system message keep working. A request whose system messages have no user message to join is `400`. `tool_addition` blocks (`{"type":"tool_addition","tool":{...},"cache_control"?}`) are accepted in top-level `system` and in role-system content only, and are dropped (the tool is already in `tools`); elsewhere they stay `400`. `cache_control` on role-system text is not forwarded. Requests without role-system messages translate as before.

**Change log v0.9.147 (2026-12-18):** §17.1: on `/v1/chat/completions`, `/v1/messages` and `/v1/responses`, a request whose declared `Content-Length` exceeds the largest body the route accepts is answered `413 request_too_large` before any of its body is buffered (after the same bounded drain). The account request rate is still checked after the body is read, because only the body shows whether a request is relay-blind traffic, which does not consume the plaintext rate. API key validation reads through the gateway's read-only database handle instead of its single writer connection, so it no longer waits behind writes; it still reads committed state, so revocation is observed on the next request as before and §6.6 is unchanged. Admission, dispatch, slot lease and settlement are unchanged.

**Change log v0.9.146 (2026-12-18):** §5.3 `GET /v1/models`: when the coordinator is down for a listing fetch (transport error, timeout, connection broken mid-body, or a coordinator 5xx), the gateway answers `200` with the last good public listing if it was fetched at most 10 minutes earlier for the current router-backend state and EHBP setting. Such answers carry `X-Malibu-Stale: 1` and `Age` (seconds since that listing was fetched). Both are listed in `Access-Control-Expose-Headers`. A coordinator-down result seen by an authenticated fetch also puts the public listing into this mode, since both read the same coordinator. While the coordinator is down, every eligible caller gets that listing at once, and one background refetch runs at most every 5 seconds until one succeeds. A coordinator refusal (any 4xx), a malformed or oversize listing, or unavailable Tier-2 metadata still fails closed. An authenticated listing without a pool selection, wallet session or demo token, and not for a wholesale account, falls back to the same public listing; account-specific additions are missing until the coordinator answers again, and admission still enforces every per-key rule. With no such listing the error is unchanged. Operator metrics add `gateway_public_models_fetch_errors_total` and `gateway_public_models_stale_served_total`. The routed and media billing clients (routed `admit`/`close`, FLOP proofs, media admit/close and charge reads) now use the same coordinator retry transport as the main coordinator client: within a 3 second budget, a request that never reached the coordinator (dial failure) is re-sent, and only GET/HEAD/OPTIONS requests and routed `close` are also re-sent after a broken connection; `admit` is never re-sent once it may have reached the coordinator. The TEE edge proxy gzips `GET /v1/models` responses for clients that send `Accept-Encoding: gzip`; no other route is compressed, so streamed responses are unchanged. Admission, dispatch, slot lease and settlement are unchanged.

**Change log v0.9.145 (2026-12-18, Related: MalibuAI/malibu-core#297, MalibuAI/malibu-core#359):** `SPEC-006-R008` adds the merged routed view. `GET /v1/rate-card?include_routed=1` (or `=true`) proxies the coordinator's unsigned merged card (signed rows plus `billing.routed_rate_card`, SPEC-005 §5.6.1), cached at the gateway for at most 60 s and never with the signature. A response the coordinator marked `X-Malibu-Rate-Card-Merged: routed` is forwarded with `Cache-Control: no-store` and that header; otherwise `private, max-age=60`. `?model=` reads the merged view: a signed row keeps the signed version (`private, max-age=60`), a routed-only row is `no-store` and carries the merged header; `?expand_aliases` is `no-store` with the merged header when the body is marked routed. When the merged fetch fails, the gateway falls back to the signed pair (fetched once by the shared fetch on a cold cache) without storing it as merged. Concurrent misses share one detached fetch; a failure is shared for 5 s. `?include_routed` has its own per-IP public-stats bucket (60/min). Swarm budget pricing (at most 60 s old; up to 300 s on the signed fallback) and discovery price ranking read the shared merged view; the OpenRouter listing stays signed-only. The merged view and the signed pair are cached separately and can disagree for up to 300 s. Deploy order: every gateway colour serving this view before any catalog release removes a signed row that stays priced by a routed row. The signed `/v1/rate-card` and `/v1/rate-card.sig` bytes are unchanged.

**Change log v0.9.144 (2026-12-18):** §5.3: each `GET /v1/models` entry whose catalog model has a `[serving]` table (SPEC-010 catalog, `catalog/models/**/*.toml`) carries top-level `quantization`, `quantizations` (only when `quantization` is `mixed`) and `precision_source`, the same values `catalog/dist/verified-models.json` publishes as `serving`. Entries without `[serving]` omit all three. The gateway sets them from a table that `model-verify -write` compiles from the catalog (`gateway/internal/config/serving_precision_gen.go`, drift-checked with the other generated artifacts) and drops any value the coordinator sends. They are upstream-declared, not measured, and name no supplier, checkpoint, endpoint or weights repository. `GET /v1/openrouter/models` is unchanged: its fixed `quantization` covers Mac-pool weights, which never have `[serving]`.

**Change log v0.9.143 (2026-12-18, Related: MalibuAI/malibu-core#300):** Add `SPEC-006-R040` and §6.6a: RFC 8628 device authorization behind `features.device_auth` (default off; enable once every gateway colour runs this binary and the Console connect page is live). A CLI or agent calls `POST /v1/auth/device/start`, the buyer approves the shown code on the Console connect page (`POST /v1/auth/device/lookup` and `/approve`, bearer-authenticated), and the client's next `POST /v1/auth/device/poll` returns a new API key for the buyer's account exactly once. Only the SHA-256 of the device code is stored, and no key is stored: the poll that collects the key inserts it in the same transaction that deletes the authorization. Approving needs an unrestricted key (`SPEC-052-R006`), revoking the approving key withdraws the approval, accounts hold at most `max_active_keys_per_account` active keys, and `GET /v1/keys` labels device keys with their client.

**Change log v0.9.142 (2026-12-18, Related: MalibuAI/malibu-core#338):** `SPEC-006-R038` item 3 mirrors the remaining buyer-visible legacy response headers: `X-MacProvider-Streaming-Mode`, `-Model-Disclosure`, `-Pool-Manifest-Core-Digest`, `-Privacy-Class`, `-Privacy-Assurance`, `-Response-Encryption`, `-Requested-Privacy-Mode`, `-Effective-Privacy-Outcome`, `-Request-Encryption-Scope`, `-Relay-Blind-Retry-Action`, `-Dedupe` and `-Gateway-FirstByte-Unix-Ms` now also arrive as `X-Malibu-*` with every value copied, in gateway responses and the local privacy proxy; the legacy headers stay and are authoritative. `X-MacProvider-Receipt` stays unmirrored to keep the SPEC-015 AC-15 edge header budget. Item 5: CORS exposes only the original four mirrors, so no header becomes newly readable by browser scripts. Item 6: an explicit `owned_by: macprovider` (any case) in static routed or media model config reports `malibu`, like discovery; every other operator value is kept.

**Change log v0.9.141 (2026-12-17, Related: MalibuAI/malibu-core#347):** Define the TEE route origin once (§5.4.7 item 2): the scheme, host and port of `ehbp_upstream_url`, with scheme and host case-insensitive, an omitted port read as the scheme's default (`443`/`80`), path and fragment ignored, and a non-ASCII host never matching. `X-Malibu-Trust: tee` and `zdr`, `X-Malibu-Sort: privacy` and the `X-Malibu-TEE` header (§5.4.8) all use it, so `https://h` and `https://h:443` are now the same TEE leg (before, that mismatch was refused or left unmarked). Other differences still fail closed.

**Change log v0.9.140 (2026-12-17):** Add operator-bearer `GET /admin/metrics`. It serves the same Prometheus text as `/metrics` does for an operator-authorized caller, for deployments whose edge forwards `/admin/*` but not `/metrics`. Only the operator bearer is accepted: any caller without it gets `401` whatever the method, a direct loopback caller included (unlike `/metrics`). An operator using another method gets `405`. The response is `Cache-Control: no-store`. `/metrics` itself is unchanged.

**Change log v0.9.139 (2026-12-17):** §5.6 gateway `/poolz` status bridge: a failed `/poolz` read no longer flushes the cache at once. The last good answer stands in for up to 60 seconds; refetches after a failure are spaced at least 2 seconds apart; one shared fetch runs at a time, detached from the calling request and bounded at 10 seconds (body included), and a caller waits for it only when it has no answer younger than 60 seconds, giving up at its own deadline. With no good answer younger than 60 seconds, or when `/poolz` rejects the operator key (`401`/`403`), the cache is flushed and callers get the error (fail closed, as before). While `/v1/status` reports the coordinator up, `coordinator.checked_at` is the time of the last successful read and can lag by up to 60 seconds. Operator-only `/metrics` adds `gateway_poolz_fetch_errors_total` and `gateway_poolz_stale_served_total`.

**Change log v0.9.138 (2026-12-17):** `SPEC-006-R030` item 5 gains an optional bounded wait for routed concurrency slots. New `router_backend.slot_queue_max_wait_ms` (`[0, 30000]`) and `router_backend.slot_queue_max_depth` (`[0, 512]`), both default `0` and set together (both `0` or both above `0`). With both at `0` nothing changes: a request without a free global and per-model slot is refused at once with `429` `routed_backend_busy`, and `/metrics` is unchanged. With both set, such a request waits in one FIFO queue for at most the max wait. A freed slot goes to the oldest waiter whose model has room, so waiters of one model are served in arrival order and a full model never blocks another model's waiters. One account holds at most 2 places (resumed requests included). A request body above 4 MiB never queues, and queued requests together hold at most 256 MiB of request body. The per-account limit (`account_concurrency_exceeded`) never waits and is still checked first; a waiting request counts against it. These never wait: spillover attempts, `models[]` fallback candidates other than the last, demo subjects, instant-signup-bounded accounts, and the Unlimited pre-admit probe past the account limit. A request that already held a slot and gave it back (the Unlimited handoff of v0.9.126, the slow-lane pace wait) waits again ahead of requests that never held one, in its own arrival order, so an Unlimited request can wait at most twice. EHBP routed dispatch uses the same queue. After the first wait the gateway re-checks the client and re-reads the clock and breaker and cooldown state before admission; the dispatch journal record is stamped with the time after any wait. A full queue, an expired wait, or a gateway drain (SIGTERM wakes every waiter and stops new ones queueing) answers the same `429` `routed_backend_busy` with `Retry-After` set to the max wait rounded up to whole seconds (at least 1), or `1` while draining. A client that disconnects while waiting leaves the queue at once, gets no answer and is recorded as `client_disconnect`. While the queue is on, operator-only `/metrics` (loopback or operator bearer) adds `gateway_routed_slot_queue_enabled`, `gateway_routed_slot_queue_depth`, `gateway_routed_slot_queue_depth_max`, `gateway_routed_slots_in_use`, `gateway_routed_slot_queue_total{outcome}` (`granted`, `timeout`, `cancelled`, `drained`, `queue_full`, `account_queue_full`, `bytes_full`, `refused_no_wait`) and the `gateway_routed_slot_queue_wait_ms` histogram of granted waits. An older gateway refuses to start with the new keys, so remove them before rolling back.

**Change log v0.9.137 (2026-12-17):** Add operator-bearer `GET /admin/signups/summary?days=N` (`N` 1 to 366, default 30; anything else is `400 invalid_days`; other methods `405`). It counts `signup_events` rows (append-only; one per account created through GitHub or Google OAuth, wallet sign-in or `POST /v1/signup/instant`; keyless prepaid accounts from `POST /v1/balance/account` write none and are not counted) grouped by signup source: `instant` (`instant_email`), `oauth` (`github`, `google`), `wallet` (`evm`, `solana`) and `other` (any other provider). The response carries `generated_at`, `days`, `sources`, `all_time` (`total`, `by_source`) and `daily`, one entry per UTC date from `N-1` days ago through today, oldest first, zero-filled, each with `date` (`YYYY-MM-DD`), `total` and `by_source`. It is aggregate-only (no account id, identity, email, IP or raw provider name) and sent with no-store cache headers. New permanent codes: `invalid_days`, `signup_summary_unavailable`, `signup_summary_failed`. Read-only: no admission, dispatch, slot or settlement change.

**Change log v0.9.136 (2026-12-17, Related: MalibuAI/malibu-core#294, MalibuAI/malibu-core#338):** Add `SPEC-006-R039` and §5.4.8. (1) Every response served by a model's attested TEE route carries `X-Malibu-TEE`: `v=1`, then `ehbp=rfc9458; attestation=client-verify` (EHBP-sealed) or `ehbp=none; attestation=none` (plain HTTPS), then `upstream=tls-unmeasured`; clients ignore unknown keys and values and do not depend on order. The gateway never claims a verified attestation (SPEC-054 §1); a plaintext request to a `-tee` model that fails over to a non-TEE leg carries no header. `X-Malibu-TEE` joins `Access-Control-Expose-Headers`. (2) The `X-Malibu-*` response namespace is gateway-owned: the coordinator response copy drops every upstream `X-Malibu-*` header unless it is on an allowlist, which is empty.

**Change log v0.9.135 (2026-12-17):** Add unauthenticated `GET /v1/speed` (and `HEAD`), the Unlimited Plan landing-page speed strip. It reports the rolling 24h `median_tok_s` (p50 decode rate, one decimal), `p50_ttft_ms`, `p95_ttft_ms`, `window_hours` (`24`), `sample_count` (successful requests in the window), `model` (canonical public model ID) and `updated_at` for the Unlimited Plan's covered model only (first `unlimited.covered_models` entry of the plans catalog, read through the gateway's existing 5-minute plans catalog cache). Values come from the same bounded in-memory per-gateway-instance aggregator as `GET /v1/stats/models` (no new hot-path writes, no database read); the three metric fields are omitted, never `0` or `null`, below 20 samples. **What the numbers measure:** model-wide timings of one served upstream attempt of the covered model, pooled across every traffic class on that model (pay-as-you-go included) and every upstream leg that served it, including legs Unlimited traffic may not use; they exclude Unlimited slot waits, the slow-lane pace hold (up to 2 minutes) and failed failover attempts, and are not an Unlimited-only series. The encoded answer is cached for 60s (`Cache-Control: public, max-age=60, s-maxage=60, stale-while-revalidate=60`) and refreshed by one in-flight refresh outside the cache lock, during which readers get the stale answer (a reader with none waits for the refresh or its own cancellation, and a reader that stops waiting gets a `Cache-Control: no-store` `503`), is CORS-enabled for the configured origins, shares the per-IP public stats rate limit, and carries no prompts, account, IP, provider or upstream identifiers. When the catalog cannot be read (transport error, non-`200`, or an unparseable body) it keeps using the last covered model it resolved; a catalog that answers with an empty `covered_models` clears that model and publishes no model or metrics. With no model it answers `503` `speed_unavailable` (new retryable code, `writeError` envelope with `retryable: true` and `param`, `Retry-After`), cached for 15s.

**Change log v0.9.134 (2026-12-17, Related: MalibuAI/malibu-core#40):** Add `SPEC-006-R038`, clean `X-Malibu-*` wire branding with backward compatibility. Every buyer request header `X-MacProvider-Pool-Select`, `-Privacy-Mode`, `-Engine-Select`, `-Retry`, `-Conversation`, `-Session-Signature` and `-Session-Timestamp` gains an `X-Malibu-*` alias; on the buyer routes (`/v1/*`, `/auth/wallet-sessions*`) the gateway folds the alias into the legacy header before the handler runs and fails closed with `400` `conflicting_header_alias` (new permanent code) when an alias repeats or differs from a legacy header sent with it. Wallet-session signatures keep covering the semantic headers under the legacy names, so SDKs sign `X-MacProvider-Conversation` / `X-MacProvider-Retry` whichever spelling they send. Buyer responses carry `X-Malibu-Privacy-Mode`, `X-Malibu-Privacy-Mode-Disclosure`, `X-Malibu-Route-Trace` and `X-Malibu-Engine` mirroring the validated legacy headers, which stay. Ingress stripping also covers `X-Malibu-Internal-*`, `X-Malibu-Prepaid-*` and the gateway-only `X-Malibu-Traffic-Class`. `GET /v1/models` entries report `owned_by: malibu` (a legacy `macprovider` is normalized). Wallet-session routes require exactly one timestamp and one signature value. `SPEC-006-R020`: the route-trace `engine` member follows SPEC-002 v1.6.54 (adds `llamacpp_cuda`, `vllm_cuda`, `sglang_cuda`, `tee_enclave`, `router_upstream`); `SPEC-006-R028` demand rows keep their stored engine subset and record any other class as `unknown`.

**Change log v0.9.133 (2026-12-15, Related: MalibuAI/malibu-core#268):** `SPEC-006-R030` item 3 and EHBP routed dispatch: when `POST /internal/routed-billing/admit` refuses an un-clamped request with `402 insufficient_balance`, `429 allowance_exhausted`, or `402 key_budget_exceeded` and `max_output_tokens_bound > 1`, the gateway generates a fresh `hold_id` (`rh_` + 32 hex chars) and retries admission once with `clamp_output_tokens: true` and `hold_id` under the same `request_id` (SPEC-005 v0.6.46, Part 1 PR #269). If admitted with `0 < max_output_tokens <= max_output_tokens_bound`, the gateway enforces that ceiling in the rebuilt upstream request (updating `/v1/responses` `response.max_output_tokens`, reset across `models[]` fallback attempts, and EHBP `X-Malibu-Max-Tokens`) and settlement bounds. Invalid bounds retry zero-credit close by `hold_id` (with hold-scoped `EffectRoutedClose` journal fallback) and fail closed (`503`); older-coordinator `400 invalid_request_body` preserves the initial refusal; ambiguous transport/5xx retry failures best-effort cancel by the generated `hold_id` (`admit_retry_ambiguous`) with hold-scoped `EffectRoutedClose` journal fallback gated by `max(grace, routedBillingTimeout+10s)` across periodic/startup/peer recovery so slow coordinator commits are caught without colliding with buyer `request_id` retries.

**Change log v0.9.132 (2026-12-15, Related: MalibuAI/malibu-core#272):** Add optional Google OAuth 2.0 / OIDC sign-in rail (§6.1a), disabled by default (`auth.google_oauth_enabled: false`). When enabled, mounts `GET /auth/google/start` and `GET /auth/google/callback` with isolated session cookie (`mp_google_oauth_session`, `Path: /auth/google`), `/auth/google/callback` allowlist path isolation (`400 oauth_callback_not_allowed`), minimal OIDC scopes (`openid email profile` checked by `GoogleScopesAllowed`, else `oauth_scope_forbidden`), immutable OIDC `sub` mapped to `provider = "google"` (`quota_class = "default"`, no email auto-merge with GitHub or instant accounts), `email_verified` gating before storing or backfilling deliverable email, GitHub-only `seller_bind` rejection (`400 oauth_action_unknown`), isolated `signup_google` / `signup_google_subnet` / `signup_google_global` signup caps (`quotas.google_signup_*`), coordinator `gateway-policy` schema parity for those three quota fields, and `auth: {github, google}` on `GET /v1/status` (§5.6).

**Change log v0.9.131 (2026-12-15, Related: MalibuAI/malibu-core#251):** Add `SPEC-006-R037`, reasoning-effort model suffix aliases (`<model>-<effort>` for `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`) across `POST /v1/chat/completions`, `POST /v1/responses`, `POST /v1/messages`, and `GET /v1/models`. Exact model IDs/aliases take strict precedence over suffix parsing, unsupported or non-reasoning routes fail closed without stripping, conflicting explicit reasoning parameters return `400` `invalid_request`, downstream admission/billing/slot/trust/override checks always use the canonical base model ID, `GET /v1/models` annotates `capabilities.reasoning_aliases` by default without inflating `data[]`, and `GET /v1/models?include_reasoning_aliases=true` returns additive per-effort alias entries without mutating the cached default payload.

**Change log v0.9.132 (2026-12-16):** Extend `SPEC-006-R036` (`macprovider.gateway-policy.v1`) with optional bounded `public_model_ids` (`map[string]string`, clean public alias -> canonical routed catalog key) and `demand_model_ids` (`[]string`, additional demand telemetry IDs), each capped at 256 entries, validated against strict lowercase slug patterns, rejecting `default` and any `pool` path segment, and failing closed against overriding compiled baseline `public_model_ids_gen.go` keys. The gateway merges both overlays into its immutable per-request `RuntimePolicy` (`Server.policy()`) for `/v1/models`, routed backend dispatch (`routerBackendManager.matchModel`), `/v1/stats/models`, demand telemetry, and funnel metrics, falling back to compiled tables when runtime policy is disabled or unset. **Rollout order:** gateways MUST be upgraded before the coordinator emits `public_model_ids` or `demand_model_ids` in a signed `macprovider.gateway-policy.v1` envelope, because older gateways enforce `DisallowUnknownFields` and retain their prior policy snapshot if unknown top-level keys are present.

**Change log v0.9.130 (2026-12-15, Related: MalibuAI/malibu-core#222):** Quota-refill email (v0.9.123). New `notifications.max_sends_per_run` (default `0`, no cap; must be `>= 0`): once the UTC day's send attempts (`email_notification_log` rows with status `sent` or `failed`, so restarts, retry runs and both gateway colors share it; colors racing can overshoot by the sends in flight) reach it, the day's run stops and the remaining candidates stay unclaimed; checked before the coordinator balance read. A dry run counts its own would-be sends. A Resend `401` or `403`, or a `4xx` whose error `name` is `daily_quota_exceeded` or `monthly_quota_exceeded`, is not retried and ends the day's run; that process starts no retry run that day (a restart or the other gateway color inside the send window makes one more attempt before stopping again). The account that hit it is logged `failed`; the rest stay unclaimed. Other `429` and `5xx` answers are retried as before. New operator-bearer `GET /admin/notifications/stats`: `email_notification_log` row counts per UTC day (today and the 7 days before), template and status (`sent`, `failed`, `skipped`; a send still in flight reads `failed`), plus `enabled`, `dry_run`, `send_hour_utc`, `send_minute_utc` and `max_sends_per_run`; no account id, email, provider message id or provider error. New permanent codes `notification_stats_unavailable` (`503`) and `notification_stats_failed` (`500`). The production compose moves the send time from 05:00 to 00:05 UTC.

**Change log v0.9.129 (2026-12-15, Related: MalibuAI/malibu-core#250):** Amend `SPEC-006-R030` Chat Completions custom tools (`type: "custom"`). On routed models where `tools: true` and `custom_tools: false` (including `openai/gpt-6.2-astra` and other routes without native Chat `type: "custom"` passthrough), `POST /v1/chat/completions` now validates and emulates declared `type: "custom"` tools as standard `type: "function"` tools accepting one string argument `input` (forwarding any validated grammar definition in the function description, matching `/v1/responses`), rewrites matching `tool_choice` (`{"type":"custom",...}`) and assistant-history custom `tool_calls` to function form upstream, rejects duplicate or cross-type tool name collisions with `400` `invalid_tools`/`invalid_tool_choice`, and translates returned tool calls back to `type: "custom"` (`{"name":...,"input":...}`) in both non-streaming JSON and streaming SSE responses. Routes with `tools: false` and malformed custom tool declarations still fail closed with `400`.

**Change log v0.9.128 (2026-12-15, Related: MalibuAI/malibu-core#186):** Add `SPEC-006-R036`, the signed RAM-only dynamic gateway runtime policy plane (`macprovider.gateway-policy.v1`). Decouples Phase 1 operational tuning knobs (`limits.*`, `quotas.*`, `capacity.*`, `retry_503.*`, `routing.sticky_*`, `timeouts.*` except boot-measured transport dial/header timeouts and the policy poller call itself, plus `auth.wholesale_account_ids`) from the measured Phala TEE `compose_hash` while keeping all security, privacy, ZDR, EHBP, CORS/OAuth, proxy CIDR, routing, settlement, notification, storage, kill-switch, and RPC/secret controls strictly boot-measured. The coordinator serves `GET /internal/gateway-policy` over mTLS + service bearer auth (loaded at boot and reloadable on `SIGHUP`), returning an Ed25519-signed `GatewayPolicyEnvelope` (or `404` `gateway_policy_not_configured` when unset). When `runtime_policy.enabled` is true, the gateway verifies signatures over the domain-separated prefix `"macprovider.gateway-policy.v1\n"` against its measured `runtime_policy.signing_public_keys`, rejects unknown/excluded fields (`DisallowUnknownFields`), negative numbers, expired payloads, rollbacks, or same-version SHA-256 conflicts, enforces hard enclave safety clamps and cross-field timeout/reservation invariants, hot-swaps an immutable `RuntimePolicy` in RAM via `atomic.Pointer` (falling back to measured compose defaults on cold start if unconfigured or unreachable, with zero `gateway.db` persistence), rebalances `limits.model_shared_concurrency` wait queues atomically, and exposes `GET /admin/policy`, `POST /admin/policy/reload`, `/healthz` (`policy_version`, `policy_sha256`), and `/metrics` (`macprovider_gateway_policy_*`).

**Change log v0.9.127 (2026-12-14, Related: MalibuAI/malibu-core#212):** §2.7 lists all four stored kill switches, adding `instant_signup_off` (SPEC-006-R031) and `seller_marketplace_off` (SPEC-056-R006).

**Change log v0.9.126 (2026-12-14, Related: MalibuAI/malibu-core#224, MalibuAI/malibu-core#231):** Unlimited Plan on routed models (SPEC-005 Appendix I). When the coordinator admits a routed request with `unlimited_applied`, the gateway releases its general routed concurrency lease and moves the request into the account's 2 Unlimited slots, counted apart from `quotas.account_concurrency`, so Unlimited agents never block the same key's other routed calls. If both slots are busy, up to 2 waiters queue for up to 10 s unless `X-Wait-For-Slot: false` asks to fail fast; excess or timed-out requests answer `429` `plan_slots_busy` (retryable, `Retry-After: 1`, `X-RateLimit-*`) and close the zero-bound hold at zero tokens (coordinator-originated `plan_slots_busy` maps to the same `429` response). The upstream request carries `X-Malibu-Traffic-Class: unlimited`, set only by the gateway (routed upstream requests forward no client headers, so a client copy never reaches the relay routing layer). Multi-upstream routed models restrict `unlimited_applied` traffic to `unlimited_eligible` or `/_relay/` targets in configured order (failing closed to `503` `unlimited_capacity_unavailable` if none qualify). When the relay routing layer refuses Unlimited traffic with `503` `unlimited_capacity_unavailable`, the gateway surfaces `503` `unlimited_capacity_unavailable` (`Retry-After: 5`, retryable) without failing over or penalizing the upstream circuit breaker for standard traffic. Unlimited requests are never routed to seller offers, never use hedged racing, and fail closed (`503` `unlimited_capacity_unavailable` after closing the zero-bound hold) on EHBP routes. For up to 5 minutes after an Unlimited admit acquires a slot, and until a normal admit or `402` balance refusal on that model, the account is not bounded by `quotas.free_account_concurrency`, `limits.model_shared_concurrency`, or instant-signup concurrency caps on that covered model, because the fee leaves subscribers with a $0 balance; up to 2 bounded pre-admit probes per account prevent cold or expired entitlement caches from locking out Unlimited calls behind general or free concurrency caps.

**Change log v0.9.125 (2026-12-14, Related: MalibuAI/malibu#225):** A video model with `input_reference: true` takes a start frame on `POST /v1/videos` as the multipart file part `input_reference` (`SPEC-006-R033` item 2a). The upstream accepts a frame only as an https URL it downloads, so the gateway holds the validated image in memory only and serves it at an unguessable capability URL on the buyer host. Held frames share one memory budget, with a per-account limit. A frame is dropped on a failed create, a decided close, after 15 minutes or after 5 fetches. It is served only as its sniffed image type, with `nosniff`, `no-store` and `Content-Security-Policy: sandbox`, and its path is never logged. `GET /v1/models` reports `capabilities.input_reference` per model. Billing is unchanged: a start frame does not change a job's price.

**Change log v0.9.124 (2026-12-14, Related: MalibuAI/malibu#225):** Media buyer prices are published. The coordinator serves unauthenticated `GET /v1/media-rate-card` from `billing.media_rate_card`, the table media holds are priced from, and the buyer host serves its rows for the media models it routes (§4.2). `GET /v1/models` adds a `pricing` object to each routed image and video entry it can price (`SPEC-006-R032` item 9, `SPEC-006-R033` item 12), so a client can show an exact estimate before it submits a job. Media rows never enter the signed `/v1/rate-card`, whose key set is closed (SPEC-023 FeedSchema-A).

**Change log v0.9.123 (2026-12-14, Related: MalibuAI/malibu-core#208):** GitHub OAuth requests `read:user user:email` (was `read:user`). When `/user` returns no public email or a `@users.noreply.github.com` alias, the gateway reads `auth.oauth.github.emails_url` (default `https://api.github.com/user/emails`) with the same callback-local token and stores the first primary verified non-noreply address, else any verified non-noreply address, else none; a failure of that call never fails the sign-in, and the token is still not persisted. A returning GitHub sign-in fills a stored email that is empty or a noreply alias and never overwrites a deliverable one. New optional daily quota-refill email (`notifications.*`, off by default; Resend over HTTPS): at `send_hour_utc:send_minute_utc` (default 00:05 UTC, starting or resuming no later than 3 hours after), one email per account per UTC day (send lock `UNIQUE(account_id, template, day_utc)` in `email_notification_log`), only to active `quota_class: "default"` accounts with a GitHub identity and a verified non-noreply email, at least `min_tokens_used_yesterday` (default 500000) free-quota tokens on the previous UTC day (aggregate `usage_events` totals only, no request content), no paid funding (no prepaid, instant-funded or allowance marker, no allowance-funded request still on record, and a coordinator balance read showing no credit, held credit, payment ever made or payment dispute; a failed or unreadable read leaves that account unclaimed for a retry run 10 minutes later, and 5 failures in a row stop the run; balance reads are paced at 10 a second and candidates are paged by account id), quota-refill mail not turned off, and fewer than `max_consecutive_unengaged` (default 3) sends in a row without API use since the previous send. Never instant-email, wallet or keyless prepaid accounts. The unengaged rule is defense in depth: the usage rule already implies API use since any earlier send. Unsubscribe and account status are re-read right before each send. Not sent while the all-public kill switch or buyer hold is on. `dry_run` logs would-be sends by account id and takes no send lock. Resend `429`/`5xx` are retried at most twice (bounded `Retry-After`) under the same `Idempotency-Key`. Every email carries RFC 8058 `List-Unsubscribe` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click`. New public `GET` and `POST /v1/notifications/unsubscribe?token=...` (served whenever `notifications.unsubscribe_hmac_secret` is set, and exempt from the all-public kill switch and buyer hold): a stateless HMAC-SHA256 token valid 90 days; `GET` changes nothing (mail scanners prefetch links) and answers a small HTML page whose button POSTs; `POST` turns the mail off idempotently and answers plain text (HTML when the client accepts it); a bad, tampered or expired token answers one generic `400`. New authenticated `GET` and `PATCH /v1/account/notifications` (`{"quota_refill_enabled": bool}`, plus read-only `email_on_file`; the address itself is never returned). New codes: `notification_settings_unavailable` (retryable, `503`), `invalid_notification_settings` (permanent, `400`).

**Change log v0.9.121 (2026-12-13, Related: MalibuAI/malibu-core#171):** Harden `parsePrepaidBalance`, serialize under `fundingStateMu[64]` (`fundingGen`/`fundingWriteAcct`), gate `handleBalance` on 200 + `prepaidObs`, coalesce probes, 503 media gate.

**Change log v0.9.120 (2026-12-13):** Wallet-only accounts (`acct_*`, `evm`/`solana` only) unlock `quota_class: "default"` (`1M` daily free tokens) via: (1) `POST /v1/auth/wallet/verify` configured HTTPS RPC checks (or HTTP loopback; proxy-free) after read-only checks of active wallet eligibility, no prior Stripe dispute revocation, `wallet_free_grant*` caps, and per-IP/account probe throttling (`eth_getTransactionCount >= 1`, ETH >= `0.002`, USDC >= `$5`, Base ETH/USDC requiring `latest` + `base_lookback_blocks` default `43200`, SOL >= `0.05` / Solana USDC >= `$5`), failing closed on errors/timeouts; (2) net real `paid >= min_deposit_usd` (`$1.00`, excluding promo credits and disputes/clawbacks) on `/v1/balance*`, `probePrepaidBalanceAndNote`, and `/v1/webhooks/stripe` (excluding `prepaid_*` and downgraded non-wallet accounts). Unlock/revocation `audit_events` commit atomically; Stripe disputes/clawbacks permanently block Option A/B re-promotion, and refunds below `min_deposit_usd` revoke deposit-only unlocks while keeping on-chain unlocks.

**Change log v0.9.119 (2026-12-13, Related: MalibuAI/malibu-core#67):** Image prompts on `POST /v1/images/generations` and `POST /v1/images/edits` are at most 4000 bytes of UTF-8 text (was 32000 characters), and an edit takes at most 4 input images, the optional `mask` included (was 16 plus a mask). Images are priced per output image while an upstream may also bill the prompt and input images, so both are bounded (`SPEC-006-R032` item 2). Over either bound the request answers `400` `invalid_request` before billing or the upstream. Video prompts keep their 32000 limit. `router_backend.image_models[].api_key` and `video_models[].api_key` accept `env:` references like the other router-backend keys; an unset or empty variable fails startup.

**Change log v0.9.118 (2026-12-13):** Newly created wallet sign-in accounts (`evm` / `solana`) start with `quota_class: "prepaid"`, `daily_tokens_limit: 0`, and `billing_class: "prepaid"` (zero daily free token quota; inference requires funding a prepaid/promo balance, while GitHub OAuth sign-in provisions its own `default` free-tier account). A one-shot startup backfill gated by `runtime_config` (`migration.wallet_only_prepaid_quota.v1`) moves pre-existing wallet-only accounts from `default` to `prepaid` once while preserving dual-identity accounts (`default`) and subsequent manual `quota_class` overrides across restarts and returning wallet logins (no self-serve linking restores `prepaid` back to `default`). Prepaid-only accounts (`prepaid_*` and `quota_class: "prepaid"`) are exempt from `quotas.free_account_concurrency` / `timeouts.free_stream_max_seconds` and fail fast before media slot/journal acquisition when unfunded. When `daily_tokens_limit == 0`, HTTP `429 quota_exhausted` states that the account has no daily free token quota and directs callers to fund their balance or sign in with GitHub.

**Change log v0.9.117 (2026-12-13, Related: MalibuAI/malibu-core#66):** `GET /v1/videos/{id}/content` follows an upstream redirect to the file on an asset host (`SPEC-006-R033` item 8): at most 3 hops, https only, no userinfo, the upstream key sent only to the configured upstream host and port, other hosts reached only on port 443 and dialed only at public addresses, and no `Referer` on any hop. Every other upstream video call still follows no redirect. New optional `router_backend.video_models[].content_ttl_s` (0, or 28800 to 2592000; the 8-hour floor outlasts the 6-hour media hold reap, so content cannot expire before a decided job's charge): when an upstream reports a completed job with no `expires_at`, the content stays downloadable for that long from the upstream's `completed_at` (or from when completion is observed, if the upstream reports none or a future one) (`SPEC-006-R033` item 8).

**Change log v0.9.116 (2026-12-13):** Split the daily signup caps by rail. GitHub OAuth signups count against `quotas.github_signup_accounts_per_ip_per_day` (default 20, surface `signup_github`), `quotas.github_signup_accounts_per_subnet_per_day` (default 40 per IPv4 /24 or IPv6 /48) and `quotas.github_signup_global_per_day` (default 2000); wallet sign-in against `quotas.wallet_signup_accounts_per_ip_per_day` (default 10, surface `signup_wallet`), `quotas.wallet_signup_accounts_per_subnet_per_day` (default 40) and `quotas.wallet_signup_global_per_day` (default 1000); `POST /v1/signup/instant` against `quotas.signup_accounts_per_ip_per_day` (default 3, surface `signup_instant`) plus its existing subnet, email and global caps. Keyless prepaid accounts keep that per-IP value on the shared `signup` surface. Each rail checks the capacity tier and all its caps in the transaction that creates the account and writes a slot in each only when the account is created; a refusal or a failed create spends nothing. Signup events recorded before a rail's first reservation on an address count toward that rail only. Amend `SPEC-006-R031` caps: checked global first, then per IP, per subnet and per email, in the transaction that creates the account; the capacity tier is re-read in that transaction; an attempt for an existing email, once the creation caps pass (a full creation cap answers `429` first, so probes never exceed creation), spends that email's slot and one slot in each probe bucket (`instant_signup_probe` per IP, limit `signup_accounts_per_ip_per_day`; `instant_signup_probe_subnet`, limit `instant_signup_per_subnet_per_day`; `instant_signup_probe_global`, limit `instant_signup_global_per_day`) and past a probe cap answers `429` instead of `409`. `GET /auth/github/callback` failures after `return_to` is validated (`signup_rate_limited`, `capacity_signup_closed`, `oauth_exchange_failed`, `oauth_scope_forbidden`, `account_create_failed` and other account errors) redirect `302` to `return_to?error=<code>` instead of answering JSON; an invalid state or a `return_to`/callback outside the allowlist stays `400`. Add operator-bearer `GET /admin/signup-metrics`: accounts created per provider over 1h/24h, live 24h rows per signup surface with limits and saturation of the global caps, in-memory `signup_rate_limited` counts per rail (15m/1h/24h, per gateway process, reset on restart) and the capacity tier; no IP, email or account id. New permanent codes: `signup_metrics_failed`, `signup_metrics_unavailable`. Transition: for 24h after the deploy (and during a blue/green drain, where the old process counts only the shared `signup` surface), an address can get a few more signups than the new caps allow; IPv6 signups recorded before the deploy are keyed by full address in `signup_events` and are not matched against the new /64 buckets; and rows every rail wrote to the shared `signup` surface before the deploy still count against the keyless-prepaid per-IP cap, as they did before. These effects end when the 24h window rolls over.

**Change log v0.9.115 (2026-12-13, Related: MalibuAI/malibu-core#40):** New permanent buyer error code `zdr_stateful_unsupported` (`400`, `invalid_request_error`): an EHBP request to a strict ZDR TEE route carried stored state or a third-party feature the enclave cannot honour (`previous_response_id`, `conversation`, `container`, `mcp_servers`, `prompt`, `web_search_options`, `plugins`, `store: true`, `background: true`, or a hosted tool; SPEC-054-R009). New permanent code `enclave_cache_route_unsupported` (`400`): an endpoint other than `/v1/chat/completions` on a TEE route that uses the enclave cache. Neither is retried or failed over.

**Change log v0.9.114 (2026-12-13, Related: MalibuAI/malibu-core#40):** Add `SPEC-006-R035` and §5.4.7: the request header `X-Malibu-Trust` (`standard`, `zdr`, `relay-blind`, `tee`) selects a trust tier independently of the model id on `/v1/chat/completions`, `/v1/responses` and `/v1/messages`, plaintext and EHBP. `tee` serves only the model's attested TEE route (a base model id resolves to its `-tee` route, which is what is billed); `zdr` serves only routed legs an operator flagged `zdr: true` or the attested TEE route; `relay-blind` is `X-MacProvider-Privacy-Mode: relay_blind_required`. Every tier except `standard` fails closed with `400` `privacy_mode_unsatisfied` and never reaches the provider fleet or another leg. New permanent code `invalid_trust_header` (bad value, or a contradicting privacy mode or sort). `tee`/`zdr` also refuse relay-blind envelopes, the privacy class and relay-blind-required accounts, and only use legs equivalent to the billed model. The tier is echoed in the `X-Malibu-Trust` response header on routed and EHBP TEE responses. Media and swarm routes refuse any tier other than `standard`. An explicit `-tee` model id without the header is unchanged and keeps its configured failover.

**Change log v0.9.113 (2026-12-13, Related: MalibuAI/malibu-core#62, MalibuAI/malibu#225):** `GET /v1/models` lists the configured `router_backend.image_models` and `video_models` (`SPEC-006-R032` item 9, `SPEC-006-R033` item 12) with `modality`, `output_modalities` and request-token `capabilities`, so clients can discover media models. Upstream ids, base URLs and keys are never listed, and a media entry never shadows a listed chat model. The chat-only `capabilities.tool_choice: []` default is no longer added to media entries. Clients that treat every listed model as a chat model must filter on `modality` (Malibu Console does so); deploy the client filter before enabling media models.

**Change log v0.9.112 (2026-12-13, Related: MalibuAI/malibu-core#169):** `GET /v1/activity` (§5.5.2, `SPEC-006-R034`) lists every buyer request: router-backend requests (including TEE) and image and video jobs join fleet requests, read from their settled routed and media billing line items, under the same sealed cursor, which now holds a position in each of the three lanes and the walk's snapshot, and pages them as one deterministic merge, newest recorded first, that lists the same rows in the same order at any page size. Rows gain `kind` (`text`, `image`, `video`); `http_status` is `null` for routed and media rows, which record none. A routed or media row's `cost_usd_micros` is its line item's charge when prepaid funded (`null` when allowance funded), `total_latency_ms` runs from admission to settlement, `cache_savings_usd_micros` of a routed row is recomputed with the routed charge formula and the rates frozen on the line item (`null` for media), and `failure_reason` is a registered buyer-visible code. A failed fleet attempt that reached no provider and spilled over to the routed lane under the same request id is listed once, as its routed row, when that routed row is in the walk's snapshot and window (under a `model` filter, only when the routed row matches it); the `key_id` and `status` filters then apply to the routed row alone. A fleet retry written mid-walk no longer hides an older attempt the walk has not reached. A cursor whose window start is more than a day older than the retention is `400` `invalid_cursor`. The `key_id`, `model`, `status` and `window` filters apply to every lane. New coordinator index `idx_routed_charges_account_id` on `routed_billing_charges(account_id, charge_id)`, created at coordinator start; its first build is made on the full-restart path or under a brief buyer hold. Cursors issued before this version are `400` `invalid_cursor`. Ship this version in the same release as v0.9.110 (#168, not yet deployed), so no gateway in production serves `/v1/activity` against a coordinator of another version: a gateway of this version reads a row without `kind` as a fleet `text` row, but an older gateway refuses a `null` `http_status`, and a mixed pair answers `503` `activity_unavailable` (retryable) until both match.

**Change log v0.9.111 (2026-12-12, Related: MalibuAI/malibu-core#155):** Amend §5.4a and SPEC-006-R026 for full Anthropic `/v1/messages` parity and streaming reliability for coding agents (Claude Code) across Claude and non-Claude routed models: (1) `cache_control` markers (`{"type":"ephemeral","ttl"?: "5m"|"1h"}`) on `system`, `tools`, and `messages` blocks are validated; on routed Anthropic Claude upstreams (by upstream model id, per-route opt-out `disable_anthropic_native`) `system`/`messages` breakpoints are preserved behind a per-credential cache-scope block placed first, so cached prefixes are never shared across credentials, while tool-level breakpoints (on every routed surface), `ttl`, and breakpoints on thinking or empty text blocks are not forwarded (cache writes and the scope block bill at the input rate; the scope rotates every 12 hours); they are cleanly stripped without dropping text on OpenAI-compatible upstreams; `usage` surfaces both `cache_creation_input_tokens` and `cache_read_input_tokens` in non-streaming responses and streaming `message_start` / `message_delta` events (with `input_tokens = prompt_tokens - cache_read_input_tokens - cache_creation_input_tokens`); (2) `thinking` (with `signature`) and `redacted_thinking` (`data`) blocks round-trip cleanly across multi-turn tool loops (preserved on routed Claude upstreams via `thinking_blocks` when every block of the message is signed, surfaced only from Claude upstreams, translated to `reasoning_content` without leaking opaque redacted data on OpenAI-compatible upstreams, and surfaced with preserved signatures and block indices in non-streaming and streaming responses); (3) `tool_choice` (`auto`, `any`, `none`, `{"type":"tool","name":...}`) and parallel `tool_use` / `tool_result` (including empty `{}` input and `is_error`) translate losslessly (`tool_choice: {"type":"none"}` does not trigger guaranteed-tool-selection failure handling); (4) `POST /v1/messages/count_tokens` is mounted alongside `/v1/messages` when `features.anthropic_messages_enabled` is true (authenticated, bounded by `limits.request_body_bytes`, zero billing hold/charge, deterministic `{"input_tokens": N}` estimate across `system`, `messages`, `tools`, and `thinking`/`redacted_thinking` blocks); (5) `/v1/messages` streaming keepalives emit valid Anthropic SSE `event: ping` (`data: {"type":"ping"}`) frames on both coordinator and routed streams, mid-stream upstream failures map to valid Anthropic SSE `event: error` frames, and routed streams that abort or terminate with zero reported tokens and zero emitted content blocks refund cleanly (`use_bound: false`).

**Change log v0.9.110 (2026-12-12, Related: MalibuAI/malibu-core#156):** Add `SPEC-006-R034` and §5.5.2: authenticated `GET /v1/activity`, a paginated request inspector over the caller's own requests, newest first, one row per logical request (its latest attempt that reached a provider, else its latest attempt, named by the `X-Request-ID` the buyer got back). Fleet requests only for now: router-backend (including TEE), image and video requests are not listed yet. Query: `limit` (default 25, max 100), opaque `cursor` (sealed and bound to the account; keyset on the coordinator's record order), `key_id` (a key id or its visible prefix, of the caller's own keys only), `model` (matched under the canonical model equivalence, public IDs included), `status` (`all`, `ok`, `error`) and `window` (`24h`, `7d`, `30d`, never earlier than the coordinator's `request_log` retention; `window_start` reports the actual start). Each row carries metadata only: request id, time, public model ID, key id and visible key prefix, TTFT, total latency, decode tokens per second, prompt/cached/completion tokens, exact `cost_usd_micros` and `cache_savings_usd_micros` from billing records, `status`, `http_status` and an allowlisted `failure_reason`. No prompt, completion, header, tool-call, buyer IP, provider, pool or supplier identity, and no raw error text. Relay-blind requests are not listed. A key with a spending budget that cannot manage the account's keys (SPEC-052-R006) inspects only its own requests. Reads are capped at 30 a minute per account. The gateway reads through a new coordinator internal route, `GET /internal/activity/requests`, authenticated by the gateway service token, scoped by a gateway-set account header. New retryable codes: `activity_unavailable`, `activity_rate_limited` (sent with `Retry-After`). New permanent code: `ambiguous_key_id`.

**Change log v0.9.109 (2026-12-12, Related: MalibuAI/malibu-core#152):** Add §5.4.6: OpenRouter-compatible `models` fallback (at most 5 distinct candidates with `model`; pre-stream only; a candidate is retried only after an attempt proven uncharged; buyer-supplied request identities are served by the first candidate only), the `X-Malibu-Sort` header (`latency`, `throughput`, `price`, and fail-closed `privacy` pinned to the TEE route's host), and routed-lane sticky prefix affinity. New permanent code: `invalid_sort_header`; the existing `privacy_mode_unsatisfied` also covers an unsatisfiable `privacy` sort.

**Change log v0.9.108 (2026-12-11):** Amend §5.4. `logit_bias`, `top_logprobs` and `min_p` join the probed-capability rule already used for `logprobs: true`: a request with a non-neutral value routes only to a provider whose live `probed_capabilities` report for the model includes that field. When a provider serves the model but none qualifies, the coordinator returns HTTP 400 `unsupported_sampling_parameter` with `param`. A provider whose runtime does not apply a control MUST NOT report it and MUST reject a non-neutral value before generation or billing, including after relay-blind decryption; coordinators surface that as a non-retryable 400. Malformed values are `invalid_request`. New permanent code: `unsupported_sampling_parameter`.

**Change log v0.9.107 (2026-12-11, Related: MalibuAI/malibu-core#66, #62):** Add `SPEC-006-R033` and §5.14, asynchronous video generation: `POST /v1/videos`, `GET /v1/videos`, `GET /v1/videos/{id}`, `GET /v1/videos/{id}/content`, and cancel by `POST /v1/videos/{id}/cancel` or `DELETE /v1/videos/{id}`, for `router_backend.video_models`. Jobs are billed per second through the media lane. Job metadata (never prompts or video bytes) lives in `gateway.db`, written before the upstream create. Every gateway leases and polls open jobs, decides each job's close once, and re-sends it until the coordinator confirms it; content streams from the upstream, authenticated by the caller's key, only after a confirmed charge. The row is inserted fully synced and then stands in for the journal admit record, which is sealed; recovery seals an admit record whose row exists and refunds one that never reached its row. Jobs stay bound to the upstream they were created at. `SPEC-006-R032` item 5 now points video at R033.

**Change log v0.9.106 (2026-12-11, Related: MalibuAI/malibu-core#125):** `SPEC-006-R032` item 5: image jobs are journaled in the gateway's per-instance settlement journal. A media admit is preceded by a durable record of it, so a crash, drain, lost admit answer or unconfirmed charge is closed by journal recovery on the next pass (or by a blue/green peer) instead of waiting for the stale-hold reaper. If the journal cannot be written, the job is refused before admission with `503` `media_billing_unavailable`.

**Change log v0.9.105 (2026-12-11, Related: MalibuAI/malibu-core#65, #62):** Add `SPEC-006-R032` and §5.13, routed image generation. `POST /v1/images/generations` (JSON) and `POST /v1/images/edits` (multipart) serve the operator-configured `router_backend.image_models`. They are billed per image through the coordinator media lane (SPEC-005 §2.1e), and images are returned inline as `b64_json` only after the charge is confirmed. `response_format: "url"` is refused with `image_url_delivery_unsupported` until signed object-storage delivery exists. `GET /v1/media/charges` lists the caller's own media line items. Nothing about an image job (prompt, input image, or output) is stored by the gateway. An admitted image job always runs to completion and is charged for its delivered images even if the buyer disconnects. Image routes apply the `SPEC-006-R030` routed-lane gates. New retryable codes: `media_billing_unavailable`, `image_upstream_error`, `image_upstream_timeout`. New permanent codes: `image_model_not_found`, `image_edits_unsupported`, `image_url_delivery_unsupported`, `image_request_rejected`, `media_model_unpriced`, `media_billing_unsupported`, `media_charge_unconfirmed`.

**Change log v0.9.104 (2026-12-11, Related: MalibuAI/malibu-core#117):** Amend `SPEC-006-R030` §6: a router-backend model with `ehbp_enabled: true` and an `ehbp_upstream_url` (a TEE-routed model) MUST dispatch only to its configured TEE route on plain and EHBP requests; coordinator availability, `allow_spillover` and `X-MacProvider-Pool-Select` never move it to Apple Silicon providers, and the coordinator MUST NOT match a `-tee` model id to a pool provider on any dispatch path. Clarify `SPEC-006-R018`: any model id with a `pool` path segment (for example `qwen/pool/x`) is a reserved pool id and resolves only on its own authorized pool route. Clarify §5.3.2 free SKUs: a listing free id MUST be a declared SPEC-005 D1a free SKU.

**Change log v0.9.103 (2026-12-10):** Amend §7.2 for zero-downtime blue/green gateway deploys, in which two gateway processes share one database while the old one drains. Every active quota and concurrency reservation records the gateway instance that admitted it (`""` for a single-process gateway, which is also what an older gateway writes). The startup sweep now expires only the starting instance's own pre-start rows. Rows of another instance are expired only once that instance is proven stopped. The gateway holds that instance's exclusive instance lock for the whole adoption. For the single-process instance, the deploy tooling must also have marked it retired, with no journal write since; the mark is consumed by the first adoption. A pre-ownership gateway must not run alongside a color. Each instance keeps its own settlement journal. A stopped instance's journal is re-driven before its rows are expired, and the rows are kept while any of its effects still needs a re-drive. The schema version does not change: the column is additive, so rolling back to an older gateway needs no database restore. An older gateway must still never run alongside an instance-aware one.

**Change log v0.9.102 (2026-12-10):** Add `SPEC-006-R031`, browserless instant signup. `POST /v1/signup/instant` takes an email and an agent name and returns a free-tier account's first API key. The email is not verified, is never linked to another sign-in method, and an email whose canonical form any identity already carries gets `409` `email_sign_in_required` and no key. Each attempt spends the shared per-IP signup cap (IPv6 by /64), a per-subnet cap, a per-email cap and a network-wide daily cap. Instant accounts (`acct_inst_` ids) run under their own concurrency and request-rate bounds until funded. The kill switch gains `instant_signup_off`. New permanent codes: `invalid_email`, `invalid_agent`, `email_not_accepted`, `email_sign_in_required`, `instant_signup_disabled`.

**Change log v0.9.101 (2026-12-07, Related: #2688, Related: #2682):** Amend `SPEC-006-R030` and `§6.8` for Router Backend Phase B and edge-resilient demo sessions. Adds optional per-model `router_backend.models[].{base_url, api_key, allow_spillover}` overrides, per-upstream circuit breakers isolated by endpoint URL, and opt-in Apple Silicon-first → routed spillover (`allow_spillover: true`) on gateway model-slot saturation or coordinator `503`/`429` saturation when BOTH `!priorProviderDispatch` and `X-MacProvider-Settlement-No-Prior-Dispatch == "1"` hold (refunding local reservations before routed dispatch and falling back to the original saturation response if routed billing declines). Updates `POST /auth/demo-session` to also issue a signed `HttpOnly` `mp_demo_session` session-binding cookie (`v: 2`, domain-separated HMAC, failing closed if invalid/mismatched; `/24` IPv4 and `/64` IPv6 subnet fallback without a cookie) with `Access-Control-Allow-Credentials: true` on demo-capable allowlisted origins.

**Change log v0.9.100 (2026-12-06, Related: #2688):** Add `SPEC-006-R030` (Router Backend Phase A) and amend §1.6 and §5.5.1. Configures router-only catalog models served via the gateway's outbound router adapter on `POST /v1/chat/completions` and discovered in `GET /v1/models` for authenticated prepaid (`SPEC-052`) and stake-allowance (`SPEC-050`) accounts. Requests to router-only models refuse demo, free donation, `WalletSession` (`mps_`), Trusted Pool, `relay_blind`/privacy-class, and wholesale postpaid callers fail-closed; accept and clamp `max_completion_tokens`; strip caller identifiers (`user`); force `store: false`; isolate prefix cache keys with a rotating HMAC key; zero client-visible `usage.prompt_tokens_details.cached_tokens`; journal holds write-ahead before dispatch (`0` retries); and surface `GET /v1/receipts/{request_id}` with `receipt: "none"` and `settlement_outcome: "gateway_metered"`. §1.6 property 13 discloses that router-only requests traverse the external router backend in plaintext with no hardware attestation, no signed provider receipt, and gateway-metered settlement.

**Change log v0.9.99 (2026-12-06, Related: #2675):** Amend the retryability classes and §13.4. `tool_calls_dropped` (SPEC-018 §3.1.1) is permanent (`retryable:false`): the model ran the turn and it is billed, and the identical request may fail the same way. Its non-streaming HTTP 502 carries `X-Should-Retry: false` on Chat Completions, Responses and Messages, and the gateway's id-less dedupe keeps it, streamed or not, as a delivered answer, so an identical id-less retry is replayed or refused as the durable duplicate, never run or billed again. §13.4's "502: retry" excludes it.

**Change log v0.9.98 (2026-12-06):** Amend §17.5.1 and SPEC-006-R026. The stream ceiling now adds the prompt's prefill allowance, `ceil(estimated_prompt_tokens / first_token_prefill_tokens_per_second)` seconds, to both the max_tokens term and its `coordinator_request_seconds` floor, still capped by `stream_ceiling_max_seconds`. Before, a cold 122K-token GLM prompt with `max_tokens` 8 got the 300 s floor while its first-token phase allowed 1520 s, so the ceiling cut the stream mid-prefill with `request_timeout`. A relay-blind envelope uses its validated `input_token_upper_bound` as the prompt estimate. Structured-output streams keep the SPEC-019 300 s sub-ceiling.

**Change log v0.9.97 (2026-12-05):** Amend §1.3 and SPEC-006-R012/R014 (§5.4.1). The `conv:` key is now scoped to the credential that sent the request as well as the account: the API key id (`key:<key_id>`) or the wallet session id (`wallet_session:<session_id>`). Two keys or wallet sessions of one account therefore never share a provider prompt cache, so one cannot read cache hits or timing to test guesses about the other's prompts. The HMAC now length-prefixes each field under the domain `spec006-v0.8-sticky-conversation-v2`. On Chat and Responses, a string `user` field (trimmed, non-empty, at most 256 bytes) also partitions the auto-prefix tag, so an app that names its end users keeps their cached prefixes apart. The gateway's id-less duplicate replay is keyed per API key too. Deploying this changes every key once: provider caches and any sticky entries start cold.

**Change log v0.9.96 (2026-12-05):** Amend §5.4 gateway request caps. `limits.model_shared_concurrency` limits how many requests the accounts it does not list may together have in flight on one model. No entry means no change.

**Change log v0.9.95 (2026-12-05):** §5.9, §6.1, §12, §15 and the OAuth acceptance cases. The gateway no longer serves `/account`; the console at `https://malibu.tech/console` is the account UI. A GitHub sign-in starts in the console and always returns to an address in `auth.oauth.return_to_allowlist`, and `public.account_path` is gone. §1.6, §12.5, §13: the docs live at `https://malibu.tech/docs`, and the gateway's `/docs` redirects there. The buyer disclosure rules apply to that console, which is maintained and checked in its own repository.

**Change log v0.9.94 (2026-12-05):** Amend §5.3 `/v1/models` `capabilities.reasoning`. Two builds that ship the Qwen3.8-27B template have their own provider floor for `reasoning`: DaisyRose-27B needs CLI 1.8.297 or later, and the uncensored Qwen3.8-27B needs CLI 1.8.317 or later. An older CLI answers a `high` request without thinking.

**Change log v0.9.93 (2026-12-04, Related: #2601):** Add SPEC-006-R029. `POST /v1/swarm/completions` and `POST /v1/swarm/batch/completions` accept an optional `max_total_usd_micro`, a fail-closed dollar cap next to `max_total_tokens`, and report `usd_micro` per seat and `complete_total_usd_micro` when it is set. `GET /v1/swarms/{swarm_id}/usage` reports `latency_ms` per seat. `GET /v1/swarms/available` lists the supported `caps`. Two results change for calls that use only `max_total_tokens`: a council whose judges were skipped by the cap now fails instead of passing, and a task where no seat ran reports complete totals of 0 instead of null.

**Change log v0.9.92 (2026-12-04):** §5.4.3. A pool model name shared by several builds is served by one of them (SPEC-042-R015). §7.7 and §5.5: the SPEC-052 prepaid balance (`/v1/balance`), `402 insufficient_balance` and `billing_class` `prepaid`. Payment UI and docs for it are allowed.

**Change log v0.9.91 (2026-12-04):** §5.4.2 and §8.3. The engine selector gains `vllm`, mapped to `vllm_loopback` (SPEC-010-R009(h)). It is non-native like the other external engines.

**Change log v0.9.90 (2026-12-04):** §5.4.2 and §8.3. The engine selector gains `tensorfold`, mapped to `tensorfold_loopback` (SPEC-010-R009(g)). It is non-native like the other external engines.

**Change log v0.9.89 (2026-12-04):** §17.7 states that a verified request's completion debit is the coordinator finality's, clamped as SPEC-005 §6.1 clamps the provider credit. No gateway change.

**Change log v0.9.88 (2026-12-03):** §5.3.2. `/v1/openrouter/models` follows the live network. Two rows are always listed, paid, with no free alias: `Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2` (slug `z-ai/glm-5.3-flash-uncensored`, never the standard model's `z-ai/glm-5.3-flash`) and `aug11/Inkling-2-Mini-oQ4e-mtp-uncensored`. Every other model a provider serves is listed while it is served and has its own positive rate-card row, so a new model needs no gateway release. Rows with no capacity omit `capacity` instead of declaring 0, which schema 2.4 rejects. This supersedes the v0.9.40 rule that only an operator-chosen set is listed.

**Change log v0.9.87 (2026-12-03, Related: #2552):** §1.6 property 12. The disclosed conversation-cache TTL and file retention match the provider default: 12 hours, and 3 days on older provider versions.

**Change log v0.9.86 (2026-12-01, Related: #2552):** Amend §5.4.4 (`SPEC-006-R019`). Adds an account-level `privacy_required` setting. For accounts with `privacy_required` enabled, an absent `X-MacProvider-Privacy-Mode` header defaults to the SPEC-049 privacy class (`relay_blind_required` with privacy-class marker), plaintext bodies are refused with 400 `privacy_mode_unsatisfied`, and plain SPEC-041 envelopes without the SPEC-049 privacy-class marker are refused. Once the SPEC-049 privacy class is enabled on the gateway, plain SPEC-041 without the privacy-class marker is retired as a buyer-selectable mode, so `relay_blind_required` always hides both request and response content from network relays. Gateway `features.relay_blind_requests` and `features.privacy_class` default on.

**Change log v0.9.85 (2026-11-29, Related: #2530):** §5.3.2. `/v1/openrouter/models` declares `response_format` and `structured_outputs` for a row whenever the coordinator's `/v1/models` capability object carries `response_format: true` for it, without the SPEC-019 §4 `qwen2.5` / `qwen3` / `llama-3.3` substring filter. Every provider renders structured output: the provider's schema-instruction renderer (`StructuredOutputRenderer`) has a generic family besides the Qwen and Llama-3.3 ones SPEC-019 §4 names, and the coordinator already advertises the capability for every native provider. The v0.9.40 and v0.9.64 change-log entries keep their historical text; this entry supersedes their family bound. The filter is latent today, because the listing set is only Qwen3.6-35B-A3B, but would have hidden structured output from any other listed row. Tool descriptors keep the SPEC-018 family predicate.

**Change log v0.9.84 (2026-11-29, Related: #2530):** §5.4. An authenticated or demo request whose Chat Completions `max_tokens`, Responses `max_output_tokens` or `/v1/messages` `max_tokens` exceeds the model's output limit (`limits.model_max_output_tokens`, else `limits.max_tokens_per_request`, never above the demo cap for a demo caller) is clamped to that limit instead of answered `400 max_tokens_exceeded`. A 64,000-token request was refused on the 1M-context rows without a raised limit (Sage S2.1 Flash, DeepSeek-V4-Flash, MiniMax-M3.1, Inkling 2 Mini). The body stays buyer-authored (it is in the receipt prompt hash); the clamped budget is what the gateway reserves, forwards as `X-MacProvider-Internal-Max-Output-Tokens`, derives the stream ceiling from, and bounds usage by, so the provider never generates past it and billing never exceeds it. A negative value is still refused with `400 max_tokens_exceeded`. The coordinator reads the same clamped budget: where the body's `max_tokens` exceeds the authenticated `X-MacProvider-Internal-Max-Output-Tokens`, its phase classification and its streaming over-generation byte ceiling use the header value. Relay-blind envelopes are unchanged: their `max_output_tokens` is bound into the sealed envelope, so a value above the cap is still refused.

**Change log v0.9.83 (2026-11-29, Related: #2536):** §5.5. `GET /v1/usage` implements the `window` parameter (`today`, `7d`, `30d`; anything else is 400 `invalid_window`) and returns `window` and `window_start`; a window never starts before the gateway's kept demand rows (14 days). `quota` adds `resets_at`, `concurrency_limit` and `request_rate_per_second`. `models` is filled from the caller's own demand rows over the window, failed attempts included (`failed_requests`, `cached_prompt_tokens`). New `recent_requests`: the caller's newest 20 demand rows with time, model, stream, token counts, `result`, `failure_reason` and `total_latency_ms`. New `billing_class` (`donation` or `wholesale_postpaid`); `daily_tokens_limit` is now the limit enforced for the account, wholesale included. `keys` uses the §5.5 field names. No prompt, output, request id, provider, pool or routing label is returned. Relay-blind and privacy-class requests write no demand row and so do not appear. Reads are capped at 30 a minute per account. The Malibu app's Usage screen reads this endpoint.

**Change log v0.9.82 (2026-11-21):** §7.7. The `quota_exhausted` and `allowance_exhausted` 429s carry error type `insufficient_quota` instead of `rate_limit_exceeded` (gateway) or `rate_limit_error` (coordinator). Codes, `retryable: false`, and headers are unchanged. Codex rust-v0.168.0 to v0.171.0 maps a 429 of type `insufficient_quota` to its quota error ("Quota exceeded. Check your plan and billing details."; app-server `usageLimitExceeded`). Before, these 429s already ended the turn, since they carry no `Retry-After` (v0.9.79), but Codex reported them as "exceeded retry limit, last status: 429 Too Many Requests".

**Change log v0.9.81 (2026-11-15, Related: #2365):** Amend SPEC-006-R014 (§5.4.1). A `/v1/messages` request partitions the auto-prefix tag by `metadata.user_id` exactly as Chat and Responses do by `prompt_cache_key` (same 256-byte bound, same hash), because Anthropic Messages has no `prompt_cache_key` and agents such as Claude Code send one `metadata.user_id` per session. Measured on an M3 Ultra with GLM-5.3-Flash, 8 concurrent sessions sharing one system prompt: follow-up first-token time median 68.5 s and 0 conversation-cache hits with one shared key, 17.5 s and 24 of 24 hits with per-session keys. `metadata` is still never forwarded. Requests without a usable `user_id` keep the unpartitioned tag. An app that sends one `user_id` per end user gets one partition per user. `/v1/messages` usage (non-streaming body and the streaming `message_delta`) now reports the observed cached prompt tokens (the SPEC-006-R013 value) as `cache_read_input_tokens`, and `input_tokens` excludes them, as Anthropic reports usage: `input_tokens + cache_read_input_tokens` equals the provider prompt tokens. The `message_start` estimate is unchanged and carries `cache_read_input_tokens: 0`; an out-of-range cached count reports 0, as on Chat. `cache_creation_input_tokens` is not reported. Billing is unchanged; it settles from the provider chat usage, not from the translated body.

**Change log v0.9.80 (2026-11-14, PR #2374, Related: #2371):** §5.6 `/v1/status` counts providers **in service** (SPEC-002 v1.6.35 FR-B1, `/poolz` `in_service`; routable, or busy on every slot or under a capacity hold). `idle` and `degraded` are decided by that count, so a network whose providers are all busy is `up`. A provider in service but full is counted in `total_providers` and `pool.busy` and lists its model. `availability` is `no_awake_provider` only when no provider for the model is in service; a model whose providers are all busy is `no_free_slots`, never "warming up". `pool.degraded` counts only the `degraded` state. Per-model `degraded` follows FR-B1. Faulted rows (unavailable, draining, degraded) of a model that has a provider in service count toward that model's FR-B1 total only; they list no model and add to no exposed count. `slots_free` counts routable rows only. A model with no provider in service has no row against a coordinator that reports `routing_eligible`. A summary-only reply derives `pool.busy` from `summary.in_service` minus `ready` and puts the rest in `unavailable`.

**Change log v0.9.79 (2026-11-14, Related: #2360, #2362, #2363):** Three agent-client fixes. (1) `/v1/responses` streaming: an upstream stream that closes with neither `[DONE]` nor a `finish_reason` ends in `response.failed` with `error.code` `invalid_provider_response` (retryable), never `response.completed`, as `/v1/messages` already refused it. Like `/v1/messages`, the request settles with outcome `invalid_provider_response` and the stream is kept out of the id-less dedupe cache, so a retry is dispatched again. (2) `quota_exhausted` is `retryable: false` at the gateway, as at the coordinator: the daily quota refills only at the next UTC day. `X-RateLimit-Reset` names the refill and no `Retry-After` is sent: agent clients such as Codex sleep until a `Retry-After` deadline without a cap, so a day-long one would hang them instead of stopping them. The relay-blind `quota_exhausted` refusal now carries the `X-RateLimit-*` headers too. (3) `/v1/responses` forwards `reasoning.effort` `max` as `reasoning_effort` `max` (the SPEC-018 §3.12 set) instead of dropping it.

**Change log v0.9.78 (2026-11-13, Related: #2341):** SPEC-006-R028 adds two labels to the demand row, `served_path` and `served_rows`, read only from the coordinator's internal `X-MacProvider-Internal-Served-Path` (SPEC-002-R007) after an exact grammar check, as a response header or trailer. Unlike `serving_engine` they describe the provider that served after a failover and the path and rows it reported for that request; the value is self-reported and unverified. Both are nullable; absent means no valid value arrived. The gateway, not the column, enforces the path vocabulary. The value never reaches a buyer: the gateway's `X-MacProvider-*` response strip removes it, the gateway forwards no coordinator trailer, and a buyer-supplied copy is stripped at ingress. `GET /admin/demand-latency` keeps `cells` unchanged and adds `served_path_cells`, p50 and p95 per requested model, served path and row band. The labels never enter the R028 quantities or any routing input, and `served_path_cells` are not qualification or campaign goal-metric evidence.

**Change log v0.9.77 (2026-11-13, Related: #2320):** Add SPEC-006-R028, the gateway's serving telemetry quantities. For incrementally relayed streams the gateway records the gateway time to first reasoning delta and the gateway time to first answer delta, both from the gateway's request start to the receipt of the first upstream Chat Completions delta of that kind, identically for Chat Completions, Responses and Messages; `content` inside `<think>` tags counts as reasoning. The gateway output rate is the SPEC-002-R005 output estimate of the answer deltas over the gateway's first-to-last answer delta window, clamped at 2000 tokens/s; no provider-reported token count enters it. Whitespace-only text never sets either first-delta instant. Buffered streaming modes and non-streamed requests record all three absent; relay-blind and privacy-class requests write no demand row. Each row carries the validated streaming mode, a serving-engine label taken only from the validated SPEC-002-R007 route trace (the first-selected provider's engine family), and may carry bounded provider-reported timing labels. p50 and p95 per model and serving engine are read by an operator-key admin read; buyers never see them. None of these quantities is the SPEC-002-R005 routing TTFT, decode rate or service rate, and none feeds routing. The pre-existing demand-row `time_to_first_token_ms` and `output_tps_millitokens` stay, unchanged and named legacy. §16.3 points to R028.

**Change log v0.9.76 (2026-11-11):** Add SPEC-006-R027, the rollout buyer hold: an in-memory, operator-toggled gateway mode that answers new buyer requests with `503` `public_api_paused` and `Retry-After: 30`, lets in-flight requests finish, admits the rollout buyer canary by the sha256 of its API key, is read with an operator-key `GET /admin/buyer-hold`, and is reported in `/healthz` as `buyer_hold`. Starts held while the updater's runtime drop-in sets the start variable; no timer. §2.7 points to it.

**Change log v0.9.75 (2026-11-10, Related: #2269):** Amend §5.3 `/v1/models` `capabilities.reasoning`. Besides the families whose template always reasons (GLM-5, gpt-oss, DeepSeek-V4; provider CLI 1.8.262 or later, gpt-oss at any version), `reasoning` is true for Qwen3.5, Qwen3.6, Qwen3.8 and Nemotron-3 when an eligible native provider runs CLI 1.8.285 or later. That floor is the first CLI tag cut after this change, which renders thinking on for an explicit `reasoning_effort` (SPEC-018 v0.3.16 §3.12); if the Pearl runtime train takes v1.8.285 for this coordinator/gateway change, the first such CLI is 1.8.286, which still satisfies the floor. For these families `reasoning` means reasoning on request: a request without `reasoning_effort` (or with `none`) still answers without thinking. Qwen3-8B, GLM-4.5 and Gemma-4 stay `reasoning: false`, as the provider cannot split their thinking output. A buyer-UX conformance record still caps the capability (SPEC-023 §16.11). Amend §5.4a `/v1/messages` `thinking`: `disabled` maps to `reasoning_effort` `none` (was `low`), because an explicit `low` now turns thinking on for a template with a thinking switch. On GLM-5.3 and gpt-oss `none` renders as `low`, the same prompt as before; on DeepSeek-V4 and the Solstice GLM-5.3-Flash template `none` selects their thinking-off prompt. Enabled and adaptive are unchanged.

**Change log v0.9.74 (2026-11-10, Related: #2268):** Amend §7.2. On startup, before it accepts connections, the gateway expires the active quota reservations without a settlement hold, and the active concurrency reservations, that a previous gateway process left behind. A request admitted while the gateway shut down otherwise stayed active until the 24 h reaper, and every runtime drain counted it as in-flight. The quota transition is the reaper's (`expired`, zero settled tokens); settlement holds stay with the SPEC-022 reconciler and wallet-session reservations with their own recovery.

**Change log v0.9.73 (2026-11-08, Related: #2260):** Amend §5.4 gateway request caps and §5.3 `/v1/models`. `limits.model_max_output_tokens` maps a model id to an output limit (1..262144) that replaces `limits.max_tokens_per_request` for that model on Chat Completions, Responses (`max_output_tokens`) and `/v1/messages`. Keys match the coordinator's model equivalence (`NormalizeModelKey`), so one entry covers the model's accepted aliases; two keys naming one model are a config error. A model without an entry keeps the gateway-wide cap, so behaviour is unchanged until an operator sets one. The tracked `gateway.yaml.example` sets `zai-org/glm-5.3-flash: 65536` (the provider's 262144-token paged-KV pool shared by 4 CB rows leaves about 65K prompt plus output per row), and the Pearl stream-ceiling ops task adds or raises that entry in the live config. An omitted `max_tokens` still resolves to `limits.max_tokens_per_request` (or the model limit when lower), so the default quota reservation and stream ceiling stay bounded; the demo cap is never raised. Each `/v1/models` entry carries `max_output_tokens`, top level and in `capabilities`, equal to the limit chat admission enforces. Relay-blind envelope bounds keep the gateway-wide cap.

**Change log v0.9.72 (2026-10-31, Related: #2192):** Amend SPEC-006-R026. A provider holds a tool call until it is complete (SPEC-018), so a tool-only turn sent no frame for 9-51 s under concurrent prefill and decode-idle cut it. Streaming requests now send `X-MacProvider-Decode-Progress: 1`, and the gateway consumes the coordinator's `: macprovider-decode-progress` comment (SPEC-001-R015): it re-bases an armed decode-idle deadline, never arms one, and is never forwarded. Buyer bytes are unchanged. The decode-idle deadline also allows one shared-provider prefill of the served context: served context tokens / `first_token_prefill_tokens_per_second`, capped by `timeouts.decode_idle_shared_prefill_max_ms` (default 60000; 0 disables it without changing first-token scaling), and never below `streaming_idle_ms`. Missing context metadata takes the cap.

**Change log v0.9.71 (2026-10-31, Related: #2192):** Amend SPEC-006-R014 (§5.4.1). When a Chat or Responses request carries a string `prompt_cache_key` of at most 256 bytes, the auto-prefix tag is partitioned by it, so concurrent agent sessions that share one scaffold no longer share one provider conversation key. Sharing a key serialized their turns on the provider and evicted each other's cached prefix. Requests without the field keep the v0.9.31 tag. The Responses translation does not forward the field in the chat body.

**Change log v0.9.70 (2026-10-29):** Clarify terminal stream ordering, context-overflow errors for agent compaction, and discovery of existing model aliases. These changes do not establish deployed compatibility or expand routing equivalence.

**Change log v0.9.69 (2026-10-26, Related: #2156):** Scope §1.6, §5.10, and §22 plaintext and non-claim disclosures to default mode. Public privacy, docs, and signup disclosures distinguish the opt-in SPEC-049 privacy class without changing its claims, assurance labels, routing, or retention contract.

**Change log v0.9.68 (2026-10-24, Related: #2107):** Registers
`SPEC-006-R025` and `SPEC-006-R026`. `/v1/responses` no longer discards model reasoning. Provider
`reasoning_content` is returned as a Responses `reasoning` output item
(`reasoning_text` content) ahead of the turn's message and calls, streamed as
`response.reasoning_text.delta`, and `output_tokens_details.reasoning_tokens`
carries the provider's sanitized count. A `reasoning` input item becomes
`reasoning_content` on the assistant message built from the next assistant
output item, so interleaved-thinking models (DeepSeek-V4, GLM-5.3) see their
own reasoning in a tool loop instead of re-reasoning every round. This
replaces the v0.9.63 rule "Prior `reasoning` items are dropped". On
`/v1/messages`, assistant-history `thinking` block text becomes that turn's
`reasoning_content` (replacing v0.9.63 "accepted and dropped";
`redacted_thinking` stays dropped), and Chat Completions assistant
`reasoning_content` is forwarded unchanged. Billing is unchanged: reasoning
tokens stay inside `completion_tokens`. R026: every streaming buyer, not only
wholesale accounts, receives `: keepalive` SSE comments, and the first-token
deadline grows with the estimated prompt
(`first_token + prompt / first_token_prefill_tokens_per_second`, default
100 tok/s, capped by `stream_ceiling_max_seconds`), so a long agent prompt is
not cut during prefill.

**Change log v0.9.67 (2026-10-24, Related: #2107):** Registers
`SPEC-006-R024`. The gateway streaming ceiling default
(`timeouts.stream_ceiling_max_seconds`) rises from 900 s to 3600 s, so a full
32k-token reasoning answer from a slow serial provider is not cut mid-answer.
A plain stream cut at its ceiling now ends with a standalone SSE error
envelope `code: "request_timeout"` (`api_error`, `retryable: false`) and
`data: [DONE]`; `/v1/messages` emits it as an Anthropic `event: error`. It was
`provider_timeout`, and a frame torn by the cut could hide the envelope. The
usage row still settles as `provider_timeout` under §17.7 (new §17.7.1 named
mapping). First-token, decode-idle and structured-output timeouts are
unchanged. The gateway non-streaming wall and header timeout move only with
the SPEC-002 C2 relations (Pearl: 3660 s), and
`quotas.reservation_max_age_hours` must outlive the longest request bound.

**Change log v0.9.66 (2026-10-24, Related: #2107):**
- §17.1 `413 request_too_large`: before writing the 413, the gateway drains
  the rest of the oversized body, bounded to 8 MiB in total and a 5 s read
  deadline where the connection supports one. Rejecting with the body unread
  made net/http reset the connection, and nginx (streaming `/v1/` bodies)
  answered 502 instead of the 413. Limits and status codes are unchanged.

**Change log v0.9.65 (2026-10-24, Related: #2107):**
- §5.4a `/v1/messages` `thinking`: `enabled` with `budget_tokens` below 16384
  (or absent) and `adaptive` map to `reasoning_effort` `medium`; larger
  budgets map to `high`. Enabled or adaptive thinking never maps to `low`:
  the GLM-5.3 template renders `low` as "Reasoning Effort: Low" and the model
  then skips reasoning, and an omitted effort becomes the provider's `low`
  default when tools are declared (SPEC-018 §3.12). `medium` selects each
  catalog reasoning template's default level. `disabled` stays `low`; no
  `thinking` forwards no `reasoning_effort` and returns no thinking block.
- `signature`: thinking blocks carry `"signature": ""` (non-streaming) and are
  closed with an empty `signature_delta` (streaming). The Anthropic SDKs type
  the field as a string and accept the empty value. The gateway signs no
  reasoning, so it never emits a value that a client could mistake for a
  verifiable Anthropic signature. Thinking blocks a client echoes back are
  dropped before dispatch, so the signature is never checked.

**Change log v0.9.64 (2026-10-23, Related: #2107, post-merge re-audit):**
- §17.9 settlement: a coordinator `503 tool_grammar_provider_unavailable` is
  settled like `503 no_provider_available`. The gateway refunds it with a
  zero-token audit row only when the coordinator's no-prior-dispatch marker is
  present and no earlier gateway attempt of the request dispatched a provider;
  otherwise it settles through the finality-aware path as
  `upstream_provider_error`. It is not retried as a no-provider outcome.
- §5.3.2 `/v1/openrouter/models`: `tools`, `tool_choice` and
  `response_format`/`structured_outputs` are projected from the coordinator's
  `/v1/models` capability object for the model (provider eligibility and
  buyer-UX conformance masking applied), bounded by the SPEC-018 and SPEC-019
  family predicates. A capability the coordinator withholds is never
  advertised; a model the coordinator lists without capabilities advertises
  base parameters only; an unreadable coordinator `/v1/models` fails the
  document with `503 coordinator_unavailable`.

**Change log v0.9.63 (2026-10-22, #2107 — agentic coding clients):**
- §5.4a `/v1/messages`: `anthropic-beta` headers and unknown top-level keys are accepted and ignored (never forwarded); a case variant of a known key stays a 400. `thinking` is accepted: `enabled` maps to `reasoning_effort` (`budget_tokens` < 4096 `low`, < 16384 `medium`, else `high`), `disabled` to `low`, `adaptive` to the template default. With thinking enabled, provider `reasoning_content` becomes a leading `thinking` block (streamed as `thinking_delta`, closed with an empty `signature_delta`); without it reasoning is dropped. Assistant-history `thinking`/`redacted_thinking` blocks are accepted and dropped; `cache_control` is accepted on `tool_use`/`tool_result` blocks. `tool_choice: {"type":"any"}` maps to `required`.
- `/v1/responses`: `custom` tools (also inside `namespace`) are served as a function with one string argument `input` (a declared grammar is shown in the description, not enforced); `custom_tool_call`/`custom_tool_call_output` history round-trips; a call to a custom tool is returned as a `custom_tool_call` item (streamed whole). `local_shell` and `local_shell_call` items are refused with 400 `unsupported_tool_type`. OpenAI-hosted tools (`web_search`, `file_search`, `code_interpreter`, `image_generation`, `mcp`, …) are not offered to the model and are named in the `X-Malibu-Unserved-Tools` response header. Prior `reasoning` items are dropped; other unknown input items are a 400. `reasoning.effort` is forwarded as `reasoning_effort` for every value of the SPEC-018 §3.12 set, `max` included (v0.9.79).
- §5.3 `/v1/models`: each model entry carries `capabilities` (`tools`, `tool_choice` modes, `reasoning`, `response_format`, `vision`, `context_length`) and `supported_parameters`, derived from the predicates the coordinator and provider enforce (SPEC-018 §3.1/§3.11/§3.12). `tool_choice` lists `auto` plus the modes an eligible provider declares; `tools` for a family an older provider did not parse, and `reasoning`, need a provider CLI at 1.8.262 or later, so metadata never runs ahead of the fleet. The gateway re-emits both after type-checking and drops malformed values.
- `/v1/responses` named `tool_choice` may select a `custom` tool (`{"type":"custom","name":…}`).
- §17: a post-commit provider failure terminal SSE frame carries `error.reason`, the provider's bounded snake_case end status (or `provider_disconnected`), and names it in the message, so a buyer can tell a context overflow from a crash. The code (`upstream_provider_error` at the gateway) and settlement are unchanged.

**Change log v0.9.62 (2026-10-21, native sampling extensions, Related: #2054):**
The existing authenticated chat contract defines validated explicit top-k and
repetition controls, full-prompt request-local history, and unsupported-route
refusal/fallback. Defaults stay unchanged; implementation is not qualification.

**Change log v0.9.59 (2026-10-15, Related: #2016):**
Registers `SPEC-006-R022` (§5.4.5): bounded inline images for native Qwen2-VL
Chat Completions, ordered content preservation, exact qualified-capacity
routing, and media accounting. Responses, Messages, encrypted requests and
unsupported combinations retain explicit rejection. Implementation support
is not hardware qualification or live buyer acceptance.

**Change log v0.9.58 (2026-10-15, capability-bound tool selection, Related: #2014):**
- §5.4 tool selection (`SPEC-006-R021`) preserves `none`, `required` and named
  requests through translation and dispatch, filters by loaded model/runtime
  capability, and fails unsupported requests explicitly. It no longer rewrites
  `required` or a named selection to `auto`.
- §5.6 status exposes per-model `tool_choice_modes` from eligible provider
  capability claims; §5.3.2's OpenRouter string enum adds `none`/`required`
  only when backed by that compatible capability. A named function remains an
  object selection, not an enum string. Legacy providers preserve only the
  pre-existing `auto` behavior. These fields do not establish hardware
  qualification, deployment or released-provider acceptance.

**Change log v0.9.57 (2026-10-15, issue #1793 — request metadata retention):**
- §5.10 `/privacy` now names the shipped 14-day default of the coordinator
  `storage.request_log_retention_days` (SPEC-005 §2.1b) and states that an
  account's successful requests are kept as per-day, per-model totals for
  wholesale partner statements, with no request ids, prompts, or outputs.
- §5.5.1 receipt retrieval keeps following the `request_log` lifetime, now 14
  days by default; an older request id answers 404, as an unknown one does.

**Change log v0.9.56 (2026-10-15, issue #1985 — pool-scoped privacy class):**
- §5.4.4 (`SPEC-006-R019`): a SPEC-049 privacy-class envelope with an authorized Trusted Pool selection satisfies both `relay_blind_required` and `owned_provider` (SPEC-049-R032). `relay_blind_required` with a pool selection stays refused for a plain SPEC-041 envelope. The effective mode is `relay_blind_required`, and a pool-scoped privacy-class response carries a fourth fixed disclosure string. The other three strings are unchanged.

**Change log v0.9.55 (2026-10-15, public-repo cleanup):** Editorial, no normative change: generic wording for the third-party marketplace seller integration.

**Change log v0.9.54 (2026-10-14, issue #1570 — OpenRouter readiness):**
- Prompt-token estimates (§7.2.1). `ceil(bytes/4)` under-counted token-dense
  prompts (digits, code, JSON, emoji), so honest provider counts above the
  reservation were clamped and the buyer was charged less than the provider's
  count. It over-counted Cyrillic, CJK and indented code, so the coordinator
  context check rejected prompts a provider could serve.
- The prompt reservation (gateway) and the provider `prompt_tokens` bound
  (coordinator) are now the larger of `ceil(bytes/4)` and a class-weighted
  upper estimate, plus 64. No hold shrinks. Prompt holds grow to about 1.8x
  the tokenizer count on prose and code and about 4.5-5x on Chinese and
  Russian prose, in exchange for a bound that covers every calibration corpus.
- Coordinator routing and provider preflight use a class-weighted central
  estimate that stays at or below the tokenizer count on realistic text.
- The billed fallback estimates (`ceil(bytes/4)` with no provider usage) are
  unchanged.
- OpenRouter document (§5.3.2): `max_context_length` is the largest context a
  serving provider grants, including one that is full. Unavailable, draining
  and otherwise ineligible providers no longer raise it.
- Streaming terminal errors (§17.7.1 named mappings). A coordinator
  post-commit terminal frame with code `provider_error` reaches the buyer as
  `upstream_provider_error` (`api_error`), and `provider_disconnected` keeps
  its code (`server_error`), with gateway-owned messages, instead of being
  rewritten to `stream_malformed`. Settlement is unchanged
  (`stream_malformed`). Unknown codes stay `stream_malformed`.
- Streaming deadlines. The gateway decode-idle deadline (`streaming_idle_ms`)
  MUST be armed by the first content-bearing frame, not when the coordinator
  commits headers. Before that frame the provider is in admission and prefill,
  which the first-token deadline (`first_token_seconds`) and the stream ceiling
  bound. Arming decode-idle at commit made a long prefill expire as
  `decode_idle`, so a prefill-sized `streaming_idle_ms` was needed and
  decode-idle protection was lost. Operators size `first_token_seconds` for the
  longest prompt served and keep `streaming_idle_ms` at its bounded default.

**Change log v0.9.54 (2026-10-14, public-repo cleanup):** Editorial, no normative change: generic wording for the third-party marketplace seller integration; drops the removed phase5-onboarding directory from a naming note.

**Change log v0.9.53 (2026-10-13, issue #1062 — SPEC-050 stake allowance):**
- §5.12 adds the `/v1/stake` account surface, a service-token proxy to the
  coordinator owned by SPEC-050-R011.
- §7.4 runs SPEC-050 allowance admission before quota availability for API-key
  plaintext and relay-blind requests. An allowance-funded request does not
  count against the daily token quota (SPEC-050-R007).
- §7.7 adds `429 allowance_exhausted` and `503 allowance_unavailable`
  (SPEC-050-R007, SPEC-050-R014). Wallet-session and demo traffic are unchanged.

**Change log v0.9.52 (2026-10-13, issue #1991 — buyers never receive provider identity):**
- §5.4: no buyer-facing response on any path (success, stream, error, relay-blind, id-less retry replay) carries `X-Provider-Id`, `X-Provider-Assigned-Id`, `X-Provider-Fingerprint`, `X-Route-Provider`, `X-MacProvider-Provider`, `X-MacProvider-Route`, `X-MacProvider-Session`, or any equivalent provider or assigned-session identifier in a response header. The gateway deletes them at the buyer boundary, which supersedes the earlier gateway-emitted `X-Provider-Id` attribution header. Operators attribute a request to a provider from the coordinator `request_log` (keyed by the echoed `X-Request-ID`) and logs, never from the buyer response. No wire field is added.

**Change log v0.9.51 (2026-10-13, issue #1355 — buyer privacy mode and route trace):**
- §5.4.4: registers `SPEC-006-R019`. `X-MacProvider-Privacy-Mode` takes `pool` (default), `relay_blind_required` (the SPEC-041 envelope, fail closed: plaintext or a pool selection is 400 `privacy_mode_unsatisfied`) or `owned_provider` (an authorized Trusted Pool selection is required). Invalid values are 400 `invalid_privacy_mode`. Responses carry the effective mode and a fixed disclosure string that never overclaims. Pool-scoped privacy stays undefined (#1985) and fails closed.
- §5.4.4: registers `SPEC-006-R020`. The gateway forwards `X-MacProvider-Route-Trace` (SPEC-002-R007) only as an exact match of its closed grammar.

**Change log v0.9.50 (2026-10-11, issue #1911 — pinned slot-queue lane):**
- §7.8: the per-provider slot queue is FIFO within each of two lanes. Plaintext requests use one lane with the existing cap. Relay-blind and privacy-class chats waiting on their reserved session use a pinned lane governed by SPEC-049-R029, capped at half the plaintext cap. While both lanes wait, queue grants alternate. Plaintext deadlines, admission, direct dispatch and the capacity shed are unchanged.

**Change log v0.9.49 (2026-10-09, issue #1906 — capacity shed is a retryable 429):**
- §7.8 / §17.3: when the model has at least one serving-capable provider but every such provider is full, the coordinator returns `429` with `code: no_provider_available`, `type: rate_limit_exceeded`, `retryable: true` and `Retry-After: 1`. Full means the bounded slot queue expired or was at its cap, coordinator reservations already claim every free seat, or the provider refused with `error_queue_full` or relay backpressure and no alternate route exists. `503 no_provider_available` stays the answer when no serving-capable provider exists. The 429 is a pre-dispatch outcome: dispatched attempts behind it stay unbilled `503` attempt rows and the response keeps the no-prior-dispatch marker.
- §17.9: the gateway passes the coordinator capacity `429` through to every buyer, public and wholesale, with `Retry-After`, refunds it under the same no-prior-dispatch proof as the `503`, and retries it under `retry_503.retry_no_provider_available`. The wholesale `503`→`429` rewrite is unchanged.
- §7.8: the per-provider waiter cap is 4 or the provider's advertised `slots_total`, whichever is larger. A provider `error_queue_full` refusal holds that provider's routing only until its next forwarded completion (or a ready report when nothing is in flight) and returns the refused seat to the coordinator count. While other forwarded chats are open on that provider, the refused request waits in its slot queue for at most one queue deadline. While forwarded chats are in flight a provider report never lowers the coordinator count; after they finish, one lower ready report is ignored and the next consecutive one applies. Refusal and thermal reports lower it at once.
- Pinned requests whose target is full or reservation-blocked shed with the same `429`.
- §7.8 version skew: the coordinator writes the capacity `429` only when the request carries `X-MacProvider-Capacity-Shed-429: 1`, which the gateway sends on every coordinator chat hop. Without it (an older gateway, or a direct buyer-port caller) the coordinator answers the same outcome with the pre-v0.9.49 `503 no_provider_available`, same message, request-log status and no-prior-dispatch marker, so either deploy order is safe.
- §7.8 carries one canonical capacity status table; §2.12, §5.4, §17 and the refund text defer to it.

**Change log v0.9.48 (2026-10-09, issue #1880 — creator self-serve proxy):**
- §5.11 adds `/v1/creator/*`, the authenticated SPEC-043 0.3.0 self-serve creator surface. The gateway authenticates the caller's own account API key, drops client-supplied principal headers, and forwards a verified principal to the coordinator's service-token internal creator mount. It changes no buyer chat, quota, or money path.

**Change log v0.9.47 (2026-10-07, issue #1880 — coordinator no-dispatch source exports):**
- §5.4.3.2 defines a private operator-authenticated coordinator export for strictly bounded no-dispatch terminals, with immutable source provenance, atomic terminal fencing and closed fact projections. This does not promote acceptance or permit raw rejected-input disclosure.

**Change log v0.9.46 (2026-10-07, issue #1880 — source-export authenticity foundation):**
- §5.4.3.1 defines the producer-signed export envelope and reviewed key registry used as an authenticity building block for pool-model evidence. An authenticated envelope alone proves no refusal, accounting outcome, complete snapshot, or conformance. This version introduces no producer endpoint and no exception to SPEC-017 unserved-input redaction.

**Change log v0.9.45 (2026-10-07, issue #1880 — pool view and refusal isolation):**
- Clarifies SPEC-006-R018: an authorized pool view contains only that pool's current model entries, excluding global catalog rows and model classes. Pool-model disclosure is committed only for a successfully served response and uses the actual immutable route snapshot. Refusals carry neither pool-model header. SPEC-017 unknown-model redaction and pre-quota pool selection remain unchanged.

**Change log v0.9.44 (2026-10-05, issue #1851 — relay-blind settled disclosure):**
- §1.6 properties 7 and 9 gain the SPEC-022 v0.3.0 R-10.6 and R-10.7 buyer
  disclosure. A relay-blind request is charged only on `relay_blind_settled`,
  and any other terminal outcome releases or refunds its reservation. The new
  `relay_blind_settled` label is a charged relay-blind settlement lane and is
  never reported as verified. Copy only; no API, quota, or money change.

**Change log v0.9.43 (2026-10-01 — pool-attested models, #1816):**
- Registers `SPEC-006-R018` (§5.4.3): the buyer API surface for SPEC-042-R015 pool models. The default `/v1/models` never lists them; an authenticated pool-selected view lists only that pool's entries with a closed `macprovider_pool_model` object (pool-attested, not network-verified; engine set; exact artifact pair; creator-signed price; manifest provenance). Responses served for a pool model carry closed `X-MacProvider-Model-Disclosure` and `X-MacProvider-Pool-Manifest-Core-Digest` headers. Moved here from the SPEC-043-R014 draft; SPEC-043 keeps the creator and launch disclosure promise.

**Change log v0.9.42 (2026-09-30 — per-request output cap default):**
- `limits.max_tokens_per_request` default raises from 4096 to 32768. The cap bounds generated
  output only; reasoning models (qwen3.6, gpt-oss) exhaust 4096 before the visible answer.
  Reservation, reject-not-clamp, and demo cap (512) are unchanged. Production Pearl was
  hot-fixed to 32768 in the installed gateway config on 2026-09-30.

**Change log v0.9.41 (2026-09-30, reservation-bound provider output):**
For each canonical chat request, the gateway forwards its resolved completion
budget as authenticated `X-MacProvider-Internal-Max-Output-Tokens`. This is the
explicit accepted `max_tokens`, or `limits.max_tokens_per_request` when omitted
(the demo cap applies to demo traffic). The request body remains unchanged so
SPEC-015 prompt hashes and buyer signatures remain stable. Coordinator/provider
dispatch must apply this ceiling before generation, preventing provider credit
or compute from exceeding the gateway's reserved completion budget. Deploy the
provider first, then coordinator, then gateway; roll back in reverse. Older
coordinators/providers safely ignore the additive authenticated metadata but do
not enforce it, so the money-path gate is not complete until all three are live.

**Change log v0.9.40 (2026-09-30, OpenRouter Qwen3.6-only listing):**
- `GET /v1/openrouter/models` publishes the operator-chosen OpenRouter listing set, not every recommendable catalog row. The set is exactly `mlx-community/Qwen3.6-35B-A3B-4bit` (slug `qwen/qwen3.6-35b-a3b`), paid only, with no free alias. This supersedes the v0.9.29 "every live recommendable catalog model" rule. Reason: the operator lists only Qwen3.6-35B-A3B on OpenRouter. Llama 3.2 3B has low demand at its price, and a listed row that cannot serve tool traffic hurts OpenRouter tool routing. Every catalog row stays routable on `POST /v1/chat/completions`.
- Historical tool descriptors were `tools` (`boolean`) and `tool_choice` (`enum` `["auto"]`) for SPEC-018 §3.8 families only. v0.9.58 supersedes that auto-only description: §5.3.2 keeps the family predicate and derives additional string modes from compatible live provider claims; §5.4 forbids weakening `required` or named selections to `auto`.
- Structured-output descriptors: a text output modality MUST declare `structured_outputs` (`boolean`) and `response_format` only for a row whose modelID matches the SPEC-019 §4 family-rendering predicate (today the same `qwen2.5` / `qwen3` / `llama-3.3` substrings; the two predicates are kept separate because SPEC-018 and SPEC-019 govern them independently). Other rows MUST omit both. `response_format` is an object on the wire, so it uses the OpenRouter schema-2.4 `object` descriptor: `{"type":"object","properties":{"type":{"type":"enum","values":["text","json_object","json_schema"]},"json_schema":{"type":"unknown"}}}`. The OpenRouter provider guide defines `object` as "Nested object with per-key descriptors" and `unknown` as accepted but not machine-described. The guide's own example declares `tools` and `structured_outputs` as `boolean`.
- `response_format.json_schema` stays SPEC-019 strict-only. This change does not relax that.
- The dual paid/free projection rule stays for a listing that declares a free alias. The current set declares none. `SPEC-006-R010` stays pending.

**Change log v0.9.39 (2026-09-27, issue #1768 — auto-prefix cached-token billing):**
- Authenticated non-demo auto-prefix reuse remains non-sticky and continues to use
  `X-MacProvider-Internal-Conv-Cache`, but a valid first-attempt provider report now appears in
  both OpenAI `prompt_tokens_details.cached_tokens` and the billing-aligned flat
  `cached_prompt_tokens`. The coordinator prices those tokens at the SPEC-005 cache-hit rate.
- Demo, retry, invalid-count, and unmarked non-hit behavior is unchanged. Registers
  `SPEC-006-R017`.

**Change log v0.9.38 (2026-09-25, issue #1690 M9 — oMLX):**
- §5.4.2: the closed selector vocabulary gains `omlx`, mapped to the runtime class `omlx_loopback` (oMLX, SPEC-046-R009, SPEC-010-R009(f)). It is non-native like the other external engines.
- §8.3: `X-MacProvider-Engine` is also forwarded when its value is byte-exactly `omlx_loopback`.
- `SPEC-006-R016` stays pending. Pricing is unchanged.

**Change log v0.9.37 (2026-09-25, issue #1690 M9 — LM Studio):**
- §5.4.2: the closed selector vocabulary gains `lmstudio`, mapped to the runtime class `lmstudio_loopback` (LM Studio, SPEC-046-R009, SPEC-010-R007(i)). Like the other external engines it is non-native: 503 `engine_unavailable` without a Trusted Pool, and on a pool route only where the active allowlist has the class (SPEC-042-R014).
- §8.3: `X-MacProvider-Engine` is also forwarded when its value is byte-exactly `lmstudio_loopback`.
- `SPEC-006-R016` stays pending. Pricing is unchanged.

**Change log v0.9.36 (2026-09-24, issue #1693 — public rate-card staleness bound):**
- `SPEC-006-R008` (public rate-card) now states the gateway half of the SPEC-005-R013 I3 propagation contract (SPEC-005 §13.2): the gateway caches `/v1/rate-card` and `/v1/rate-card.sig` as one unit for at most 300 s and forwards the coordinator's `Cache-Control: public, max-age=300`, so the gateway plus one direct client cache trail a coordinator price change by at most 600 s. No other cache is bounded; the feed stays a recommendation feed and buyer billing never reads it. No wire change; this pins today's behavior.

**Change log v0.9.35 (2026-09-24, issue #1690 M8 — more engines):**
- §5.4.2: the closed selector vocabulary gains `mlxlm`, mapped to the runtime class `mlxlm_loopback` (`mlx_lm.server`, SPEC-046-R009, SPEC-010-R009). Like `llamacpp` and `ollama`, it is non-native: 503 `engine_unavailable` without a Trusted Pool, and on a pool route only where the active allowlist has the class (SPEC-042-R014).
- §8.3: `X-MacProvider-Engine` is also forwarded when its value is byte-exactly `mlxlm_loopback`.
- `SPEC-006-R016` stays pending. Pricing is unchanged.

**Change log v0.9.34 (2026-09-24, issue #1690 M7 — buyer engine selection):**
- New §5.4.2: a buyer MAY name the inference engine with the request header `X-MacProvider-Engine-Select`, closed vocabulary `native | llamacpp | ollama`, mapped to the SPEC-046-R002 runtime classes `mlx_cache`, `llamacpp_loopback`, `ollama_loopback`. Exact match only; there is no prefer mode. Absent means today's behavior.
- An unknown or conflicting value is 400 `invalid_engine_selection`. A non-native engine without a Trusted Pool selection is 503 `engine_unavailable`: global routes stay native-only. On a pool route the coordinator filters candidates by the coordinator-recorded runtime class (SPEC-042-R014). Both codes are `retryable: false`, and a request is never silently served by another engine.
- The gateway forwards the selection only as the internal `X-MacProvider-Internal-Engine` (runtime class) under the service-token bearer. Responses carry `X-MacProvider-Engine` with the served runtime class; it joins the §8.3 response-pass-through allowlist with a closed-value guard.
- Buyer docs say that engines differ and point to the M0 benchmark numbers. Pricing is unchanged: a request is priced by its model row (SPEC-005), whatever the engine.
- Registers `SPEC-006-R016` (pending). Not promoted.

**Change log v0.9.33 (2026-09-24, issue #1697 — buyer disclosure copy):**
- Authenticated `GET /v1/models` `tier1_disclosure`, authenticated `GET /v1/usage` `settlement_disclosure`, `/docs`, and the console MUST describe excluded paid paths as legacy direct provider tunnels and the coordinator buyer listener that bypass the gateway paid ledger. They MUST NOT name provider hostnames, internal coordinator URLs, or spec document IDs.
- Verified-model settlement and compute-integrity behavior is unchanged: enforce mode is still receipt-bound for covered paid entrypoints, observe mode is still disclosure-only, and buyer-visible compute-integrity settlement effect stays unavailable until live policy activation. The legacy direct-tunnel paths are not retired.
- Amends the buyer copy under `SPEC-006-R004` and `SPEC-006-R005`. No new requirement. Not promoted. The relay-blind disclosure version token is unchanged.

**Change log v0.9.32 (2026-09-22, issue #1669 — accept-release + one-decode queue):**
- Coordinator-local reservation of advertised `slots_free` MUST be released once the selected provider has accepted the request (successful WS relay start, or HTTP response headers). In-flight occupancy after accept is the provider heartbeat, not a second coordinator lease held for the rest of the stream. Failover/retry still MUST release before selecting the next route.
- The bounded pre-dispatch slot queue deadline MUST be no longer than 10 seconds (one 30B decode). The v0.9.26 3-second cap shed OpenRouter soak while the Mac was still decoding. Immediate overflow shed for non-wholesale reservation pressure is unchanged.
- Registers `SPEC-006-R015`.

**Change log v0.9.31 (2026-09-20, auto-prefix system+tools scaffold):**
- Auto-prefix conversation tags (SPEC-006-R012) now hash the **stable scaffold** when one exists: messages before the first `role=="user"` turn, plus a non-empty `tools[]` array. Unique first-user questions that share that scaffold MUST mint the same `auto.prefix.*` tag so provider ConversationCache LCP can skip-prefill the shared system+tools prefix. This MUST NOT enable SPEC-004 sticky affinity. HMAC, `account_id` scoping, demo exclusion, and `X-MacProvider-Internal-Conv-Cache` transport are unchanged.
- User-only requests with no tools keep the v0.9.28 first-user hash so unrelated chats do not collapse onto one key.
- Residual: if the buyer system prompt is unique per session (timestamps, session ids), the scaffold hash still misses across `--no-session` runs; ConversationCache LCP cannot skip a volatile prefix. Registers `SPEC-006-R014`.

**Change log v0.9.30 (2026-09-20, OpenAI nested cached_tokens):**
- Buyer `POST /v1/chat/completions` usage (streaming terminal chunk included) MUST include OpenAI `prompt_tokens_details.cached_tokens` reporting observed provider prefix reuse, including conversation-cache-only auto-prefix hits that are not sticky-creditable. Flat `cached_prompt_tokens` stays the billing-aligned SPEC-024 field (`0` unless sticky hit). Canonical rules live in SPEC-024 v0.2.3 §8 / SPEC-024-R002 and SPEC-005 v0.6.8 §5.3.1. Registers `SPEC-006-R013`.
- `/v1/responses` `input_tokens_details.cached_tokens` MUST use the same observed value.

**Change log v0.9.29 (2026-09-20, OpenRouter catalog listing):**
- `GET /v1/openrouter/models` MUST publish one paid schema-2.4 row for every live recommendable catalog model that has a complete positive coordinator rate-card row. The current live catalog is the 17-row `published-2026-09-19-openrouter-priced-v1` cut.
- Dual Llama 3B paid/free SKUs are unchanged: the free alias still emits only when that pool has enough ready-slot capacity to split without double-counting.
- `is_ready` remains live free-slot truth. Catalog rows with zero current ready providers stay on the document with `is_ready: false` and MUST advertise 0 request/concurrency/token-per-minute capacity. The document MUST NOT invent `is_ready: true`. Warm-provider redundancy is not a listing gate.
- Qwen3-8B and other priced catalog ids MUST no longer stay off this document until more than one warm ready provider.

**Change log v0.9.28 (2026-09-20, auto-derive prefix-cache conversation keys):**
- Authenticated non-demo `POST /v1/chat/completions` (including translated `/v1/messages` and `/v1/responses` paths that share `handleChat`) MUST derive a prefix-cache conversation tag when no sticky buyer tag produced a key. The tag is `auto.prefix.` + `hex(sha256(canonical_messages_prefix)[:16])` where the prefix is messages from the start through and including the first `role=="user"` message (case-insensitive).
- Gateway derives the tag and calls the existing `deriveConversationKey` HMAC (same `spec006-v0.8-sticky-conversation-v1` scope from §1.3). Sticky-path keys (buyer `X-MacProvider-Conversation` when sticky is on) still travel as `X-MacProvider-Internal-Conv`. Auto-prefix keys travel as `X-MacProvider-Internal-Conv-Cache` so coordinator `applySticky` / `stickyStore` never see them.
- This MUST NOT enable SPEC-004 sticky affinity by itself. Coordinator `applySticky` remains gated on `routing.sticky_enabled` **and** reads only `X-MacProvider-Internal-Conv`. The auto-prefix key flows through ConversationCache only; it does not pin a provider.
- Buyer-facing disclosure: `/v1/models tier1_disclosure.prefix_cache`, `/privacy`, `/docs`, and the console MUST state that authenticated non-demo chat sends the serving Mac an opaque HMAC conversation identifier for KV reuse. This closes the v0.9.8 SPEC-024 FR-CI10a gap for auto-prefix traffic (provider receipt of the identifier and independent TTL). Cross-provider linkability of a sticky-path `conv:` key remains the tracked residual when sticky is later enabled.
- Registers `SPEC-006-R012`.
- Demo traffic MUST NOT receive a prefix-cache key (unchanged demo isolation).
- When `routing.sticky_enabled=true` and the buyer sent a valid `X-MacProvider-Conversation` tag and coordinator sticky metadata agrees, the sticky key wins; auto-prefix is a fallback only when no sticky key is derived.
- Narrows the v0.8 "gateway MUST NOT create a conversation key otherwise" sentence: that MUST NOT applies to **sticky-affinity keys** only. Prefix-cache auto keys (this version) MAY be created for authenticated non-demo chat without the buyer header and without `sticky_enabled`.
- Explicitly carves the v0.8 sentence that rejected gateway-managed request-shape hashing: that rejection remains for sticky cookies / sticky identity. Prefix-cache auto tags (reserved `auto.prefix.*` namespace, MUST NOT mint cookies, HMAC keyed on authenticated `account_id`) are the v0.9.28 exception.

**Change log v0.9.27 (2026-09-18, OpenAI-compat tool_call_id rewrite):**
- `POST /v1/chat/completions` (and translated `/v1/messages` / `/v1/responses` bodies) rewrite inbound `messages[].tool_calls[].id` and `role:"tool".tool_call_id` values that do not already match SPEC-018 AC-31 `^call_[A-Za-z0-9]{16,64}$` to a deterministic `call_` + 32 lowercase hex SHA-256 prefix before coordinator validation. Empty or missing IDs still fail with `invalid_tool_call_id`. Matching assistant/tool IDs in the same request stay paired. Already-valid IDs MUST be forwarded unchanged.
- Registers `SPEC-006-R011`. Coordinator and provider SPEC-018 AC-31 validators stay strict on the rewritten body.

**Change log v0.9.26 (2026-09-14, OpenRouter overflow shedding):**
- The bounded slot queue distinguishes heartbeat-visible busy providers from coordinator-local reservation pressure. A non-pinned request MAY wait up to 3 seconds when an otherwise eligible provider reports `slots_free=0`, or while that provider is draining already admitted zero-slot waiters; requests that would exceed already reserved positive free slots with no existing zero-slot queue MUST shed immediately as retryable `no_provider_available`. This preserves OpenRouter benchmark smoothing without hiding true saturation overflow behind long queue waits.
- The OpenRouter filing probe records benchmark request exceptions and batch timeouts as structured failures so `--continue-on-error` always produces an evidence artifact.

**Change log v0.9.25 (2026-09-14, wholesale bounded queue smoothing):**
- Named wholesale `mp_` accounts (`auth.wholesale_account_ids`) participate in the same bounded coordinator pre-dispatch slot queue as other non-pinned traffic. This preserves gateway `429 no_provider_available` capacity shedding for OpenRouter while allowing the queue to smooth transient `slots_free=0` races during benchmark traffic.
- Pinned provider/session requests still MUST NOT enter the bounded slot queue.

**Change log v0.9.24 (2026-09-13, OpenRouter schema-2.4 native rows):**
- `GET /v1/openrouter/models` now uses the current OpenRouter model document format for new provider integrations: each model row carries `schema_version: "2.4"`, typed `input_modalities` and `output_modalities`, modality-owned `pricing` and `capacity`, root request/concurrency capacity, an honest volunteer-fleet `deployment_region`, and no `datacenters` entry unless operator-verified geography metadata exists.
- The legacy row fields `architecture`, `context_length`, root `cost_usd`, flat `supported_sampling_parameters`, `supported_features`, and `capacity_tpm` remain forbidden on this OpenRouter ingest path. Public `/v1/models` is unchanged.
- `/privacy` MUST name the shipped 90-day default coordinator `storage.request_log_retention_days` window while continuing to disclose plaintext volunteer-Mac processing and `compliance.zdr=false`.

**Change log v0.9.23 (2026-09-11, OpenRouter join on the live pool):**
- Additive unauthenticated `GET /v1/openrouter/models` schema-2.4 document. Public `GET /v1/models` is unchanged (OpenAI list + integrity/`tier1_disclosure`). OpenRouter ingest MUST NOT be served the sanitized public list.
- Dual Llama 3B SKUs: paid pool id `mlx-community/Llama-3.2-3B-Instruct-4bit` and free alias `mlx-community/Llama-3.2-3B-Instruct-4bit-free` that routes to the same pool after `NormalizeModelKey` strips `-free`. Qwen3-8B stays off this document until more than one warm node.
- Named wholesale `mp_` accounts (`auth.wholesale_account_ids`): no 100k/day cap; coordinator `503 no_provider_available` becomes gateway `429`; always emit a final stream `usage` chunk; gateway-only SSE comment keepalives. SPEC-001 FR-5 keepalives stay on the provider binary.
- Chat remains `POST /v1/chat/completions` on `api.malibu.tech`. No second host and no `/partner/openrouter` remap.
- Public `GET /privacy` retention page (`compliance.zdr` is false; prompts are plaintext on provider Macs).
- Registers `SPEC-006-R010`. Wholesale USD statements remain SPEC-005 D1a.

**Change log v0.9.22 (SPEC-041 composition):** Reserves the authenticated public relay-blind reservation route and SPEC-041 typed errors/metadata. Success and errors carry requested/effective privacy outcome, exact request-only scope, settlement labels, and retry action in the specified headers/JSON/SSE locations. Public relay-blind responses MUST NOT emit `X-Provider-Id` or equivalent stable provider identity. Buyer-supplied internal wallet-session/execution-auth headers are stripped and trusted values overwritten after authentication. Plaintext APIs remain unchanged while the draft feature is off.

**Change log v0.9.21 (2026-08-18, issue #1023 — close requirement-ID migration):**
- Accepts `SPEC-006-R001`..`SPEC-006-R009` as the exhaustive evidencable
  conformance units for this spec. `requirement_id_migration` is `complete`.
  R004–R009 stay pending until a signed journey-result promotes them. No
  wire-contract or settlement-matrix change. Do not promote from this close.

**Change log v0.9.20 (2026-08-18, issue #1023 — remaining conformance unit IDs):**
- Registers `SPEC-006-R004`..`SPEC-006-R009` in `specs/CONFORMANCE.json` as
  pending anchors for models disclosure, usage, status, kill switches,
  public rate-card/stats, and demo isolation. No wire-contract or
  settlement-matrix change. `requirement_id_migration` remains `pending`.
  Do not promote.

**Change log v0.9.19 (2026-08-18, issue #1042 — buyer receipt metadata retrieval):**
- §2.2 and new §5.5.1 expose authenticated `GET /v1/receipts/{request_id}` on the buyer host. The response is a metadata view (`schema_version: macprovider.buyer-receipt-view.v1`, `surface: metadata`): hashes, terminal/settlement outcome, and pending/quarantined visibility. It is not signed proof and MUST NOT include raw prompts, raw outputs, or the v0.4 wire envelope.
- Owner API-key or operator may retrieve; demo tokens MUST 403; authenticated non-owners MUST 403; unknown ids MUST 404; unauthenticated MUST 401. Retention equals the coordinator `request_log` / settlement-verdict lifetime. GET is idempotent. Rate limits match authenticated `GET /v1/usage` plus `kill_switch.all_public_api`. Responses MUST be `Cache-Control: no-store`. SPEC-022-R006 stays pending until a signed paid-path capture records `buyer_receipt_retrieval_exposed=true`.

**Change log v0.9.18 (2026-08-17, issue #931 — settlement-integrity disclosure framing):**
- Adds a `settlement_integrity` disclosure object to the existing `/v1/models tier1_disclosure.verified_model_settlement` and `/v1/usage settlement_disclosure` surfaces. The object consolidates the near-term buyer-facing framing: settlement-integrity labels are receipt-bound for covered paid entrypoints under SPEC-022 enforce mode, SPEC-036 compute integrity is sampled/overt distribution-drift gate logic, and buyer-visible compute-integrity settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available.
- §1.6, §5.3.1, and §13.5 now carry the explicit claim limit: settlement-integrity labels MUST NOT be described as proof of honest computation, hardware integrity, binary integrity, private inference, or malicious-provider resistance.

**Change log v0.9.17 (2026-08-17, issue #614 — preliminary paid-path conformance unit IDs):**
- Registers `SPEC-006-R001`..`SPEC-006-R003` in `specs/CONFORMANCE.json` as
  pending preliminary conformance anchors for the paid buyer-path #614 slice.
  These IDs group existing normative obligation areas without changing them:
  authenticated API-key chat (`R001`), buyer-visible error envelope (`R002`),
  and quota reservation/refund (`R003`). Remaining SPEC-006 clause migration
  is issue #1023. No wire-contract or settlement-matrix change.

**Change log v0.9.16 (2026-08-17, issue #1009 — buyer compute-integrity unavailable status):**
- §5.3 and §5.3.1 now include buyer-visible compute-integrity status fields for `/v1/models`. Because no live per-model telemetry source is wired into the buyer models surface yet, entries MUST expose `compute_integrity.status: "unavailable"` with `live_telemetry_available: false` rather than deriving observing, warn-only, enforcing, quarantined, blocked, stale, or expired states from static spec/package availability.
- The disclosure vocabulary distinguishes unavailable, observing, warn-only, enforcing, quarantined, blocked, and stale/expired labels while preserving the SPEC-036 boundary: sampled/overt distribution-drift readiness telemetry is not proof of honest computation, hardware integrity, runtime binary integrity, private inference, or malicious-provider resistance.

**Change log v0.9.15 (2026-08-17, issue #969 — streaming failover disclosure boundary):**
- §1.6, `/v1/models`, `/v1/usage`, and docs disclosure examples now state the shipped streaming boundary explicitly: failover is transparent only before response bytes are committed; after the first buyer-visible SSE event, a provider disconnect terminates the stream with `provider_disconnected` and the buyer may retry as a new request that is independently billable with its own reservation and settlement.
- The settlement language still preserves the SPEC-022 per-attempt invariant for any future resume/failover protocol that spans multiple provider attempts: buyer debit is limited to delivered, receipt-verified output prefixes and overlapping output must not be double-charged.
- No coordinator or gateway runtime behavior changes.

**Change log v0.9.14 (2026-08-16, issue #1004 — public rate-card and stats overview on `api.malibu.tech`):**
- §2.2 and §4.2 now include unauthenticated `GET /v1/rate-card`, `GET /v1/rate-card.sig`, and `GET /v1/stats/overview` on the buyer host, plus the compatibility alias `GET /v1/network-stats` (same body as overview). These payloads already existed on coordinator/stats vhosts; buyers using `base_url=https://api.malibu.tech/v1` could not read them because the gateway mux never mounted the paths.
- These buyer-host feeds remain public API under §9.2: `kill_switch.all_public_api` MUST 503 them. Only `/v1/status` stays carved out.
- §4.2 MUST NOT list gains `GET /v1/stats/leaderboard` and other SPEC-017 partner/exact-$ projections. Those stay off the buyer host.

**Change log v0.9.13 (2026-07-30, issue #829 — experimental Anthropic Messages facade):**
- Adds an operator-gated `features.anthropic_messages_enabled` flag, default `false`. When disabled, `POST /v1/messages` is not mounted. When enabled, the gateway accepts a narrow Anthropic Messages compatibility subset and translates it through the existing billed `POST /v1/chat/completions` path; it is not a separate proxy, ledger, routing, or settlement implementation.
- Supported Anthropic request features are text `system`, text `messages[]`, assistant `tool_use`, user `tool_result`, `tools[].input_schema`, `max_tokens`, `stream`, `tool_choice`, `stop_sequences`, `temperature`, and `top_p`. Unsupported Anthropic features such as images, documents/files, server tools, beta headers, thinking, and `top_k` fail before provider dispatch.
- The facade best-effort infers `stop_reason: "stop_sequence"` for OpenAI-compatible providers that collapse custom stop matches to `finish_reason: "stop"` only when the returned visible text still has a request `stop_sequences[]` suffix to match and remove. If the provider strips the stop string before returning text and reports only `finish_reason: "stop"`, the matched sequence is not derivable and the facade reports `end_turn` with `stop_sequence: null`.
- Settlement disclosure includes `POST /v1/messages` only when the feature is enabled, because the facade reuses the same reservation, quota, settlement, sticky routing, cancellation, request-id, and id-less replay path as chat completions. This does not certify full Claude Code or Anthropic SDK product compatibility beyond the supported wire subset.

**Change log v0.9.12 (2026-07-15, runbook item 22 — cross-spec 404/known-model reconciliation):**
- § 17.2 clarified: a provider's "seen" model list is the union of its served `model_id` and its declared `supported_models` (SPEC-010 v1.5 R-3.3.4, authoritative; SPEC-002 v1.5.4 R-3.X.6). A declared-but-cold model is therefore *known* → `503 no_provider_available` via § 17.3, not `404 model_not_found`. § 17.3 and § 2.12 name declared models alongside served/seen. Already the shipped coordinator behavior (`ModelKnown()` unions declared `supported_models`; #555); changes no dispatch outcome, only the error code a declared-but-cold request receives. Docs-only. Resolves the SPEC-010 R-3.3.4 carried cross-spec-inconsistency note. **(v0.9.11 is the in-flight item-20 change on PR #594; this v0.9.12 entry sequences after it — merge #594 first.)**

**Change log v0.9.11 (2026-07-14, runbook item 20 — retryability classification + transport symmetry):**
- § 5.2 abuse-limit exception gains `signup_rate_limited` (gateway): a per-IP daily account-creation cap (`oauth.go createSignupAccount`, `SignupAccountsPerIPPerDay` over a 24h window) that ships **no** `Retry-After`/reset header and sits **outside** the `/v1/chat/completions` 30-RPS account clamp — the same shape as `feedback_rate_limited` / `oauth_state_rate_limited` / `demo_session_rate_limited`. Reclassified from `retryable:true` to `false` (moved from `gatewayRetryableByCode` to `gatewayPermanentCodes`); #548 left it `true` only because the round-3 SECURITY-MEDIUM revert didn't name it. **Buyer-visible envelope change:** the `signup_rate_limited` 429 now carries `retryable:false`. The header-agreement note's "converse does not hold" example was repointed from `signup_rate_limited` to the retryable `502` availability codes (`provider_error` / `upstream_provider_error`), which genuinely carry no `Retry-After` because `setGatewayRetryAfter` attaches one only to `503`/`504` and the fixed-window codes; the note now also records that the capacity-pause codes DO ship `Retry-After: 30` (they are not headerless).
- § 5.2 Overrides + "Known carried items" (2): the coordinator's **streaming** SSE terminal-error writer now honors the provider-supplied `inference_response_end.retryable` override the **non-streaming** writer (`writeProviderStructuredOutputError`) already did — via new `writeSSEErrorWithRetryable` at the synthesized-terminal-error site — so a buyer sees the identical `retryable` verdict for the same terminal structured-output outcome on both transports. Carried item (2) marked RESOLVED. Mirrors SPEC-019 §8. No settlement/money-path change.

**Change log v0.9.10 (2026-07-14, runbook item 18 — pre-dispatch route_snapshot_failed settlement):**
- § 17.7 quota-refund matrix gains a `500 route_snapshot_failed` row: a genuine no-provider failure is a **no-charge refund** (was: settled on the prompt estimate — SPEC-022 "Known limitations (A)", now resolved), gated on the coordinator's POSITIVE `X-MacProvider-Settlement-No-Prior-Dispatch` marker plus no finality header plus no gateway-retry prior dispatch. The coordinator stamps that marker centrally (`noPriorDispatchResponseWriter`) on any terminal response written while no provider has been **billably credited** for the request. "Credited" is the LEDGER-EXACT signal, not a request-log ordinal: `providerCredited` is set inside `recordRow` the instant a provider-bound billable row persists (`providerAssignedID != "" AND status != 503`), and `dispatchedThisAttempt` (reset per attempt, set before the provider relay) covers the current terminal attempt whose own billing row is recorded AFTER its write on the WS paths — a dispatched attempt whose terminal status is non-503 WILL be billed, so it is left unmarked; a dispatched attempt that terminates 503 (queue-full / relay-unavailable) is NOT billed and stays marked. This replaces the earlier `attemptN == 0` source, which over-counted (incremented on non-billed 503 rows → over-charge) and under-covered (incremented after the terminal WS write → under-charge). The positive-marker design (not absence-of-negative) makes a gateway-first deploy / coordinator rollback safe — an unmarked response settles on the estimate. Two unmarked/settled cases preserve provider work credited in `observe` mode: (1) coordinator-internal failover (marker withheld once a provider is credited); (2) gateway retry of an unmarked earlier response — a provider-dispatched `provider_*` 502 or a `no_provider` 503 from failover exhaustion after a billed attempt (a genuinely cold retried 502/503 is marked and does not poison the refund). § 17.1 notes the coordinator `500 route_snapshot_failed` is passed through verbatim. **Coordinator + gateway behavior change — deploy coordinator first, roll back in reverse.** SPEC-022 item (A) reconciled to resolved.

**Change log v0.9.9 (2026-07-14, SPEC-018 AC-45 gateway-strip reconciliation):**
- Added `X-MacProvider-Streaming-Mode` to the § 5.4 response-pass-through allowlist (and its outbound-strip-summary duplicate). The coordinator has always set this SPEC-018 AC-45 buyer-visible streaming-mode diagnostic on streaming `200` responses, but the gateway's blanket `X-MacProvider-*` strip removed it before the buyer on `api.malibu.tech`, making AC-45's "header absent" fail condition live in production. The gateway now forwards it, validated against AC-45's closed enum (`incremental` / `buffered_kill_switch` / `buffered_provider_downgrade`) and dropped otherwise (defense-in-depth against header-content injection past the strip). Resolves runbook item 15 / the SPEC-018 v0.2.4 "Known open gap" note. No wire-contract change beyond un-stripping an already-specified header; the header remains observation-only.

**Change log v0.9.8 (2026-07-12, SPEC-024 prefix-cache provider-visibility carve-out):**
- Narrowed § 1.3 Tier-2 survivability invariant (b): the raw buyer tag / `account_id` remain unrecoverable by the provider (one-way HMAC, non-side-channel-derivable), but the *derived opaque* `conv:` value MAY be provided to the provider in the inference request for provider-local prefix caching (SPEC-004 v0.3.2 FR-SR-2 / SPEC-008 v0.4.1 §2.2). No wire-contract change.
- **R2-audit reconciliation (2026-07-12, spec-only).** Swept residual text that still forbade the carve-out: the § 1.3 "provider-side caching remains guarded" clause now permits derived-key-scoped provider-local prefix caching; the `DELETE /v1/sticky` lifecycle bullet distinguishes the coordinator sticky **map** (buyer-purgeable) from the **provider-local** KV cache (independent TTL, not buyer-purgeable); the tag-trim step records the shipped Go `strings.TrimSpace` **Unicode** semantics (vs an ASCII-only reimplementation); invariant (b) and § 5.3.1 now disclose **cross-provider linkability**; § 5.3.1 adds a disclosure-completeness MUST-close item for provider receipt/retention. Bumped the SPEC-004 dependency to v0.3.2.
- **R3-audit reconciliation (2026-07-12, spec-only).** Two residual occurrences fixed: § 5.4.1's tag-trim rule still said "ASCII whitespace" (now Unicode `strings.TrimSpace`, matching § 1.3); and the § 1.3 "buyer-triggered deletion" lifecycle precondition addressed for the not-directly-purgeable provider KV cache.
- **R4-audit correction (2026-07-12, spec-only).** The R3 buyer-deletion reconciliation **overstated** the control (it claimed `DELETE /v1/sticky` "severs routing" / "halts extension" of the provider cache). Corrected to the honest position: because the derived key is deterministic and post-delete normal selection (SPEC-004 FR-SR-3) can re-route to the same provider and re-populate under the same key, buyer deletion is **neither a direct nor a reliable indirect** provider-cache purge — the provider entry's only dependable bound is its own TTL/LRU. Recorded as a genuine § 1.3 lifecycle-guard residual gap under option (a) (SPEC-024 v0.2 §13 / FR-CI10a), not papered over.
- **R5-audit correction (2026-07-12, spec-only).** The R4 honesty fix exposed that the § 1.3 terminal "any cache not meeting ALL conditions MUST NOT ship" rule would then forbid the very design option (a) ratifies. Carved that rule for the option-(a) provider-local cache.
- **R6-audit correction (2026-07-12, spec-only).** The R5 carve-out named only **one** partially-met condition (deletion); the audit noted **disclosure** is a **second** partial residual — the base sticky-affinity disclosure ships and stays hard-required, but the option-(a)-specific extensions (provider receipt/retention/non-purgeability + cross-provider linkability) are not yet disclosed (§ 5.3.1 MUST-close). The carve-out now names **both** residuals as knowingly-accepted/tracked, keeps the base disclosure + all crypto/scoping conditions hard-required, and drops a drifted hard line-number citation.

**Change log v0.9.7 (2026-07-06, issue #375 — gateway per-account admission guard):**
- Gateway enforces a per-account request-start token bucket before
  forwarding `/v1/chat/completions` to the coordinator. Default steady
  rate is `quotas.account_request_rate_per_second: 30` per gateway
  instance; default
  authenticated account concurrency is now `quotas.account_concurrency:
  4`. Both remain operator-configurable in `gateway.yaml`.
- The request-start token bucket is a non-authoritative abuse-shedding
  guard. Persistent daily token quota and in-flight concurrency
  reservations remain storage-backed and authoritative for money-path
  accounting. Process restart may reset the request-start bucket; it
  MUST NOT mint quota, bypass auth, or affect settlement.
- Fast request-start rejection returns `429` with `Retry-After` and
  OpenAI-compatible `X-RateLimit-*-Requests` headers; the gateway emits a
  structured log line with `request_id`, `account_id`, `limit_rps`, and
  `retry_after_s` for operator triage.

**Change log v0.9.6 (2026-07-06, issue #374 — bounded coordinator slot queue):**
- Non-pinned no-slot routing may use SPEC-002 v1.5.3's bounded
  coordinator-side pre-dispatch slot queue before returning 503. The
  queue is not unbounded gateway queueing; it is capped per
  `provider_id`, FIFO, and deadline-bound.
- Pinned provider/session requests retain immediate 503 behavior when
  the pinned target has no free slot.
- `queue_wait_ms` is a latency diagnostic and refund/billing-neutral:
  queue dwell does not create token usage, buyer debit, or provider
  payout by itself; expired queued 503s remain failed/refunded requests.

**Change log v0.9.5 (2026-07-02, issue #295):**
- § 17.7.1 clause 1 tightened: the standalone envelope now literally forbids the `choices` and `usage` KEYS (regardless of value shape), plus duplicate top-level keys and duplicate immediate `error.*` fields (including `error.code`, `error.type`), plus trailing garbage. Duplicate keys DEEPER inside `error.*` sub-objects (e.g. `error.details.foo.k` twice) are outside the corroboration trust gate and NOT required to reject — no smuggling risk. Earlier "no usage field with non-zero token counts" wording drifted from the gateway's producer-side enforcement and from the #232 harness-side corroboration, opening JSON smuggling shapes (`usage:null`, `usage:{}`, duplicate `choices`/`usage`/`error.code`, non-enumerated usage subfields like `total_tokens`, invalid trailing bytes). Aligned to what the token-level parser and buyer's OpenAI SDK actually see.
- Dropped hard-coded line-number citation on `writeProviderDisconnectedSSE` reference (function-name reference only, matching clause 4 pattern; line numbers drift as code around them changes).

**Change log v0.9.4 (2026-07-01, SPEC-015 v0.4):**
- § 1.6 and § 5.3.1 now disclose the SPEC-015 v0.4 / SPEC-022 model-verification limit: v0.4 settlement receipts verify the provider-reported request-start model hash against the route-time catalog snapshot, but do not detect a provider falsifying its own loaded-model hash measurement.
- The `/v1/models tier1_disclosure` example adds `model_verification_limit` so buyer/product surfaces can show the caveat alongside model identity and Tier 2 disclosure text.

**Change log v0.9.3 (2026-06-30, issue #278):**
- § 7.2 streaming settlement now also clamps the *upward*-correction direction (provider's reported completion_tokens is *under* the gateway's byte-based observation) using the SAME pure-absolute window `2 < overshoot ≤ 20`. In-window upward gaps settle at the provider-reported count with `token_source = "provider_reported"` (the provider's tokenizer is authoritative on its own output when the disagreement is small). Below 2 tokens: still trust the byte estimate (existing behavior, byte-based observation drives settlement). Above 20 tokens: still trust the byte estimate (stream-truncation / zero-report-fraud guard). Clamp window constants `clampFloorTokens=2`, `clampCeilingTokens=20` are shared between both directions — no direction-specific tuning.
- § 17.7 settlement matrix row 200 and § AC-37 acceptance criteria updated to describe the symmetric clamp shape in both directions.
- Live surfacing: scenario 07 of the 2026-06-30 v0.4 baseline rerun caught +6 / +7 / +9 / +9 over-bills across 4 of 40 successful streaming pairs on `augustass-macbook-air × Qwen3-32B-4bit` after PR #262 closed the downward channel. Gateway's `ceil(content_bytes / 4)` estimator runs ~7-15% high on English Qwen3-32B output; provider's tokenizer is authoritative. Surfaced as `token_source = "gateway_estimated"` rows that override the (correct) provider report. Fix mirrors PR #262 on the opposite branch of `settleReported`.

**Change log v0.9.2 (2026-06-29, issue #255):**
- § 7.2 streaming settlement now clamps provider-reported completion_tokens down to the gateway's byte-based observed value when the over-report falls inside the pure-absolute window `2 < overshoot ≤ 20` ("Streaming over-report clamp" subsection). Below 2 tokens: trusted as benign tokenizer noise. Above 20 tokens: trusted as density mismatch (byte-based observation is unreliable on dense content; clamping would risk under-billing). Clamped rows record `token_source = "gateway_estimated"` and preserve provider-reported `prompt_tokens`; gateway emits a structured log line carrying `request_id`, `account_id`, `reported`, `observed`, `overshoot`, `window_floor`, `window_ceiling`, `outcome` for audit triage.
- § 17.7 settlement matrix row 200 and § AC-37 acceptance criteria updated to reference the new clamp policy.
- Live surfacing: scenario 07 of the 2026-06-29 v0.3 baseline rerun caught +4 / +5 / +7 over-bills on `air5 × Qwen2.5-Coder-7B-Instruct-4bit`. Provider-side tokenizer counted EOS / chat-template stop tokens that never streamed as delta content.

**Change log v0.9.1 (2026-06-29, issue #211):**
- Gateway MUST forward `X-MacProvider-Account: <subject.AccountID>` on
  every forwarded buyer request — both the sticky and non-sticky
  routing paths. The pre-v0.9.1 gateway emitted this header only
  inside the sticky-routing conditional, leaving the non-sticky hot
  path account-blind; the coordinator could not attribute the
  resulting `request_log` row to the gateway account, breaking the
  composite `(account_id, external_request_id)` reconciliation key
  introduced in SPEC-002 v1.5.0. Bearer subjects forward
  `subject.AccountID = authn.Bearer.AccountID`; demo subjects
  forward `subject.AccountID = "demo:" + authn.DemoPayload.IP`.
- Gateway MUST pair `X-MacProvider-Account` with the upstream
  `Authorization: Bearer <UpstreamCoordinatorBearer>` header on
  every forward. The coordinator treats `X-MacProvider-Account` as
  an internal-routing header (see
  `coordinator/internal/buyer/server.go`
  `hasInternalRoutingHeader` / `internalBearerAuthorized` /
  `selectProviderExcluding`) and rejects buyer-port requests
  carrying it without the gateway-service-token bearer with
  `400 invalid_request`. Pre-v0.9.1 only the sticky path set the
  bearer (because only the sticky path set the account header);
  v0.9.1 hoists both together. Sticky-specific state — the
  `X-MacProvider-Internal-Conv` conversation key — remains gated
  by the sticky conditional and is still suppressed for demo
  traffic. (Caught by the issue-#211 R1 security audit; without
  this pairing every non-sticky chat would 400 against any
  v0.9.x+-aware coordinator.)
- Dependency bump SPEC-002 v1.3.4 → v1.5.0 to record the
  coordinator-side composite-key contract.

**Change log v0.9:**
- SPEC-015 v0.1.3 absorption: adds `X-MacProvider-Receipt` to the
  documented response-pass-through allowlist so the gateway forwards
  provider-issued non-streaming inference receipt headers unchanged.
  The inbound buyer request header strip rules are unchanged, and no
  second receipt-related `X-MacProvider-*` response header is added.

**Change log v0.8.3:**
- Enumerates the § 17.7 context-cancel refund invariant already enforced by gateway code: cancelled or timed-out buyer connections at quota or concurrency reservation gates MUST refund reservations before return and MUST NOT write a 500 to the dead connection.

**Change log v0.8.2:**
- Adds the SPEC-005 v0.3 X-1 quota-settlement row for SPEC-001 null-usage errors (`error_model_not_loaded`, `error_context_exceeded`, `error_queue_full`, `error_internal`): buyer quota debit is none, matching SPEC-005 zero provider credit and preserving H-005 zero-delta. Adds AC-NULL-USAGE-REFUND.

**Change log v0.8.1:**
- Audit-driven patch closing findings from the independent v0.8 audit. (A1, MAJOR) Restored the v0.7 "**before authentication**" header-strip rule that v0.8 had inadvertently weakened to "before coordinator forwarding"; added a normative WARN audit event on observed buyer-supplied `X-MacProvider-Internal-Conv`. (M1) Replaced the "ignore or reject" ambiguity with a normative **silent ignore** when `sticky_enabled: false`, so portable buyer SDKs that always include the header don't break against operators on the default-off posture. (M2) Constrained the HMAC secret-rotation overlap window to `DELETE /v1/sticky` lookups only; routing-time sticky-key derivation MUST use only the current secret (closes a silent TTL-extension path during rotation). (A2) Operationalized the F-1.5 Tier-2 survivability clause with four concrete invariants a future SPEC-008 audit MUST verify. No new wire-contract changes; no SPEC-001 movement.

**Change log v0.8:**
- Enables SPEC-004 v0.2 Pillar A by satisfying the § 1.3 sticky-caching guard for coordinator-internal sticky affinity: single-account ownership, explicit lifecycle, HMAC-SHA256 account-scoped key derivation, conditional buyer disclosure, and Tier-2 survivability are now normative requirements.
- Chooses `X-MacProvider-Conversation` as the buyer-supplied opaque conversation tag, derives `routing_internal.conversation_key` in the reserved `conv:` namespace, and transports it only on the gateway-to-coordinator hop as `X-MacProvider-Internal-Conv` with external nginx/header-stripping requirements.
- Refreshes the Tier 1 disclosure surfaces in § 1.6 and § 5.3.1 so sticky affinity disclosure is conditional on `routing.sticky_enabled: true`, while the default `sticky_enabled: false` posture preserves v0.7 buyer-visible behavior.
- Adds PG-9 to the production launch gate checklist for sticky disclosure parity across signup, docs, `/v1/models`, and SDK README surfaces before production operators enable sticky affinity.
- Adds the SPEC-004 v0.2 sibling relationship note: SPEC-004 owns routing-side sticky behavior, while SPEC-006 v0.8 owns gateway derivation, transport, disclosure, and satisfaction of the v0.7 preconditions.

**Change log v0.7:**
- Adds sleep-tolerant `/v1/status` semantics for Phase 7 P1: coordinator reachable with zero ready providers is `status: "idle"`, not `down`; `down` is reserved for coordinator/control-plane unreachability. Per-model status rows now include `ready_provider_count`, `available`, and `availability` so front doors can distinguish "available", "no awake provider", and "no free slots" without deriving competing rules. Front-door copy MUST render `idle` as a friendly no-awake-provider state, not as an outage.

**Change log v0.6:**
- Closes H-001 (privacy claims exceed enforcement), H-004 (model integrity is provider-reported), and H-006 (sticky caching forward-looking guard) from the 2026-05-29 independent security audit. Six additions: § 1.6 plaintext-to-provider disclosure (4 normative properties); § 5.3.1 `/v1/models` extension with `tier1_disclosure` block; § 5.3 model identity provider-reported note; § 1.3 sticky-caching guard; § 19 expectation-drift audit category; § 22 production launch gate checklist (8 items adapted from audit recommendations). Sibling patches (SPEC-001 v1.2.4 + SPEC-002 v1.1.5) close H-002 and H-003. H-005 (billing settlement) is largely already covered by D-CROSS-1 (refund matrix) + SPEC-001 v1.2.3 cancel-usage normative; verification deferred to BUILD_PHASE5 Phase C end-to-end test. No code changes; v0.6 implementation contract for BUILD_PHASE5 expanded by these additions.

**Change log v0.5:**
- Closes F-606-V3-1 and F-606-V3-2 from `specs/FIX_SPEC_006_V0_5_PROMPT.md`, the SPEC-006 follow-up filed by `specs/FIX_SPEC_001_V1_2_3_PROMPT.md`: streaming cancellation settlement now prefers SPEC-001 v1.2.3 provider-reported cancel `usage` from phase3-binary v1.2.4 (commit c94da11, tag v1.2.4) and falls back to byte estimation for pre-v1.2.4 providers; AC-37 now covers both actuals and fallback branches.

**Change log v0.4:**
- Closes SPEC-006-only regression findings F-606-V2-1 and F-606-V2-2 from `specs/SPEC-CROSS-006-v2-audit.md`: per-model degraded now cites SPEC-002 v1.1.4 § 4, FR-B1 without restating the rule, and AC-26, AC-29, AC-30, and AC-34 now spell out both branches with status, body shape, and verification commands.

**Change log v0.3:**
- Closes SPEC-006 cross-spec findings F-606-1 through F-606-8 from `specs/SPEC-CROSS-006-audit.md`: outbound coordinator header scrubbing, streaming disconnect estimation, per-model degraded cross-reference, `/poolz` gateway config, 502 error normalization, SPEC-003 audit-category inheritance, cross-spec governance wording, and status cache staleness.
- Encodes D-CROSS-1, D-CROSS-2, D-CROSS-3, D-CROSS-4, D-CROSS-5, and D-CROSS-6 for the coordinated release set, and folds in the narrow `specs/SPEC-006-v0-2-audit.md` AC fixes: AC-26 uses `GET`, AC-27 proves the 60-second bound, and AC-26 through AC-37 state status codes, response bodies, and verification commands.

**Change log v0.2:**
- Closes the cross-model audit in `specs/SPEC-006-audit.md`: 1 CRITICAL, 21 MAJOR, 9 MINOR findings, and 2 operator questions.
- Locks D1 v1 single-instance SQLite deployment, D2 HMAC-SHA256 demo tokens, and D3 streaming/error quota reservation and settlement policy.
- Adds precision for OAuth callback allowlisting and scopes, OpenAI request fields, API key entropy, revocation latency, feedback scope and summaries, capacity signal measurement, quota reservations, kill-switch persistence, provider-pinning header stripping, and failure-mode accounting.
- Adds AC-26 through AC-37 for the new security, lifecycle, feedback, capacity, provider-transparency, demo-token, and quota-settlement requirements.

**Change log v0.1:**
- Initial draft following design exploration in specs/design/spec-006/SPEC-006-design.md.
- Locked design choices captured from operator pre-commitments (see Section 2).
- Defines the separate Go gateway service at gateway/ and the buyer-facing HTTP surface at https://api.malibu.tech.
- Defines authentication, key issuance, quota enforcement, usage accounting, feedback capture, status transparency, kill switches, capacity-burst protection, storage contracts, front-door contracts, instrumentation, failure modes, audit categories, and acceptance criteria.
- Defers implementation to a later BUILD_PHASE5 or BUILD_PHASE6 prompt.

---

## Preliminary conformance unit IDs

SPEC-006 v0.9.59 registers `SPEC-006-R001`..`SPEC-006-R022` in
`specs/CONFORMANCE.json`. R001–R003 remain the paid-path chat, error, and
quota units. R004–R009 group additional existing obligation areas without
changing them:

- `SPEC-006-R001` — authenticated API-key paid chat entrypoint
  (`POST /v1/chat/completions`, §5, §6).
- `SPEC-006-R002` — buyer-visible error envelope and retryability
  (`error.code` / `error.retryable`, §5.2, §17).
- `SPEC-006-R003` — quota reservation, settlement, and refund on the chat
  path (§7, §17.7).
- `SPEC-006-R004` — `GET /v1/models` and tier-1 disclosure (§5.3). Buyer copy names no internal host and no spec document ID (v0.9.33).
- `SPEC-006-R005` — authenticated `GET /v1/usage` (§5.5), including `settlement_disclosure` with the same buyer-copy limit (v0.9.33).
- `SPEC-006-R006` — public `GET /v1/status` (§5.6).
- `SPEC-006-R007` — gateway kill switches (§2.7).
- `SPEC-006-R008` — unauthenticated public rate-card and stats overview
  (§2.2, §4.2); public rate-card cache bound of at most 300 s at the gateway
  plus the forwarded `max-age=300` (§2.2, v0.9.36; SPEC-005-R013 I3).
- `SPEC-006-R009` — demo-token traffic isolation from paid quota (§3.6).
- `SPEC-006-R010` — OpenRouter schema-2.4 models document (fixed and served
  rows, SPEC-018 tool and SPEC-019 structured-output descriptors), wholesale
  partner chat flags, dual SKU alias ids (§2.2, §5.3.2, §7.8, §17.9).
- `SPEC-006-R011` — OpenAI-compat tool_call_id rewrite before coordinator
  validation (§5, v0.9.27).
- `SPEC-006-R012` — Auto-derive prefix-cache conversation key for authenticated
  non-demo chat completions when no sticky buyer tag produced a key; forwarded
  as `X-MacProvider-Internal-Conv-Cache` so SPEC-024 ConversationCache can populate
  across tool turns without sticky routing (§5.4.1, v0.9.28).
- `SPEC-006-R013` — Buyer chat-completions usage includes OpenAI
  `prompt_tokens_details.cached_tokens` for observed prefix reuse (§5.4, v0.9.30;
  SPEC-024 §8).
- `SPEC-006-R014` — Auto-prefix tags hash the stable system+tools scaffold when
  present so unique user questions share a ConversationCache key (§5.4.1, v0.9.31);
  a buyer `prompt_cache_key` partitions the tag per session (v0.9.71); on
  `/v1/messages`, `metadata.user_id` does the same (v0.9.81); keys are scoped
  per credential and a Chat/Responses `user` partitions the tag (v0.9.97).
- `SPEC-006-R015` — Coordinator slot reservation is released on provider accept;
  occupancy after accept is the consumed pool snapshot plus heartbeat; bounded
  slot-queue deadline is at most 10 seconds (§7.8, v0.9.32).
- `SPEC-006-R016` — Buyer engine selection: `X-MacProvider-Engine-Select`
  closed vocabulary, `invalid_engine_selection` / `engine_unavailable`,
  internal `X-MacProvider-Internal-Engine` transport, and the
  `X-MacProvider-Engine` served-class disclosure (§5.4.2, §8.3, v0.9.34;
  SPEC-042-R014).
- `SPEC-006-R017` — Buyer usage exposes an authenticated auto-prefix cache hit
  in both the OpenAI nested field and the billing-aligned flat field (§5.4,
  v0.9.39; SPEC-024-R003).
- `SPEC-006-R018` — Pool-attested model buyer surface: pool-scoped
  `/v1/models` view, creator-signed price disclosure, and response disclosure
  headers for SPEC-042-R015 entries (§5.4.3, v0.9.43; SPEC-005-R015,
  SPEC-043-R014).
- `SPEC-006-R019` — Buyer privacy mode: `X-MacProvider-Privacy-Mode` closed
  vocabulary mapped onto existing relay-blind and Trusted Pool paths, fail-closed
  codes, and the effective-mode disclosure headers (§5.4.4, v0.9.51).
- `SPEC-006-R020` — Route trace forwarding: the gateway forwards only an exact
  SPEC-002-R007 `X-MacProvider-Route-Trace` value (§5.4.4, v0.9.51).
- `SPEC-006-R021` — Selection-preserving tool dispatch and model/runtime
  capability projection (§5.4, §5.3.2, §5.6; SPEC-018-R006).

- `SPEC-006-R022` — Native inline-image Chat Completions, exact qualified
  capacity, immutable media binding and accounting (§5.4.5).

- `SPEC-006-R029` — Hosted swarm token and dollar caps, and per-seat latency in
  the swarm usage read (v0.9.93).
- `SPEC-006-R030` — Router Backend Phase A: router-only chat completions,
  isolated routed billing, and privacy-preserving passthrough (v0.9.100,
  `Related: #2688`).
- `SPEC-006-R034` — Request inspector: authenticated, account-scoped,
  keyset-paginated `GET /v1/activity` returning per-request metadata only
  (§5.5.2, v0.9.110, `Related: MalibuAI/malibu-core#156`); fleet, routed
  (including TEE) and media requests (v0.9.112,
  `Related: MalibuAI/malibu-core#169`).
- `SPEC-006-R035` — Orthogonal trust tiers: `X-Malibu-Trust` closed
  vocabulary, fail-closed tier routing and media refusal (§5.4.7, v0.9.114,
  `Related: MalibuAI/malibu-core#40`).
- `SPEC-006-R038` — `X-Malibu-*` wire branding aliases: request alias
  folding with fail-closed conflict rejection, response mirrors, internal
  namespace stripping and `owned_by: malibu` (v0.9.134,
  `Related: MalibuAI/malibu-core#40`).
- `SPEC-006-R039` — `X-Malibu-TEE` boundary disclosure on attested TEE
  route responses and gateway-owned `X-Malibu-*` response namespace
  (§5.4.8, v0.9.136, `Related: MalibuAI/malibu-core#294`,
  `MalibuAI/malibu-core#338`).
- `SPEC-006-R040` — RFC 8628 device authorization: a CLI or agent gets a
  revocable API key after the buyer approves its user code in Console
  (§6.6a, v0.9.143, `Related: MalibuAI/malibu-core#300`).
- `SPEC-006-R041` — Routed voice: speech, transcription and realtime
  sessions on the media lane (§5.15, v0.9.170).
- `SPEC-006-R045` — Permanent account deletion by an operator (§5.16,
  v0.9.200).
- `SPEC-006-R047` — Permanent account deletion by its owner and the 30-day
  sign-in hold (§5.16a, v0.9.218).
- `SPEC-006-R046` — App Attest guest chat and the free lane for the Malibu
  iPhone app (v0.9.204, default off).
- `SPEC-006-R036` — Signed RAM-only dynamic gateway runtime policy plane:
  decoupled operational tuning knobs (`macprovider.gateway-policy.v1`),
  domain-separated Ed25519 verification, monotonic anti-rollback, enclave
  clamps, and structural exclusion of security/privacy controls (v0.9.128,
  `Related: MalibuAI/malibu-core#186`).

`requirement_id_migration` is `complete`. R004–R022 are not promoted from
this close. Signed journey-result evidence is still required before any of
those rows can become conformant.

## 1. Scope

### 1.1 Mission

SPEC-006 defines Mac Provider's first public buyer-facing surface.

The buyer-facing surface is a free, capped, OpenAI-compatible API for a live volunteer Mac pool.

The public API is served by a separate Go gateway service in `gateway/`.

The canonical buyer URL is:

```text
https://api.malibu.tech
```

The gateway fronts the Phase 4 coordinator and exposes only buyer-safe endpoints.

The coordinator remains a router.

The coordinator remains responsible for provider WebSocket admission, provider pool state, routing, preflight, request forwarding, SSE relay, and request logging.

The gateway is responsible for buyer identity, buyer API keys, quota, public status shaping, user feedback, kill switches, capacity-burst controls, and public error normalization.

### 1.2 In scope

SPEC-006 covers:

- A separate Go gateway service under `gateway/`.
- Public endpoint routing at `api.malibu.tech`.
- Public `/v1/models`.
- Public `/v1/chat/completions`.
- Experimental operator-gated public `/v1/messages` facade.
- Public `/v1/usage`.
- Public `/v1/status`.
- Public authenticated `/v1/feedback`.
- GitHub OAuth account creation.
- Optional email magic-link account creation if a practical free tier is available.
- API key issuance, hashing, revocation, and regeneration.
- Default account daily token quota.
- Unauthenticated demo quota.
- Per-account concurrency cap.
- Per-IP signup issuance limit.
- Per-request `max_tokens` cap.
- Public provider transparency rules.
- Status endpoint aggregation rules.
- Gateway kill switches.
- Capacity-burst tier escalation.
- User feedback rating capture and aggregation.
- Front-door contract for the existing Vercel demo.
- Single-page documentation contract.
- Storage interface and SQLite v1 schema requirements.
- Configuration shape in `gateway.yaml`.
- Instrumentation and metrics.
- Failure-mode mapping and OpenAI-shaped error envelopes.
- Acceptance criteria and deterministic verification steps.
- Audit categories for future review.

### 1.3 Out of scope for v1

SPEC-006 v1 explicitly does not specify:

- Stripe.
- Public-buyer metered payment, paid plans, or card checkout.
- Public-buyer invoicing (wholesale partner USD statements are SPEC-005 D1a, operator-issued, not a SPEC-006 Stripe rail).
- Refunds.
- Provider payout.
- Revenue share.
- Provider tipping.
- Donations.
- Donation button.
- "Support us" link.
- Payment-adjacent UI.
- Captcha-first signup.
- Full chart-based dashboard.
- Email reports.
- Weekly digests.
- Vision endpoints.
- Embeddings endpoints.
- Reranking endpoints.
- Batch jobs.
- Dedicated capacity reservation.
- Tool execution.
- Strict schema-enforced structured outputs.
- Prompt moderation.
- Content classification systems.
- Complex abuse-scoring ML.
- Long buyer-side queueing.
- Mintlify-style docs platform.
- ReadMe-style docs platform.
- GitBook-style docs platform.
- Multi-region coordinator deployment.
- Cloudflare Workers deployment.
- Vercel Functions deployment.
- Lambda@Edge deployment.
- Multi-surface brand architecture.
- Separate docs subdomain.
- Separate status subdomain.
- Bring-your-own-key support.
- Custom model upload.
- Enterprise tier.
- SOC 2.
- HIPAA.
- Compliance certifications.

These items belong to v0.2, SPEC-005, SPEC-007, or later specs.

**v0.9.60 fleet persistence amendment (SPEC-037-R014).** The historical
non-buyer-purgeable limitation below applies to legacy hot-cache providers.
A provider advertising `fleet_cache_protocol: 1` may receive durable reuse
eligibility only through authenticated coordinator grants. `DELETE /v1/sticky`
must durably revoke every registered account scope, including cache-only scopes,
and report pending until the serving providers acknowledge local hot/disk purge.
Disconnected providers reconcile before further eligible grants. Fresh inference
may continue while cache eligibility is denied. The published disclosure in §1.6
must distinguish this protocol from legacy independent-TTL hot caches. Privacy
requests receive neither grants nor reusable cache state. SPEC-037 §10 owns
revocation, retention and format details; no billing computation changes.

**Provider-side caching remains guarded.** Prompt-result cache, arbitrary provider-side request state retention, or any cache not explicitly covered by this section remains OUT OF SCOPE. SPEC-006 permits SPEC-004 coordinator-internal sticky affinity, using a gateway-derived `routing_internal.conversation_key` in the reserved `conv:` namespace. **(Narrowed, v0.9.8 — SPEC-024 prefix-cache carve-out:)** provider-*local* prefix caching **keyed on that derived `conv:` value** is now additionally permitted (SPEC-024 v0.2 §11–§12; SPEC-004 v0.3.2 FR-SR-2 / SPEC-008 v0.4.1 §2.2). The guard below still applies to it: the derived key remains account-scoped and unforgeable, the provider never learns the raw tag/`account_id`, and the provider cache carries no account dimension of its own (SPEC-024 v0.2 §11). Sticky affinity is disabled by default (`routing.sticky_enabled: false`) and MUST NOT change buyer-visible behavior unless an operator explicitly enables it.

The § 1.3 guard is satisfied for SPEC-004 v0.2 Pillar A only if all of the following remain true:

- The cache is buyer-owned, single-tenant, non-transferable across buyers. **(v0.9.8 precision:)** "buyer-owned" here is the **account-scoping** sense — a cache entry holds exactly one account's data and is non-transferable across buyers — **not** literal buyer custody or deletion-control: the option-(a) provider-local KV is provider-retained and not buyer-purgeable (see the deletion bullet below).
  - v0.8 satisfaction: `routing_internal.conversation_key` MUST be scoped to exactly one authenticated `account_id`. The gateway MUST refuse to derive or forward a conversation key when the request cannot be attributed to one account or when any input attempts to bind the key to more than one account. Cross-account spoofing MUST be structurally impossible at the gateway by deriving the `conv:` value from the authenticated `account_id`, not from buyer-trusted account claims.
- The cache has explicit lifecycle: creation, eviction, and buyer-triggered deletion. **(v0.9.8 — provider-local prefix cache; honest limitation:)** this precondition is fully satisfied only for the **coordinator sticky map** (`DELETE /v1/sticky` purges it directly). It is **NOT** fully satisfied for the **provider-local KV cache**, and v0.2 does not pretend otherwise: because the derived `conv:` key is **deterministic** (same account + tag ⇒ same key, next bullet) and post-deletion **normal** selection (SPEC-004 FR-SR-3) MAY still route to the same provider, that provider can reuse and **re-populate** its entry under the same key after a delete. So buyer deletion is **neither a direct nor a reliable indirect** purge of provider-local state — the provider entry's **only** dependable bound is the provider's own TTL/LRU (SPEC-024 v0.2 §11 FR-CI4). This is a genuine **residual gap in the § 1.3 lifecycle guard under option (a)**, recorded (not papered over) as the SPEC-024 v0.2 §13 / FR-CI10a disclosure-completeness item; closing it would require a provider-side conv-key purge primitive (not shipped).
  - v0.8 satisfaction: the gateway MUST create a conversation key on an authenticated buyer request that includes a valid `X-MacProvider-Conversation` tag when `routing.sticky_enabled: true`, and MUST NOT create a **sticky-affinity key** otherwise. **(v0.9.28 narrowing:)** That MUST NOT applies specifically to sticky-affinity keys. Prefix-cache auto keys (reserved `auto.prefix.*` namespace, SPEC-006-R012) MAY be created for authenticated non-demo chat completions without the buyer header and without `routing.sticky_enabled`; they do not pin a provider and do not enable SPEC-004 sticky affinity. Coordinator eviction is governed by SPEC-004 v0.2 `routing.sticky_ttl_s`, `routing.sticky_max_entries`, TTL expiry, and LRU behavior; the gateway MUST cite that coordinator TTL as the authoritative sticky retention window in buyer-facing disclosure. Buyers MUST be able to trigger account-scoped deletion with `DELETE /v1/sticky`, which is authenticated, idempotent, purges all sticky entries for the caller's account, and returns `{ "purged": true, "entries": N }`. **(v0.9.8 clarification:)** `DELETE /v1/sticky` purges the **coordinator sticky map** only. The **provider-local** prefix-cache entry keyed on the same `conv:` value is a separate store bounded by the provider's own TTL and LRU (SPEC-024 v0.2 §11 FR-CI4, shipped default 43,200 s); it is **not** buyer-purgeable and is not governed by the coordinator TTL — its reuse-eligibility ends when the provider TTL/eviction lapses, independent of the sticky-map deletion. This lifecycle split is a SPEC-024 v0.2 §13 disclosure-completeness item.
- Tenant isolation is cryptographically enforced; cache keys include account ID plus per-request entropy.
  - v0.8 satisfaction: the gateway MUST derive the opaque suffix with HMAC-SHA256 over the authenticated `account_id`, the sending credential (v0.9.97) and the buyer-supplied conversation tag; the tag is the buyer-provided per-request entropy for this guard. Two gateway instances MUST derive byte-identical keys for identical inputs and different keys across accounts and across credentials of one account. The normative algorithm is:
    1. Authenticate the request and obtain canonical `account_id`.
    2. Read the buyer tag from `X-MacProvider-Conversation`.
    3. Reject tags shorter than 1 byte, longer than 128 bytes after trimming leading/trailing whitespace, or containing characters outside `[A-Za-z0-9._:-]`. **(v0.9.8 byte-fidelity note:)** the shipped gateway trims with Go `strings.TrimSpace`, which strips **Unicode** whitespace (e.g. NBSP `U+00A0`), not only ASCII; a reimplementation that trims only ASCII whitespace can diverge on tags wrapped in Unicode whitespace (accepted+normalized by the shipped gateway, rejected by an ASCII-only trimmer). This affects only within-account tag canonicalization; cross-account isolation is unaffected because `account_id` is inside the HMAC regardless.
    4. Construct `domain = "spec006-v0.8-sticky-conversation-v2"` and `cache_scope`, the credential that sent the request: `"key:" || key_id` for an API key, `"wallet_session:" || session_id` for a wallet session. **(v0.9.97:)** two credentials of one account derive different keys, so they never share a provider prompt cache.
    5. Construct `message = lp(domain) || lp(account_id) || lp(cache_scope) || lp(buyer_tag)`, where `lp(x)` is the 8-byte big-endian byte length of `x` followed by the bytes of `x`.
    6. Compute `digest = HMAC-SHA256(MACPROVIDER_KEY_HASH_SECRET, message)`.
    7. Encode the digest with unpadded base64url and emit `routing_internal.conversation_key = "conv:" || encoded_digest`.
    `MACPROVIDER_KEY_HASH_SECRET` rotation MUST follow the existing gateway key-hash secret rotation cadence. During rotation, implementations MAY accept the previous secret for `DELETE /v1/sticky` lookups only (so a buyer can purge keys derived under the prior secret), provided single-account scope is preserved; **routing-time sticky-key derivation MUST use only the current secret** so the rotation overlap window cannot silently extend the effective sticky TTL. The raw buyer tag and raw account ID MUST NOT appear in coordinator logs as the opaque suffix. Because `account_id` and `cache_scope` are inside the HMAC message and the secret is gateway-held, a tag collision between two accounts, or between two credentials of one account, cannot create the same `conv:` value by construction.
- Buyer-facing disclosure explicitly states cache existence and retention semantics.
  - v0.8 satisfaction: when and only when `routing.sticky_enabled: true`, the § 1.6 production disclosure, `/v1/models tier1_disclosure.sticky_affinity`, single-page docs, signup flow, and operator-distributed SDK READMEs MUST disclose sticky affinity, the `sticky_ttl_s` retention window, and the privacy tradeoff that related requests are preferentially routed to one provider during that window.
- The cache survives the Tier 1 to Tier 2 transition with privacy guarantees that match Tier 2 trust controls.
  - v0.8 satisfaction: sticky semantics MUST NOT depend on plaintext-only provider assumptions. A future SPEC-008 Tier-2 attestation/encryption regime MUST preserve account scoping, TTL expiry, buyer-triggered deletion, and the `conv:` namespace without exposing raw buyer tags or account IDs to providers. Concrete invariants a Tier-2 audit MUST verify survive: (a) `account_id` remains inside the HMAC message and cross-account `conv:` collision remains structurally impossible; (b) **(narrowed, v0.9.8 — SPEC-024 prefix-cache carve-out)** the raw buyer tag and `account_id` remain **unrecoverable** by the provider — the `conv:` value is a one-way account-scoped HMAC and is NOT reconstructable by the provider from side-channel traffic — **but** the *derived opaque `conv:` value* MAY be explicitly provided to the provider in the inference request for provider-local prefix caching (SPEC-024 v0.2 §11–§12; SPEC-004 FR-SR-2 / SPEC-008 §2.2 carve-out); the provider thereby learns a stable per-conversation identifier (the correlation sticky affinity already grants, and — because the key is forwarded on cache misses and re-routes — potentially across more than one provider over the conversation's life) but never the raw values; (c) `DELETE /v1/sticky` remains account-scoped and authenticated (coordinator sticky map only — the provider-local prefix cache has an independent, non-buyer-purgeable TTL, see the lifecycle bullet above and SPEC-024 v0.2 §13); (d) TTL expiry remains coordinator-enforced (not provider-self-reported). Tier-2 work MAY change provider-leg confidentiality, but it MUST NOT weaken (a), (c), or (d), nor the raw-value-unrecoverability half of (b).

Any partial implementation of caching that does not meet ALL of the above MUST NOT ship. This is a forward-looking guard against the H-006 audit finding. **(v0.9.8 — option (a) carve-out, resolving the guard-vs-ratification tension:)** this MUST-NOT-ship rule governs the v0.8 **coordinator-internal sticky affinity** in full — all conditions above remain hard requirements for it. For the **option-(a) provider-local prefix cache**, the account-scoping, key-unforgeability, no-independent-account-dimension, and Tier-1→Tier-2 survivability conditions all hold and remain hard-required. **Two conditions are only partially met, and both are knowingly-accepted, operator-ratified (option (a), 2026-07-12), and explicitly tracked — not treated as unmet guards that block shipping:**
1. **Buyer-triggered deletion** — fully enforced for the coordinator sticky **map** (`DELETE /v1/sticky`); the provider-KV layer has **no** direct buyer purge (deterministic key + post-delete same-provider re-population), bounded only by provider TTL/LRU (see the lifecycle bullet above).
2. **Buyer-facing disclosure** — the **base** disclosure (sticky affinity exists, the `sticky_ttl_s` retention window, and the preferential-routing/correlation tradeoff) **is** shipped and remains **hard-required**. The **option-(a)-specific extensions** — provider *receipt* and *independent, non-purgeable retention* of the derived identifier, and *cross-provider linkability* — are **not yet** in the shipped buyer disclosure and are tracked as a **MUST-close** completeness item (§ 5.3.1; SPEC-024 v0.2 §13 / FR-CI10a).

Both residuals are recorded (not papered over) as SPEC-024 v0.2 §13 / FR-CI10a disclosure-completeness items; closing them needs a provider-side conv-key purge primitive and the extended disclosure copy (neither shipped). The MUST-NOT-ship rule continues to bar in full any provider-side cache that fails account-scoping, key unforgeability, the no-independent-account-dimension property, or the **base** disclosure obligation.

### 1.4 Relationship to SPEC-001

SPEC-001 defines the provider-side Phase 3 binary and the local OpenAI-compatible inference shape.

SPEC-006 MUST preserve SPEC-001 v1.2.2 behavior for:

- `/v1/models` model identifiers.
- Tolerance for `/` and `\/` in model IDs.
- `/v1/chat/completions` request body semantics.
- ASCII case-insensitive model identifier matching.
- Streaming SSE behavior.
- Syntactic acceptance of normal OpenAI chat fields forwarded to providers.

SPEC-006 MUST NOT modify SPEC-001.

SPEC-006 MAY add stricter public gateway limits before forwarding, including `max_tokens` caps, quota checks, auth checks, and kill switches.

### 1.5 Relationship to SPEC-002

SPEC-002 defines the Phase 4 coordinator.

SPEC-006 layers on top of SPEC-002. The base relationship was established in SPEC-002 v1.1.5; the current SPEC-006 v0.9.12 depends on SPEC-002 v1.5.4 (bounded slot queue plus the account-scoped reconciliation key lineage — see header `Depends on` line and §6 forward-header rule).

SPEC-006 MUST preserve SPEC-002's router-only charter.

SPEC-006 MUST NOT move buyer identity, quota state, account session state, or public signup flows into the coordinator.

SPEC-006 MUST require the coordinator buyer listener to be reachable only from localhost after migration.

SPEC-006 MUST require the gateway to use a configurable coordinator backend list.

SPEC-006 MUST NOT expose SPEC-002 operator endpoints at `api.malibu.tech`.

SPEC-006 normatively cannot mutate SPEC-001 or SPEC-002 during SPEC-006-only implementation or fix cycles.

Cross-spec audit cycles MAY propose coordinated patches across multiple specs. When those patches land, all affected specs bump versions in lockstep; the cross-spec FIX prompt is the governance vehicle, not unilateral SPEC-006 edits.

### 1.6 Tier 1 disclosure: plaintext cooperative inference

SPEC-006 default mode is Tier 1 cooperative inference. The following default-mode disclosures do not replace the opt-in SPEC-049 privacy-class claims and limitations:

1. **In default mode, buyer prompts and provider responses are plaintext to the gateway and the serving Mac.** Providers can technically observe prompts and outputs that route through their machine. This is acceptable for cooperative deployments where buyer and provider have an established trust relationship; it is NOT a private-inference guarantee.
2. **Default mode provides no hardware attestation or runtime integrity check on providers.** The coordinator admits providers based on `provider_id` match (pinned tier) or rate-limited provisional admission. Once admitted, the provider runtime is trusted to faithfully serve requests; this API does NOT cryptographically verify this.
3. **Model identity is provider-reported.** `/v1/models` distinguishes provider-reported model IDs, catalog-known hash status, and settlement-enforced receipt matching. Settlement enforcement applies only to included paid entrypoints in enforce mode after a receipt matches the route-time catalog snapshot; excluded paths are legacy direct provider tunnels and the coordinator buyer listener that bypass the gateway paid ledger, unless those paths are separately disabled or migrated behind the gateway paid ledger. Mixed pools are not described as fully verified.
4. **v0.4 settlement receipts verify the provider-reported request-start model hash against the route-time catalog snapshot.** They do not detect a provider falsifying its own loaded-model hash measurement.
5. **Settlement-integrity labels are receipt-bound for covered paid entrypoints while verified-model settlement is in enforce mode: a settlement-capable receipt must match the route-time catalog snapshot before buyer debit or provider settlement can finalize.** In observe mode, this label is disclosure-only and does not change buyer debit or provider payout. Compute integrity is a sampled, overt distribution-drift gate with observe, warn-only, and enforce-mode logic; buyer-visible compute-integrity settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available. Do not describe settlement-integrity labels as proof of honest computation, hardware integrity, binary integrity, private inference, or malicious-provider resistance.
6. **Observe mode may record receipt and model-hash diagnostics, but it cannot claim verified model integrity and it does not change buyer debit or provider payout.** Enforce mode may settle only covered paid entrypoints listed in this disclosure whose settlement-capable receipt reaches verified finality; mixed pools are not described as fully verified.
7. **Pending means quota or balance can remain reserved while receipt verification is incomplete.** Non-verified terminal outcomes release or refund that reservation. A relay-blind request is charged only on relay_blind_settled; any other terminal outcome releases or refunds its reservation. pending: receipt verification is still incomplete and the reservation is not final usage. verified: a settlement-capable receipt matched the route-time catalog snapshot and can finalize buyer debit and provider settlement. quarantined: not charged because model-integrity or receipt verification failed; this is not labeled as buyer fault. zero_settled: not charged because no billable verified work was produced; this is not labeled as buyer fault. relay_blind_settled: charged under the relay-blind settlement lane. Model identity is checked against the signed catalog exactly as for plaintext routing, and usage is provider-signed and capped by the buyer's declared bounds. A relay-blind request is never reported as verified and never counted as verified work.
8. **Buyer cancel, gateway timeout, provider error, or upstream disconnect can create a partial charge only when a settlement-capable receipt binds the delivered output prefix and partial usage.** Streaming failover is transparent only before response bytes are committed. After the first buyer-visible SSE event, a provider disconnect terminates the stream with `provider_disconnected` and the buyer may retry as a new request. That retry is a separate billable request with its own reservation and settlement; cross-request overlapping output is not deduplicated. Settlement remains limited to delivered, receipt-verified output prefixes and must not double-charge overlapping output if a future resume or failover protocol spans multiple provider attempts; verified here means receipt-bound under the provider-reported-hash caveat above.
9. **Buyer receipt and status surfaces expose pending, verified, quarantined, zero_settled, and relay_blind_settled labels without raw prompts or raw outputs.**
10. **Default mode makes NO private-inference, hardware-attestation, runtime-binary-attestation, provider-private-prompt, untrusted-provider, malicious-output-prevention, or provider-falsified-model-measurement detection claims. The opt-in privacy class has the separate, limited protections described on /privacy.** Any buyer-facing language, including front-door copy, docs, error messages, API responses, marketing material, and this spec, MUST be consistent with these limitations.
11. **When sticky affinity is enabled for an account, related requests are preferentially routed to one provider for up to `routing.sticky_ttl_s`.** That provider can observe and correlate more of the buyer's traffic than under default round-robin routing. This disclosure is required only when `routing.sticky_enabled: true`; with the default `routing.sticky_enabled: false`, there is no sticky routing and no new sticky-specific privacy posture beyond properties 1-10 and 12.
12. **Authenticated non-demo chat completions may let the serving Mac reuse an encrypted provider-local KV cache under an opaque HMAC conversation identifier. Reuse remains bounded by the conversation-cache TTL (12 hours by default); encrypted files are cleanup-bounded by the configured retention (12 hours by default) and cleanup does not extend reuse. Older provider versions may use up to 3 days for both. The identifier does not pin routing or reveal your account id to the provider. DELETE /v1/sticky durably revokes registered cache scopes; its response remains pending while a disconnected provider or coordinator restart delays provider acknowledgement. GET /v1/sticky reports whether acknowledgements remain pending without starting another revocation.**
13. **Router-only catalog models are dispatched through the gateway's outbound router adapter rather than a local Mac provider. Prompts and responses are plaintext to the gateway and the external router backend. External routers provide no hardware attestation and emit no signed provider settlement receipts (`receipt: "none"`, settled as `gateway_metered` from gateway-observed usage). The gateway strips caller `user` labels, sets `store: false`, sends an opaque per-credential rotating HMAC `prompt_cache_key`, and bounds `usage.prompt_tokens_details.cached_tokens` to `[0, prompt_tokens]` for cache-hit discount settlement and buyer usage reporting.**

These limitations are deliberate. Tier 2, a future SPEC-008 milestone and not in current Tier 1 scope, would add hardware attestation, provider-leg encryption, model catalog enforcement, and untrusted-provider safety. Properties 1-10, 12, and 13 remain normative for default mode; SPEC-049 governs the opt-in privacy class. Property 11 is conditional on `routing.sticky_enabled: true`.

Production gate: this disclosure MUST appear in substantively equivalent language in:

- The front-door signup flow before the user receives an API key: one prominent paragraph.
- The docs at `https://malibu.tech/docs`: the API key page, which has the curl and SDK examples.
- The `/v1/models` response as a top-level `tier1_disclosure` field with the same plaintext-to-provider wording.
- The README.md of any client SDK distributed by the operator.

When `routing.sticky_enabled: true`, the same appearance points MUST also include the sticky affinity disclosure in property 11. When `routing.sticky_enabled: false`, operators are not required to surface sticky-specific disclosure language beyond `/v1/models tier1_disclosure.sticky_affinity.enabled: false`.

### 1.7 Relationship to SPEC-003

SPEC-003 made provider onboarding easy through distribution and lifecycle tooling.

SPEC-006 makes buyer onboarding easy through web identity, immediate key issuance, examples, and low-friction quota-limited API access.

SPEC-006 inherits SPEC-003's lesson that the actual user-shaped path must be integration-tested, not only code-reviewed.

### 1.8 Relationship to SPEC-004, SPEC-005, and SPEC-007

SPEC-004 v0.2 defines the routing-side contract for smart routing and sticky affinity, including `routing_internal.conversation_key`, the reserved `conv:` namespace, ε-cohort sticky promotion, breaker composition, sticky TTL, and the rule that sticky keys MUST NOT be accepted from direct buyer traffic. SPEC-006 v0.8 fulfills the gateway side of that contract: deriving the account-scoped conversation key, transporting it to the coordinator, disclosing the privacy posture, and satisfying the v0.7 § 1.3 sticky-caching preconditions. Pillar A implementation may proceed only when SPEC-004 v0.2 and SPEC-006 v0.8 are both audited ACCEPT and a SPEC-004 build prompt for Pillars B/C/D/A is run.

SPEC-005 rewards, payouts, provider contribution economics, and any payment-adjacent flows remain out of scope.

SPEC-007 marketplace or third-party marketplace seller integration remains out of scope.

SPEC-006 MAY record data that later specs use, such as provider contribution counters and user feedback ratings.

SPEC-006 MUST NOT create buyer-visible payout, earning, donation, or payment promises other than the SPEC-052 balance.

### 1.9 Critical constraints

SPEC-001 and SPEC-002 are locked and unchanged during SPEC-006-only implementation and fix passes.

SPEC-006 layers on top of the SPEC-002 coordinator. (Current dependency: SPEC-002 v1.5.4; base relationship established in v1.1.5 — see §1.5 and the document header `Depends on` line.)

Cross-spec dependencies are read-only references.

SPEC-006 MUST NOT propose unilateral changes to SPEC-001 or SPEC-002 outside a coordinated cross-spec audit/fix cycle.

OpenAI compatibility is normative.

Any OpenAI Python or JavaScript SDK call against `https://api.malibu.tech/v1/chat/completions` with a valid bearer key MUST succeed for supported models.

Deviation from OpenAI's chat completion request/response shape MUST be documented as a known divergence.

The d-inference source is clean-room for SPEC-006.

SPEC-006 authors and implementers MUST NOT inspect d-inference source while drafting or implementing this gateway.

Buyer-facing responses MUST NOT include provider hostnames, internal coordinator URLs, operator keys, signing keys, stable provider IDs, or any other buyer-visible secret.

Buyer-facing disclosure prose on `/v1/models` `tier1_disclosure`, `/v1/usage` `settlement_disclosure`, the docs, and the console MUST NOT name provider hostnames, internal coordinator URLs, or spec document IDs. Describe excluded legacy direct-tunnel paths, verified-model settlement, and compute integrity in plain language. Spec document IDs remain in implementer comments and in non-buyer sections of this spec. This amendment does not rename the pre-existing relay-blind compatibility token `spec-041-v0.1`.

The gateway MUST be horizontally scalable from day 1.

The gateway MUST forbid in-process authoritative quota, concurrency, billing, or session state. Non-authoritative process-local request-start buckets are allowed only for preflight abuse shedding as described in §4.6 and §7.3.

The gateway MUST require data layer abstraction.

SPEC-006 v1 deploys as a single gateway instance with SQLite on Pearl VPS.

The stateless-handlers requirement preserves multi-instance feasibility but is not exercised in v1.

See Section 14.2 for the storage layer's role in this constraint.

Usage events, feedback events, and audit logs MUST be append-only (usage events may be deleted only past the §14.3a retention floor).

No hot-path storage design MAY require row updates for usage, feedback, or audit history.

Bearer-token validation MUST be achievable in less than 1 ms p95 against the storage layer.

M4 and M1 partner Macs currently serving direct buyers at `m4.malibu.tech` and `m1.malibu.tech` remain operational.

Gateway does not intercept those legacy direct-tunnel paths.

---

## 2. Locked decisions

This section reproduces the operator's pre-commitments from `specs/BUILD_SPEC_006_PROMPT.md` "Locked design choices."

Cross-references have been updated to match this document's section numbering.

Punctuation has been normalized for prose flow.

Substantive content is unchanged.

Any apparent semantic divergence from the BUILD prompt is a bug to be fixed in subsequent revisions.

This section is read-only design input and MUST NOT be treated as a place to propose alternatives.

### 2.1 Architecture

- **Separate Go gateway service** at `gateway/` (consistent with the existing `phase3-binary/` and `coordinator/` naming). Binds its own port; separate systemd unit; its own deployment artifact.
- **Coordinator stays router-only.** SPEC-002 v1.1.3's "coordinator is a router" charter is preserved. Coordinator's buyer port (currently bound `0.0.0.0:8443`) MUST be rebound to `127.0.0.1:8443` as part of this migration. All public `/v1/*` traffic goes through gateway.
- **Designed for 10K-Mac scale.** Specifically:
  - Stateless request handlers. No in-process rate-limit counters, no in-process session caches, no in-process quota state.
  - Data layer abstracted behind a Go interface (`AuthStore`, `UsageStore`, etc.). Concrete v1 implementation: SQLite at Pearl VPS. Migration targets (Cloudflare D1, PostgreSQL, Workers KV) MUST require zero changes outside the storage package.
  - Schema designed for global replication. API keys MUST be immutable once issued. Usage events MUST be append-only with monotonic timestamps. No row updates in the hot path.
  - Coordinator backend MUST be a configurable list, not a hardcoded URL. v1 has one entry (`http://127.0.0.1:8443`); future entries will be regional coordinators.
  - No long-lived TCP connections in gateway. Each buyer HTTP request is one-shot. SSE streams flow through but the gateway handler is request-scoped (no shared goroutines holding socket state across requests).
  - Sub-millisecond auth check. Bearer token validated by indexed single-key lookup in the store.

### 2.2 Public API surface

- Canonical buyer URL: `https://api.malibu.tech`.
- Internal coordinator URL: `https://coordinator.malibu.tech` stays in service for M4/M1 legacy direct-tunnel buyer paths and operator endpoints (`/admin/*`, `/poolz`, `/healthz`).
- Endpoints exposed at `api.malibu.tech`:
  - `GET /v1/models`
  - `GET /v1/openrouter/models` (unauthenticated schema-2.4 partner ingest document; not a replacement for `/v1/models`)
  - `POST /v1/chat/completions` (including SSE streaming via `stream: true`)
  - `POST /v1/messages` only when `features.anthropic_messages_enabled` is true
  - `GET /v1/usage`
  - `GET /v1/receipts/{request_id}` (authenticated metadata-only retrieval; owner API-key or operator)
  - `GET /v1/status`
  - `GET /v1/rate-card` and `GET /v1/rate-card.sig` (unauthenticated public recommendation feed; same bytes as coordinator)
    - **Staleness bound (v0.9.36, `SPEC-006-R008`).** The gateway MUST NOT serve a cached rate-card body or signature older than 300 s, MUST cache and refresh the body and its signature as one unit, and MUST forward the coordinator's `Cache-Control` header (`public, max-age=300`) unchanged. A coordinator price change is therefore visible through the gateway plus one direct client cache that honors `max-age` within 600 s. This is the gateway half of the SPEC-005 §13.2 propagation contract (SPEC-005-R013 I3), which SPEC-005 owns; further caches are unbounded, and the feed is informational — buyer billing never reads it.
    - **Merged routed view (v0.9.145, `SPEC-006-R008`).** `?include_routed=1` (or `=true`) returns the coordinator's unsigned merged card: signed rows plus `billing.routed_rate_card` rows (SPEC-005 §5.6.1). The gateway caches it for at most 60 s, separately from the signed pair and never with a signature; it sends `Accept: application/json` upstream, and shares one detached upstream fetch among concurrent misses (each waiter stops waiting when its own request ends); a failed fetch is shared and remembered for 5 s. `?include_routed` requests have their own per-IP public-stats bucket (60/min). Response headers (since v0.9.148): a body the coordinator marked routed answers `Cache-Control: public, max-age=60`, `Vary` naming `Accept-Encoding` and `Origin` (also for a request without `Origin`) and `X-Malibu-Rate-Card-Merged: routed`, because the full merged view is the same for every caller and shared caches and site rewrite proxies may hold it as long as the gateway does; a signed body served under the merged URL (fallback, or a coordinator that ignored `include_routed`) answers `private, max-age=60` with no marker. HEAD answers carry the same headers. `?model=` derives from the merged view: a signed row answers with the signed version and `private, max-age=60`, a routed-only row with `no-store` and the merged header. `?expand_aliases` is judged per document: `no-store` plus the merged header when the merged body is marked routed. On a merged fetch failure the gateway serves the signed body if the signed pair is fresh in its cache; on a cold cache the shared fetch first fetches the signed pair once. The signed body is never stored under the merged key. Swarm `max_total_usd_micro` seat pricing and discovery price ranking read this shared merged view (so a seat price is at most 60 s old, or up to 300 s on the signed fallback after a failed merged fetch, and buyer traffic cannot multiply coordinator reads); the OpenRouter listing stays signed-only. The two caches can disagree for up to 300 s. Every gateway colour must serve this view before a catalog release removes a signed row that a routed row keeps priced.
  - `GET /v1/media-rate-card` (unauthenticated buyer media prices for the media models this gateway routes; `SPEC-006-R032` item 9)
  - `GET /v1/stats/overview` (unauthenticated public SPEC-017 snapshot; same body as stats host)
  - `GET /v1/stats/models` (unauthenticated public rolling 24h per-model live telemetry on `api.malibu.tech`: `ttft_p50_ms`, `ttft_p95_ms`, `decode_tok_per_s_p50`, `uptime_24h_pct`, `cache_hit_rate_pct`, `sample_count_24h`, keyed strictly by canonical public model ID with minimum observation floors (`uptime >= 5`, `percentiles >= 10`) and `Cache-Control: public, max-age=30`; maintained in-memory per gateway instance so the rolling window resets on restart and warms cleanly behind the observation floors; zero prompts, account IDs, pool/private models, or upstream/provider identifiers; `stats.malibu.tech/v1/stats/models` remains the SPEC-017 coordinator routability projection)
  - `GET /v1/speed` (unauthenticated Unlimited Plan speed strip: rolling 24h `median_tok_s`, `p50_ttft_ms`, `p95_ttft_ms`, `window_hours`, `sample_count` for the plans catalog's covered model, from the `/v1/stats/models` aggregator; metrics omitted below 20 samples; 60s cache; v0.9.135)
  - `GET /v1/network-stats` (compatibility alias for `/v1/stats/overview`)
  - `POST /v1/feedback`
  - OAuth callbacks at `/auth/github/callback` (and `/auth/email/callback` if email magic link is implemented)
  - Signup/key-management UI in the console at `https://malibu.tech/console`
  - Public privacy and retention page at `/privacy`
- Endpoints NOT exposed at `api.malibu.tech` (kept internal):
  - `/admin/*`, `/poolz`, `/healthz`, `/ws/provider` -- all remain on coordinator port.
  - `GET /v1/stats/leaderboard` and other SPEC-017 partner / exact-$ projections.

### 2.3 Identity

- **GitHub OAuth is the primary identity method.** Web-app credentials, one-click flow, account created on first successful callback.
- **Email magic link is the secondary method** if it can be implemented cheaply on a free tier (Resend, SendGrid, Postmark; choose whichever has the lowest operator-onboarding cost). If no free tier is practical for v1, defer email magic link to v0.2 and ship GitHub OAuth only.
- One account per identity. Multiple API keys per account permitted (default: one active key on signup, regeneration/revocation available).
- Key shape: prefix `mp_`, followed by high-entropy random secret (specified in Section 6.4). Server stores only a hash (SHA-256 or HMAC). Full key shown once at issuance, never re-displayable.

### 2.4 Quotas

- **Default daily quota: 100,000 total tokens per account per day.** Adjustable in `gateway.yaml` without code change.
- **Wholesale partner accounts** listed in `auth.wholesale_account_ids` MUST NOT be bound by that 100,000/day cap. Reservations and settlement still run so usage is metered for SPEC-005 D1a. Public accounts are unchanged.
- **Unauthenticated demo quota: 1,000 total tokens per IP per day.** Demo traffic is allowed via specific endpoints (chat playground through front door) and a tiny `X-Demo-Token` header sourced from the Vercel demo's session cookie.
- **Per-account concurrency cap: 2 concurrent requests** at v1. Adjustable.
- **Per-IP signup issuance: 3 accounts per IP per day** (Sybil defense).
- **Per-request `max_tokens` cap: 32,768** at v1. Adjustable.

### 2.5 Provider transparency

- Buyers see: model identifiers, `provider_count`, `total_slots`, `max_context_tokens`, aggregated degraded state (except in default buyer/public `GET /v1/models` with `router_backend.enabled`, where un-upgraded offline zero-provider entries are omitted and active hybrid entries backed by a healthy routed model omit local-only capacity fields; see Change log v0.9.211).
- Buyers do NOT see: stable provider IDs (`m4-anon`, `augustass-macbook-air`, etc.), hostnames, IP addresses, geographic location of providers.
- Provider metadata in `/v1/models` MUST be aggregated. If 3 providers serve the same model, the buyer sees one entry with `provider_count: 3`, not three entries.

### 2.6 Status transparency

- `GET /v1/status` returns:
  - Coordinator health (up/degraded/down)
  - List of available models with current `provider_count`, `total_slots`, `slots_free`
  - Aggregate pool state: total providers, ready count, draining count, unavailable count
  - Network-wide degraded flag (true if `ready < some_threshold`)
- Status MUST NOT expose:
  - Individual provider hostnames or IDs
  - Provider RAM/CPU specs
  - Operator identity

### 2.7 Kill switches

Four operator-controlled flags, all stored in `gateway.yaml` (or runtime via a `/admin/kill-switch` endpoint requiring operator key):

- `kill_switch.demo_only` -- when true, unauthenticated demo traffic returns 503 immediately; authenticated API traffic continues.
- `kill_switch.all_public_api` -- when true, ALL public API requests return 503 with a friendly "beta paused" message. Used for capacity-burst Tier 3 and incident response.
- `kill_switch.instant_signup_off` -- closes `POST /v1/signup/instant` (SPEC-006-R031).
- `kill_switch.seller_marketplace_off` -- stops the seller API and seller routing (SPEC-056-R006).

All four flags MUST be togglable without restarting the gateway.

A third, runtime-only switch, the rollout buyer hold, is specified in SPEC-006-R027. It is never stored in `gateway.yaml`.

### 2.8 Capacity-burst protection

The operator has pre-committed:

- **Monthly cash absorption cap: $500/month.** Encoded in `gateway.yaml` as `capacity.monthly_budget_usd: 500`.
- **NO Tier-3 deprecation clause.** The spec does NOT contain a MUST-execute-shutdown branch. The operator chooses iteration over deprecation.
- **Replacement falsification mechanism: in-session user rating.** See Section 11.

Tiered escalation requirements:

- **Tier 1 (close signups)** fires when ANY of:
  - Pearl VPS sustained CPU >70% for 4 hours
  - Coordinator memory >80%
  - Bandwidth >70% of VPS quota
  - Any provider explicitly requests reduced load (signaled via `/admin/provider-feedback` endpoint or operator email)
  - Projected monthly cost reaches 80% of `capacity.monthly_budget_usd`
  Action: signup page returns "closed" status; existing users continue at current quotas.

- **Tier 2 (quota tighten)** fires when Tier 1 is active for 7+ days AND any signal still firing.
  Action: reduce all account daily quotas by 50% (via config); banner on front door indicates capacity tightening.

- **Tier 3 (hard pause)** fires when ANY of:
  - Monthly cost exceeds `capacity.monthly_budget_usd`
  - 2 or more providers drop within a 48-hour window
  - Operator self-reports reactive-ops time >70% of any week (via `/admin/operator-load` endpoint)
  Action: `kill_switch.all_public_api` set true; API returns 503 with beta-paused message; pool gets to rest.

- **Capacity expansion (optional positive branch)** is available at any tier: operator can raise budget cap, upgrade Pearl VPS, recruit more providers. Choosing this branch reverses the tier without requiring root cause resolution.

### 2.9 User feedback

- **Rating scale: 1-4** (1=bad, 2=average, 3=good, 4=excellent).
- **Capture mechanisms (both required for v1):**
  - **(B) API endpoint `POST /v1/feedback`** -- optional, per-session or per-request. Request body: `{ "rating": 1-4, "comment": "optional free text", "request_id": "optional reference to a prior completion" }`. Authenticated (bearer token required). Idempotent if `request_id` is provided.
  - **(C) Dashboard widget at `/v1/usage` (or the console)** -- persistent 1-4 rating widget, captures "how is your experience overall" not per-request.
- **Chat playground bonus capture (not normative but recommended):** the existing Vercel demo MAY prompt the user for a 1-4 rating after N exchanges. Implementation deferred to front-door work.
- **Aggregation:** ratings are stored as append-only events with timestamp, account_id (or anonymous for chat playground), rating, comment. Operator-readable aggregation endpoint at `/admin/feedback-summary`.
- **Iteration signal:** if the 7-day rolling distribution shifts toward 1-2 (bad/average) for any 2-week window, the operator MUST review root cause. The mechanical threshold is specified in Section 11.6. No MUST-pivot trigger (operator chose iteration), but the rating data is the primary feedback channel replacing the falsification framework's "deprecate" clause.

### 2.10 Donation link

Not in v1.

Do not include a donation button or "support us" link. The only payment UI is the SPEC-052 balance.

If users ask, operator can point them at a future SPEC-005 rewards discussion.

### 2.11 North-star metric

Time to first successful API call (visit -> key issuance -> first successful `/v1/chat/completions` 200 response).

The gateway MUST instrument this from the front door's "Get API key" click through the first non-error completion.

The metric MUST be reportable as a 7-day rolling distribution with median (p50) and p95.

### 2.12 Failure modes

- `404` -- model unknown (model not in any provider's served, declared `supported_models`, or recently-seen list — see § 17.2).
- `503` -- model known but no serving-capable provider available (a declared-but-cold model is *known*, so 503 here, not 404).
- `429 no_provider_available` -- model known with serving-capable providers that are all full (§7.8 capacity shed and status table).
- `502` -- selected provider failed mid-request.
- `504` -- provider exceeded timeout.
- `401` -- invalid or missing bearer token.
- `403` -- valid token but disabled/blocked.
- `429` -- quota exhausted, with `X-RateLimit-Reset` header.
- All error responses MUST use OpenAI-shaped error envelope:

```json
{"error":{"message":"...","type":"invalid_request_error","code":"..."}}
```

- All responses MUST include rate-limit headers when applicable:
  - `X-RateLimit-Limit`
  - `X-RateLimit-Remaining`
  - `X-RateLimit-Reset`

No unbounded queueing.

For non-pinned requests, the coordinator MAY wait in the bounded
pre-dispatch slot queue described in section 7.8. If no slot becomes
available before that deadline, return 503.

Streaming cancellation: when client disconnects mid-SSE, gateway MUST cancel the upstream request to coordinator within 500ms.

### 2.13 Provider-relationship hooks

- No compensation change in v1.
- Add provider contribution counters (per-provider: requests served, prompt tokens, completion tokens) if the data already exists in coordinator's request log. Expose at `/admin/provider-contributions` for operator visibility only.
- Do NOT expose provider earnings, individual revenue, or any payout fields. Those are SPEC-005 scope.

### 2.14 Front door

- Existing demo at `web-three-lime-59.vercel.app` becomes the front door.
- Updates required:
  - Repoint chat backend from `m4.malibu.tech` / `m1.malibu.tech` direct tunnels to `https://api.malibu.tech/v1/chat/completions` (via demo-only unauthenticated quota).
  - Add "Get API key" flow (GitHub OAuth, optionally email).
  - Add `/account` page showing usage, quota remaining, regenerate key, revoke key.
  - Add single-page docs section: curl examples, OpenAI Python and JavaScript SDK snippets, error code explanations, quota docs, "real Macs, sometimes asleep" caveats.
  - Add /status panel showing live pool state.
  - Add rating widget (capture mechanism C).
- The spec MUST define the front-door contract (what data it consumes from gateway, what URLs it calls). Front-door implementation is a separate work item; spec only defines the contract.

### 2.15 Documentation

Single-page docs inside the front door are required.

Required content:

- Get a key (OAuth flow walkthrough).
- List models (`GET /v1/models` curl + OpenAI SDK).
- Chat completion (`POST /v1/chat/completions` curl + OpenAI Python + OpenAI JavaScript).
- Streaming example.
- Usage check (`GET /v1/usage`).
- Error code explanations.
- Quota explanation and reset behavior.
- Network-state caveat.
- Feedback (`POST /v1/feedback`).

Do NOT adopt a docs platform.

---

## 3. Terms and definitions

### 3.1 Gateway

The gateway is the public Go service deployed from `gateway/`.

The gateway accepts buyer HTTP requests, authenticates or classifies them, enforces quotas and kill switches, forwards eligible inference requests to a coordinator backend, and shapes public responses.

### 3.2 Coordinator

The coordinator is the SPEC-002 router service in `coordinator/`.

The coordinator maintains the provider pool and routes inference to providers.

The coordinator is not the public account system.

### 3.3 Buyer

A buyer is any external user or integration calling the public gateway.

The term "buyer" does not imply payment in SPEC-006 v1.

### 3.4 Account

An account is a stable identity record created through GitHub OAuth or optional email magic link.

An account owns API keys, quota, usage events, and feedback events.

### 3.5 API key

An API key is a bearer secret with prefix `mp_`.

The gateway shows the full key once at issuance.

The storage layer stores only a hash or HMAC of the secret.

### 3.6 Demo traffic

Demo traffic is unauthenticated traffic initiated by the front door chat playground.

Demo traffic MUST include `X-Demo-Token`.

Demo traffic MUST be quota-limited by IP and demo token.

Demo traffic MUST NOT receive account privileges.

### 3.7 Quota

Quota is the maximum allowed token usage, request count, signup count, or concurrency count for a principal over a configured time window.

Quota enforcement state MUST be persisted outside the process.

### 3.8 Usage event

A usage event is an append-only record of a request's measured or estimated token usage, status, latency, account, key, model, and request ID.

Usage events MUST NOT be updated in the hot path.

### 3.9 Rating

A rating is a 1-4 user feedback score.

A rating may be per request, per session, or overall account experience.

### 3.10 Capacity-burst tier

A capacity-burst tier is a mechanically triggered operating posture that closes signups, tightens quota, or pauses public API traffic when capacity, cost, provider comfort, or operator load crosses configured thresholds.

### 3.11 Hot path

The hot path is the synchronous path required to accept or reject and forward a buyer request.

The hot path includes auth lookup, kill-switch check, quota check, concurrency reservation, request validation, coordinator forwarding, response relay, and append-only event writes.

---

## 4. Architecture

### 4.1 Service topology

The v1 deployment MUST contain:

- `coordinator` running the SPEC-002 router.
- `gateway` running the SPEC-006 public gateway.
- TLS termination for `api.malibu.tech` in front of the gateway.
- TLS termination for `coordinator.malibu.tech` in front of coordinator operator/provider paths.
- SQLite storage for gateway v1 state on Pearl VPS.
- Front-door Vercel demo calling the gateway.

The gateway MUST have its own systemd unit.

The gateway MUST have its own deployment artifact.

The gateway MUST bind its own local port.

The gateway MUST be restartable independently of the coordinator.

### 4.2 Public and private boundaries

`https://api.malibu.tech` MUST expose only:

- `GET /v1/models`
- `GET /v1/openrouter/models`
- `POST /v1/chat/completions`
- `POST /v1/messages` only when `features.anthropic_messages_enabled` is true
- `GET /v1/usage`
- `GET /v1/status`
- `GET /v1/rate-card`
- `GET /v1/rate-card.sig`
- `GET /v1/media-rate-card`
- `GET /v1/stats/overview`
- `GET /v1/stats/models`
- `GET /v1/speed`
- `GET /v1/network-stats` as an alias of `/v1/stats/overview`
- `POST /v1/feedback`
- `/auth/github/callback`
- `/auth/email/callback` if email magic link ships
- `/privacy`

`https://api.malibu.tech` MUST NOT expose:

- `/admin/*`
- `/poolz`
- `/v1/pool/check`
- `/healthz`
- `/readyz` (v0.9.156: for health gates inside the deployment only)
- `/ws/provider`
- `GET /v1/stats/leaderboard` and other SPEC-017 partner or exact-$ projections
- Coordinator debug paths.
- Provider identifiers.
- Provider hostnames.
- Provider endpoint URLs.
- Operator keys.
- Internal coordinator backend URLs.

`https://coordinator.malibu.tech` MAY remain in service for:

- M4/M1 legacy direct-tunnel buyer paths.
- Operator endpoints.
- Provider WebSocket endpoint.
- Coordinator health and pool operations.
- `GET /v1/pool/check` provider registration verification, owned by SPEC-002 v1.1.4 and used by SPEC-003 v0.7 installers.

### 4.3 Coordinator listener migration

As part of the SPEC-006 migration, the coordinator buyer listener currently bound on `0.0.0.0:8443` MUST be rebound to `127.0.0.1:8443`.

Public `/v1/*` traffic MUST flow through the gateway.

Direct public access to coordinator `/v1/*` MUST NOT be required for new buyers.

Legacy direct-tunnel buyers at `m4.malibu.tech` and `m1.malibu.tech` remain outside gateway interception.

### 4.4 Request flow: authenticated chat

Authenticated chat flow:

```text
Buyer
  -> TLS api.malibu.tech
  -> gateway auth middleware
  -> kill-switch check
  -> request validation
  -> quota check
  -> concurrency reservation
  -> coordinator backend selection
  -> coordinator POST /v1/chat/completions
  -> provider route through coordinator
  -> response relay through gateway
  -> append-only usage/audit events
```

The gateway MUST forward supported OpenAI chat completion fields without semantic rewriting except for configured gateway caps.

The gateway MUST NOT add buyer-visible provider identifiers to the response.

The gateway MUST remove or suppress coordinator route headers that disclose provider identity.

### 4.5 Request flow: demo chat

Demo chat flow:

```text
Browser front door
  -> demo session cookie
  -> X-Demo-Token header
  -> gateway demo classifier
  -> demo-only kill switch
  -> IP/demo-token quota check
  -> reduced request caps
  -> coordinator forwarding
  -> response relay
  -> append-only demo usage event
```

Demo traffic MUST be limited to chat playground use.

Demo traffic MUST NOT call `/v1/usage`.

Demo traffic MUST NOT create API keys.

Demo traffic MUST NOT bypass account signup issuance limits.

### 4.6 Stateless handlers

Gateway request handlers MUST be stateless.

The gateway MUST NOT keep authoritative quota, concurrency, billing, or
session state in-process.

The gateway MAY keep a best-effort process-local request-start token
bucket for abuse shedding before coordinator forwarding. That bucket is
scoped to one gateway instance; multi-replica deployments multiply the
effective aggregate request-start rate unless they add a shared
admission layer. The bucket
MUST be keyed by authenticated `account_id` or demo subject identity,
MUST NOT be used for billing or settlement, and MUST NOT be the only
guard for daily quota or in-flight concurrency. Daily quota and
concurrency remain storage-backed authoritative controls.

The gateway MUST NOT keep in-process quota state.

The gateway MUST NOT keep in-process account sessions as authoritative state.

The gateway MUST NOT require sticky load balancing.

The gateway MAY use short-lived local variables for one request.

The gateway MAY use process-local caches only for non-authoritative static config if cache invalidation is deterministic and documented.

### 4.7 Data layer abstraction

Gateway storage MUST be behind Go interfaces.

Required interface families:

- `AuthStore`
- `AccountStore`
- `KeyStore`
- `UsageStore`
- `QuotaStore`
- `FeedbackStore`
- `AuditStore`
- `ConfigStore` or reloadable config provider
- `CapacityStore`

SQLite MUST be the concrete v1 implementation.

Migration to Cloudflare D1, PostgreSQL, or Workers KV MUST require no changes outside the storage package and config wiring.

### 4.8 Append-only storage

Usage events MUST be append-only: a usage row is never updated, and is deleted only by the retention pruner once past the fixed floor in §14.3a.

Feedback events MUST be append-only.

Audit events MUST be append-only.

Capacity signal events MUST be append-only.

Append-only audit events in v0.2 are not required to be tamper-evident; hash-chain or Merkle-tree integrity SHOULD be considered for v0.3 if the attack surface grows.

API key issuance records MUST be immutable once created.

Revocation MUST be represented by a new revocation event or by a non-hot-path status table mutation that is explicitly outside usage event recording.

No hot-path request MUST depend on updating a usage row after insert.

### 4.9 Sub-millisecond auth

Bearer-token validation MUST be achievable in less than 1 ms p95 against the storage layer under v1 expected load.

The key lookup MUST be a single indexed lookup by key hash or key HMAC.

The lookup result MUST contain enough account/key status information to decide:

- key exists or not.
- key is active or revoked.
- account is active or blocked.
- account quota class.
- account concurrency class.

If the v1 SQLite implementation cannot prove p95 under 1 ms locally, the implementation MUST add an index or adjust schema before launch.

### 4.10 Coordinator backend list

Gateway config MUST define coordinator backends as a list.

The v1 list contains one entry:

```yaml
coordinators:
  - name: pearl-local
    base_url: http://127.0.0.1:8443
    weight: 1
    enabled: true
```

The gateway MUST NOT hardcode `http://127.0.0.1:8443`.

The gateway MUST be structured so future regional coordinators can be added through config.

### 4.11 No long-lived gateway TCP state

Each buyer HTTP request MUST be request-scoped.

The gateway MUST NOT hold shared goroutines that own socket state across unrelated buyer requests.

SSE streams MAY remain open for the lifetime of the buyer request.

When an SSE client disconnects, the gateway MUST cancel the upstream coordinator request within 500 ms.

### 4.12 OpenAI compatibility

Any OpenAI Python or JavaScript SDK call against:

```text
https://api.malibu.tech/v1/chat/completions
```

with a valid bearer key and supported model MUST succeed for supported request shapes.

Known v1 divergences MUST be documented in Section 5 and front-door docs.

Known v1 divergences include:

- No tool execution.
- Tool fields may be syntactically accepted but are not executed.
- Strict schema-enforced structured outputs are not guaranteed.
- Image-bearing Chat Completions are limited to the exact native profile and
  qualified capacity in §5.4.5. Other media and endpoints reject explicitly.
  Text-only structured content arrays retain their existing normalization.
- Provider availability can yield 503 immediately.
- Model lineup is live-pool dependent.
- Usage accounting may be gateway-estimated when provider token fields are absent.

---

## 5. Public HTTP API

### 5.1 Common requirements

All public API responses MUST set:

```text
Content-Type: application/json
```

except streaming responses, which MUST set:

```text
Content-Type: text/event-stream; charset=utf-8
Cache-Control: no-cache, no-transform
X-Accel-Buffering: no
```

All authenticated API requests MUST accept:

```text
Authorization: Bearer mp_...
```

All applicable quota responses MUST include:

```text
X-RateLimit-Limit
X-RateLimit-Remaining
X-RateLimit-Reset
```

When the request is authenticated, rate-limit headers describe the account daily token quota unless a more specific quota blocked the request.

When the request is demo traffic, rate-limit headers describe the demo daily token quota.

When request-start or concurrency admission blocks the request, the gateway MUST return `429`, SHOULD include `Retry-After`, and SHOULD include the OpenAI-compatible request-count headers:

```text
X-RateLimit-Limit-Requests
X-RateLimit-Remaining-Requests
X-RateLimit-Reset-Requests
```

The gateway MUST include:

```text
X-Request-ID
```

on all responses.

The gateway MUST generate a UUID v4 `X-Request-ID` per buyer-incoming request and use it as the `request_id` field in `usage_events` and `audit_events`. **Identity after #196 / SPEC-006 v0.9.1:** `request_id` alone is a correlation/join value, not a unique row identity. The physical primary key of `usage_events` is the composite `(account_id, request_id)`, and the gateway-to-coordinator reconciliation key is the composite `(account_id, external_request_id)` (where `external_request_id` is the inbound `X-Request-ID` carried verbatim across the gateway/coordinator boundary). The same `X-Request-ID` MAY legitimately appear in rows belonging to distinct accounts; reconciliation and uniqueness checks MUST be account-scoped.

The gateway MUST forward `X-Request-ID: <uuid>` to the coordinator on every forwarded buyer request. SPEC-002 v1.1.4 requires the coordinator to honor that ID in `request_log.external_request_id`; SPEC-002 v1.5.0 adds the composite-key requirement below.

The gateway MUST also forward `X-MacProvider-Account: <subject.AccountID>` on every forwarded buyer request — bearer-authenticated and demo subjects alike, both on the sticky and non-sticky routing paths. The coordinator persists this value into `request_log.account_id`. The composite `(account_id, external_request_id)` is the reconciliation key joining gateway `usage_events` to coordinator `request_log`; the gateway therefore MUST NOT gate `X-MacProvider-Account` on the sticky-routing conditional (pre-v0.9.1 gateways did, leaving the non-sticky hot path account-blind). See SPEC-002 v1.5.0 §7.2 for the coordinator-side contract; the gateway-side composite-PK addendum is recorded in SPEC-007 §6.4 once issue #212 / PR #221 merges (the two PRs are merge-order independent — this pointer describes relative state, not a strict ordering).

The gateway MUST pair `X-MacProvider-Account` with the upstream `Authorization: Bearer <UpstreamCoordinatorBearer>` header on every forward. The coordinator's `selectProviderExcluding` treats `X-MacProvider-Account` as an internal-routing header and `400`s buyer-port requests carrying it without the gateway-service-token bearer. The bearer is therefore hoisted out of the sticky conditional alongside the account header; sticky-specific state (`X-MacProvider-Internal-Conv`) remains sticky-gated.

The gateway MAY accept an inbound `X-Request-ID` only if it is a UUID v4 in 8-4-4-4-12 lowercase or uppercase hex format; otherwise it MUST generate its own.

`X-RateLimit-Remaining` MUST reflect post-decision remaining quota after admission, rejection, or reservation.

`X-RateLimit-Reset` MUST be a Unix timestamp for OpenAI SDK compatibility.

### 5.2 Error envelope

For OpenAI-compatible endpoints, all non-streaming errors MUST use this shape:

```json
{
  "error": {
    "message": "Human-readable message",
    "type": "invalid_request_error",
    "code": "machine_readable_code"
  }
}
```

The experimental Anthropic Messages facade (`POST /v1/messages`) is the
documented exception: its non-streaming errors MUST use an Anthropic-shaped
envelope with the same gateway `code` and `retryable` extension fields:

```json
{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "message": "Human-readable message",
    "code": "machine_readable_code",
    "retryable": false
  }
}
```

The `type` field MUST be one of:

- `invalid_request_error`
- `authentication_error`
- `permission_error`
- `rate_limit_exceeded`
- `api_error`
- `server_error`
- `service_unavailable`
- `upstream_error`

Streaming errors after headers are sent MUST be emitted as SSE data frames with an OpenAI-shaped error object, followed by `[DONE]`. The `/v1/messages` facade instead emits Anthropic SSE `event: error` frames with the Anthropic-shaped error object above, including `code` and `retryable`.

The gateway MUST install panic recovery middleware that converts unexpected panics into HTTP 500 responses in the endpoint's documented error envelope.

**Unreachable internal dependency (#419).** When the gateway cannot reach the coordinator, chat completions, responses, messages, the model lists, the public rate-card and stats feeds and `/v1/sticky` answer HTTP `503` with type `service_unavailable` (`overloaded_error` on `/v1/messages`), code `service_unavailable`, `retryable: true` and a `Retry-After` header. Endpoints with their own documented failure code (for example receipts, account and billing proxies, activity, EHBP key discovery and routed billing) keep that code and status. Gateway-written buyer error codes and messages MUST NOT name internal components; the internal reason `coordinator_unavailable` is kept in logs and demand telemetry. The operator-bearer `/admin/policy/reload` keeps its own code.

**Retryability (`retryable`).** Every coordinator- or gateway-ORIGINATED buyer error envelope (non-streaming JSON body and streaming SSE `error` frame alike, including the experimental Anthropic-shaped `/v1/messages` facade envelope) MUST carry a boolean `retryable` field alongside `code`. `retryable` is envelope metadata: for most codes it equals the code's fixed default classification below, but specific codes carry a documented per-response override — see "Overrides" below. A provider-originated error body forwarded verbatim is a documented exception to the MUST — see "Known carried items" (4).

**Retryable (`true`) — the same request may succeed later without changes, grouped by why:**

- Availability/timeout: `no_provider_available`, `provider_error`, `provider_timeout`, `provider_disconnected`, `provider_failed` (coordinator-generated); `service_unavailable`, `routed_backend_unavailable`, `unlimited_capacity_unavailable` (`503`, `Retry-After: 5`), `upstream_provider_error` (§13.4's error-action table already directs buyers to retry this), `invalid_provider_usage`, `invalid_provider_response` (gateway-generated provider response-shape defects); `request_body_timeout` (gateway-generated HTTP `408`, `Retry-After: 1`, `X-Should-Retry: true`, `Connection: close`: timed out reading the inbound request body before any provider work or billing occurred, never trusted from untrusted upstream hops or mid-stream SSE frames). `request_timeout` (v0.9.67, SPEC-006-R024) is permanent (`false`): the stream reached its ceiling while the provider was still producing, the identical request runs into the same limit, and an automatic retry re-bills the partial output.
- Temporal 429s that ship a machine-readable backoff signal — a `Retry-After` or `X-RateLimit-Reset*` header the buyer can act on: `provisional_quota_exceeded`, `rate_limited` (coordinator, and the gateway on routes with their own limits); `account_request_rate_exceeded`, `account_concurrency_exceeded`, `plan_slots_busy`, `demo_concurrency_exceeded` (gateway). `quota_exhausted` and `allowance_exhausted` are permanent (`false`) on both services (v0.9.79): the daily quota refills only at the next UTC day, so an automatic retry cannot succeed; `X-RateLimit-Reset` names that instant. SPEC-040's `wallet_session_exhausted` and its `/v1/responses` form `budget_reached` are also permanent; see SPEC-040 for when each is sent.
- Operator-controlled capacity pauses — the pause condition itself resolves with time, not with a different request: `public_api_paused`, `demo_paused`, `capacity_signup_closed`.
- Preflight/idempotency infrastructure availability: `preflight_rejected`, `idempotency_unavailable`.
- Route-snapshot durable-store availability: `route_snapshot_failed` — a pre-dispatch store write failure; a retry can succeed once storage recovers.
- Conversation-cache purge authority availability: `fleet_cache_purge_unavailable` — the coordinator could not durably read or write account-scoped purge state; a retry can succeed once storage recovers.
- Provider response-shape glitches where a re-attempt (possibly against a different provider) may not repeat the same defect: `malformed_tool_call_final_json`, `provider_stream_downgraded`, `malformed_json_response`, `json_schema_validation_failed`.

**Permanent (`false`) — retrying the identical request cannot succeed:** validation errors (e.g. `invalid_request`, `invalid_json`, `invalid_tools`), `model_not_found`, `context_exceeds_capacity` (including prompt-plus-explicit-`max_tokens`/`max_completion_tokens` reservation, #37 P0: when a request specifies `max_tokens` and/or `max_completion_tokens`, the coordinator reserves the larger explicit value capped by the authenticated gateway output limit alongside the prompt token estimate and requires `MaxContextTokens >= promptTokens + effectiveMaxTokens`, returning HTTP 413 `context_exceeds_capacity` when no candidate fits; omitting both reserves 0 output tokens), `unsupported_content_shape`, `unsupported_response_format` (HTTP 400 when a served model has no candidate supporting structured `response_format`), `unsupported_reasoning_effort` (HTTP 400 when a served model has no candidate supporting explicit non-`none` `reasoning_effort`), byte/schema-cap and stream-cap violations (e.g. `byte_cap_exceeded`, `request_body_too_large`, `stream_output_exceeded`, the `json_schema_*` cap/shape codes), Tier-2/config lookup failures (e.g. `autotune_feed_not_found`, and `media_rate_card_unavailable` from the coordinator; the buyer host reports the same code as retryable because its copy of the table comes back after a cold start or a coordinator outage), auth/admin/oauth-signup client errors, and `tool_calls_dropped` (v0.9.99, SPEC-018 §3.1.1: the model ran the turn and it is billed; the identical request may drop its calls the same way, so a retry re-bills without helping; its non-streaming 502 also carries `X-Should-Retry: false`). Any code not explicitly classified — on either service — defaults to `retryable: false`.

**Buyer engine selection (v0.9.34).** `invalid_engine_selection` and `engine_unavailable` (§5.4.2) are permanent (`false`) on both services: the same request cannot be served by the named engine later without a different route.

**Abuse-limit exception (security).** `feedback_rate_limited`, `oauth_state_rate_limited`, `demo_session_rate_limited`, and `signup_rate_limited` (gateway) are 429s from the same `rate_limit_exceeded` family as the temporal 429s above, but are classified `false` rather than true: none ships a `Retry-After`/reset header, and none sits behind the gateway's 30-RPS per-account request clamp the way `/v1/chat/completions` does. Marking them `true` would tell a conforming SDK to auto-retry a 429 against an endpoint with no other throttle — a DoS-amplification risk, not a convenience. (`signup_rate_limited` is a per-IP daily account-creation cap; retrying the identical signup within the 24h window cannot succeed, so it is permanent from the buyer's perspective until the window rolls off — it was reclassified from `true` to `false` alongside its three siblings.) A future header-bearing fix on these paths should flip them to `true` alongside adding the header, not before.

**Header agreement.** A response that ships a positive `Retry-After` or `X-RateLimit-Reset*` header MUST be `retryable: true` — the two signals MUST NOT disagree, since a buyer honoring either one must reach the same conclusion. The converse does not hold in general: `retryable: true` does not by itself obligate a header — the gateway attaches `Retry-After` only to its `503`/`504` retryable responses and the fixed-window codes (`setGatewayRetryAfter` / `gatewayRetryAfterByCode`), so a retryable `502` availability code (e.g. `provider_error`, `upstream_provider_error`) legitimately carries no backoff hint. But the absence of a header on a `rate_limit_exceeded`-family 429 is a signal in the OTHER direction: without a backoff window and without an account-level throttle, that family is classified `false` (see the abuse-limit exception above). Codes with a backoff window materially longer than the generic fast-availability default carry that fixed value instead: `provisional_quota_exceeded` is 3600s; the capacity-pause codes (`public_api_paused`, `demo_paused`, `capacity_signup_closed`) are 30s (vs. 1s for a fast transient blip) — these three DO ship `Retry-After: 30`, so they are not headerless.

**Maintaining this list.** A newly introduced transient/availability code MUST be added to the retryable set on every service that emits it — the coordinator and gateway are separate Go modules with no shared package, so each maintains its own mirrored classification table (`spec018RetryableByCode` / `gatewayRetryableByCode`). Both modules carry a completeness test asserting every code literal an error writer can emit has been explicitly triaged, so an unclassified code fails CI instead of silently shipping a false default — see "Known carried items" (5) for that guard's limits. Buyers SHOULD honor `retryable` when deciding whether to re-issue a failed request.

**Overrides.** SPEC-019's structured-output terminal error carries a provider-reported `retryable` value (`end.Retryable`) that overrides `malformed_json_response` / `json_schema_validation_failed`'s default for that specific response; BOTH the coordinator's non-streaming writer (`writeProviderStructuredOutputError`) and its streaming SSE writer (`writeSSEErrorWithRetryable`, at the synthesized-terminal-error site) honor it, so the two transports agree on the buyer-visible value for the same terminal outcome.

Carried items (mixed carried / resolved): (1) `response_byte_cap_exceeded` has a locked cross-spec disagreement — SPEC-019's error-code table documents it as retryable, while this table and SPEC-018 document it as `false` (SPEC-019 §11 Open questions / audit hooks already tracks this as a v0.1.5 LOCKED drift); this note does not assert a value for it. (2) RESOLVED (runbook item 20): the coordinator's streaming SSE terminal-error writer now honors the `end.Retryable` override the non-streaming writer does — the synthesized-SSE-error site passes `end.Retryable` through `writeSSEErrorWithRetryable`, so both transports agree. (3) A legacy cross-version response body that predates this field entirely (and so omits `retryable`) falls back to the receiving service's own code-based classification rather than a value read from that body; current-to-current traffic is unaffected, since every current writer on both services stamps the field. (4) A provider-originated error body forwarded verbatim (e.g. the coordinator's null-usage provider-error passthrough, `internal/buyer/server.go:2429`; the gateway's receipt-eligible provider-error passthrough, `gateway/internal/router/chat_proxy.go`'s `passThroughReceiptEligibleProviderError`) is not rewritten to inject `retryable` — the provider, not the coordinator or gateway, authored that envelope, and mutating a verbatim pass-through body would itself be a fidelity bug. Such a body may omit `retryable` entirely; this is a documented exception to the MUST above, not a violation of it. (5) The completeness tests (`TestCoordinatorErrorCodeCompleteness`, `TestGatewayErrorCodeCompleteness`) guard only the current hand-curated code inventory in each test file — they do not parse source at test time and so cannot catch a brand-new write site with a brand-new code by construction; a genuine future-proof guard (AST-based or a compile-time registration requirement) is a separate, unimplemented follow-up.

### 5.3 `GET /v1/models`

Each model entry MAY include an `aliases` string array containing finite,
explicit aliases already accepted by coordinator model equivalence for that
entry's `id`. Discovery MUST NOT introduce a new routing equivalence or infer
aliases from substrings. The gateway MUST validate alias identifiers and omit
aliases that collide with another listed model ID or are claimed by distinct
model entries. Pool-model views MUST NOT inherit public-model aliases. Clients
may continue using the canonical `id`; alias discovery is additive.

`GET /v1/models` returns public model availability.

(v0.9.73) Each model entry MUST carry `max_output_tokens`, the largest output budget the gateway grants for that entry's `id` (v0.9.84: a larger `max_tokens` is clamped to it) (§5.4: the `limits.model_max_output_tokens` entry, else `limits.max_tokens_per_request`; for a demo caller, never above the demo cap). When the entry carries `capabilities`, the same value MUST also appear as `capabilities.max_output_tokens`.

Authentication:

- SHOULD allow unauthenticated reads for docs and demo discovery.
- MUST NOT reveal sensitive provider information when unauthenticated.
- MAY include rate-limit headers only when a bearer token or demo token is present.

Request body:

- None.

Response status:

- `200` when gateway can reach a coordinator or serve a fresh enough public status snapshot.
- (v0.9.146) `200` with the last good public listing, marked `X-Malibu-Stale: 1` and `Age`, when the coordinator is down (transport error, timeout or 5xx) and that listing was fetched at most 10 minutes earlier for the current router-backend state and EHBP setting; a background refetch runs at most every 5 seconds meanwhile. An authenticated request without a pool selection, wallet session or demo token, and not for a wholesale account, gets the same listing. A coordinator 4xx, a malformed listing or unavailable Tier-2 metadata never gets it.
- `502` (`models_error`, `tier2_metadata_unavailable`) or `503` (`service_unavailable`) when the coordinator cannot supply a listing and no acceptable snapshot exists.

Response shape:

```json
{
  "object": "list",
  "tier1_disclosure": {
    "version": "v0.8",
    "plaintext_to_provider": true,
    "model_identity": "provider_reported",
    "hardware_attestation": "none",
    "tier2_milestone": "future",
    "model_verification_limit": "v0.4 settlement receipts verify the provider-reported request-start model hash against the route-time catalog snapshot. They do not detect a provider falsifying its own loaded-model hash measurement.",
    "verified_model_settlement": {
      "included_paid_entrypoints": ["POST /v1/chat/completions"],
      "excluded_paid_entrypoints": [
        "legacy direct provider tunnels and the coordinator buyer listener that bypass the gateway paid ledger, unless those paths are separately disabled or migrated behind the gateway paid ledger"
      ],
      "model_identity": "/v1/models distinguishes provider-reported model IDs from catalog-known hash status and settlement-enforced receipt matching. Settlement enforcement applies only to included paid entrypoints in enforce mode after a receipt matches the route-time catalog snapshot; excluded legacy/direct paths are described separately.",
      "model_identity_caveat": "Verified model settlement means the provider-reported request-start model hash matched the route-time catalog snapshot and settlement receipt. It does not provide hardware attestation, runtime binary attestation, private prompts, malicious-output prevention, or detection of a provider falsifying its own loaded-model hash measurement.",
      "settlement_integrity": {
        "schema_version": "buyer_settlement_integrity_disclosure_v1",
        "receipt_binding": "Settlement-integrity labels are receipt-bound for covered paid entrypoints while verified-model settlement is in enforce mode: a settlement-capable receipt must match the route-time catalog snapshot before buyer debit or provider settlement can finalize. In observe mode, this label is disclosure-only and does not change buyer debit or provider payout.",
        "compute_integrity": "Compute integrity is a sampled, overt distribution-drift gate with observe, warn-only, and enforce-mode logic; buyer-visible compute-integrity settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available.",
        "claim_limit": "Do not describe settlement-integrity labels as proof of honest computation, hardware integrity, binary integrity, private inference, or malicious-provider resistance."
      },
      "observe_mode": "Observe mode may record receipt and model-hash diagnostics, but it cannot claim verified model integrity and it does not change buyer debit or provider payout.",
      "enforce_mode": "Enforce mode may settle only covered paid entrypoints listed in this disclosure whose settlement-capable receipt reaches verified finality; mixed pools are not described as fully verified.",
      "pending_reservation": "Pending means quota or balance can remain reserved while receipt verification is incomplete. Non-verified terminal outcomes release or refund that reservation.",
      "outcomes": {
        "pending": "pending: receipt verification is still incomplete and the reservation is not final usage.",
        "verified": "verified: a settlement-capable receipt matched the route-time catalog snapshot and can finalize buyer debit and provider settlement.",
        "quarantined": "quarantined: not charged because model-integrity or receipt verification failed; this is not labeled as buyer fault.",
        "zero_settled": "zero_settled: not charged because no billable verified work was produced; this is not labeled as buyer fault."
      },
      "partial_charge": "Buyer cancel, gateway timeout, provider error, or upstream disconnect can create a partial charge only when a settlement-capable receipt binds the delivered output prefix and partial usage.",
      "streaming_failover": "Streaming failover is transparent only before response bytes are committed. After the first buyer-visible SSE event, a provider disconnect terminates the stream with provider_disconnected and the buyer may retry as a new request. That retry is a separate billable request with its own reservation and settlement; cross-request overlapping output is not deduplicated. Settlement remains limited to delivered, receipt-verified output prefixes and must not double-charge overlapping output if a future resume or failover protocol spans multiple provider attempts; verified here means receipt-bound under the provider-reported-hash caveat above.",
      "buyer_receipt_status": "Buyer receipt and status surfaces expose pending, verified, quarantined, and zero_settled labels without raw prompts or raw outputs."
    },
    "compute_integrity": {
      "schema_version": "buyer_compute_integrity_disclosure_v1",
      "current_status": "unavailable",
      "current_mode": "unavailable",
      "status_source": "live_telemetry_unavailable",
      "live_telemetry_available": false,
      "settlement_effect": "not_evaluated",
      "labels": {
        "unavailable": "no live sanitized telemetry currently backs buyer-visible per-model compute-integrity status",
        "observing": "live telemetry is sampled/overt observation only and does not affect settlement",
        "warn_only": "live telemetry reports warn readiness without blocking paid admission",
        "enforcing": "policy-backed live telemetry may affect covered verified-model settlement and admission gates",
        "quarantined": "live telemetry/adjudication marked compute drift or a related adverse state",
        "blocked": "covered paid admission is blocked for the affected compute-integrity scope",
        "stale_expired": "previous live telemetry is stale or expired and needs fresh evidence"
      },
      "disclosure": "Compute integrity is sampled/overt distribution-drift readiness telemetry against approved references. It is unavailable here until live sanitized telemetry backs the per-model status. It is not proof of honest computation, hardware integrity, runtime binary integrity, private inference, or malicious-provider resistance."
    },
    "sticky_affinity": {
      "enabled": false,
      "ttl_seconds": 0,
      "description": "Sticky affinity is disabled; related requests are not preferentially routed to the same provider."
    }
  },
  "data": [
    {
      "id": "mlx-community/Qwen2.5-7B-Instruct-4bit",
      "object": "model",
      "created": 1710000000,
      "owned_by": "malibu",
      "provider_count": 3,
      "total_slots": 5,
      "max_context_tokens": 8192,
      "compute_integrity": {
        "schema_version": "buyer_compute_integrity_status_v1",
        "status": "unavailable",
        "mode": "unavailable",
        "settlement_effect": "not_evaluated",
        "live_telemetry_available": false,
        "reason": "live_status_source_unavailable",
        "disclosure": "Compute integrity is an overt distribution-drift readiness signal against approved references. It is not cryptographic proof of honest computation, not hardware integrity, not runtime binary integrity, and not covert attestation. Per-model buyer status is unavailable until live sanitized telemetry is wired; this field is not derived from static specification text or package availability."
      },
      "degraded": false
    }
  ]
}
```

The gateway MUST aggregate providers by case-insensitive model identifier.

The gateway MUST preserve the canonical model ID spelling returned by the coordinator.

The `id` field returned by `/v1/models` reflects the model identifier as advertised by the serving provider binary. `/v1/models` may also expose catalog-known hash status and settlement-enforced receipt matching for covered enforce-mode traffic. Buyers SHOULD treat `id` as provider-reported and SHOULD NOT treat catalog or settlement fields as hardware attestation, runtime binary attestation, malicious-output prevention, private inference, or detection of a provider falsifying its own loaded-model hash measurement.

Each model entry MUST include `compute_integrity`. Until live sanitized compute-integrity telemetry backs the buyer models surface, implementations MUST return `status: "unavailable"`, `mode: "unavailable"`, `live_telemetry_available: false`, and `settlement_effect: "not_evaluated"`. Implementations MUST NOT derive observing, warn-only, enforcing, quarantined, blocked, stale, or expired buyer-visible status from static SPEC text, package availability, binary presence, or configured intent alone. When a future live source is wired, labels MUST preserve the distinction between sampled/overt observation, warn-only telemetry, enforcement that can affect covered verified-model settlement and admission gates, quarantined/blocked states, and stale/expired evidence.

(v0.9.144) Serving precision. An entry whose catalog model has a `[serving]` table MUST carry:

| Field | Type | Values |
| --- | --- | --- |
| `quantization` | string | `bf16`, `fp16`, `fp8`, `fp4`, `mxfp4`, `int8`, `int4`, `gguf`, `unknown`, or `mixed` when serving upstreams disagree |
| `quantizations` | string array, only when `quantization` is `mixed` | the distinct values, sorted; may include `unknown` |
| `precision_source` | string | `declared`, `published_weights`, or `unknown` |

An entry whose model has no `[serving]` table (Mac-pool models, media models, and routed models nobody has declared) MUST omit all three. The values MUST come only from the catalog `[serving]` table, the same source as `serving` in `catalog/dist/verified-models.json`; the gateway MUST drop these fields from coordinator entries. They are upstream-declared, not measured, and MUST NOT name a supplier, base checkpoint, endpoint or weights repository. Clients SHOULD treat an unrecognised value as `unknown`.

Gateways MUST allowlist public model-entry fields and MUST replace upstream per-model `compute_integrity` with the gateway-approved unavailable object until a trusted live status source exists. A coordinator or cached snapshot MUST NOT be able to inject provider identifiers, raw prompt/output material, false live-telemetry flags, enforcement labels, or prohibited proof/attestation/private-inference claims into buyer-visible model entries.

The gateway MUST tolerate `/` and `\/` escaped model IDs.

The gateway MUST NOT return individual provider rows.

The gateway MUST NOT forward or synthesize:

- `provider_id`
- `assigned_id`
- hostname
- IP address
- endpoint URL
- geographic location
- RAM GB
- CPU details
- operator identity

#### 5.3.1 Tier 1 disclosure surface: `/v1/models` extension

The `/v1/models` response MUST include a top-level field:

`tier1_disclosure.version` is the Tier 1 trust-posture marker, not a complete
disclosure schema version. Additive disclosure sub-objects with independent
compatibility requirements MUST carry their own schema/version fields.

```json
"tier1_disclosure": {
  "version": "v0.8",
  "plaintext_to_provider": true,
  "model_identity": "provider_reported",
  "hardware_attestation": "none",
  "tier2_milestone": "future",
  "model_verification_limit": "v0.4 settlement receipts verify the provider-reported request-start model hash against the route-time catalog snapshot. They do not detect a provider falsifying its own loaded-model hash measurement.",
  "verified_model_settlement": {
    "included_paid_entrypoints": ["POST /v1/chat/completions"],
    "excluded_paid_entrypoints": [
      "legacy direct provider tunnels and the coordinator buyer listener that bypass the gateway paid ledger, unless those paths are separately disabled or migrated behind the gateway paid ledger"
    ],
    "model_identity": "/v1/models distinguishes provider-reported model IDs from catalog-known hash status and settlement-enforced receipt matching. Settlement enforcement applies only to included paid entrypoints in enforce mode after a receipt matches the route-time catalog snapshot; excluded legacy/direct paths are described separately.",
    "model_identity_caveat": "Verified model settlement means the provider-reported request-start model hash matched the route-time catalog snapshot and settlement receipt. It does not provide hardware attestation, runtime binary attestation, private prompts, malicious-output prevention, or detection of a provider falsifying its own loaded-model hash measurement.",
    "settlement_integrity": {
      "schema_version": "buyer_settlement_integrity_disclosure_v1",
      "receipt_binding": "Settlement-integrity labels are receipt-bound for covered paid entrypoints while verified-model settlement is in enforce mode: a settlement-capable receipt must match the route-time catalog snapshot before buyer debit or provider settlement can finalize. In observe mode, this label is disclosure-only and does not change buyer debit or provider payout.",
      "compute_integrity": "Compute integrity is a sampled, overt distribution-drift gate with observe, warn-only, and enforce-mode logic; buyer-visible compute-integrity settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available.",
      "claim_limit": "Do not describe settlement-integrity labels as proof of honest computation, hardware integrity, binary integrity, private inference, or malicious-provider resistance."
    },
    "observe_mode": "Observe mode may record receipt and model-hash diagnostics, but it cannot claim verified model integrity and it does not change buyer debit or provider payout.",
    "enforce_mode": "Enforce mode may settle only covered paid entrypoints listed in this disclosure whose settlement-capable receipt reaches verified finality; mixed pools are not described as fully verified.",
    "pending_reservation": "Pending means quota or balance can remain reserved while receipt verification is incomplete. Non-verified terminal outcomes release or refund that reservation.",
    "outcomes": {
      "pending": "pending: receipt verification is still incomplete and the reservation is not final usage.",
      "verified": "verified: a settlement-capable receipt matched the route-time catalog snapshot and can finalize buyer debit and provider settlement.",
      "quarantined": "quarantined: not charged because model-integrity or receipt verification failed; this is not labeled as buyer fault.",
      "zero_settled": "zero_settled: not charged because no billable verified work was produced; this is not labeled as buyer fault."
    },
    "partial_charge": "Buyer cancel, gateway timeout, provider error, or upstream disconnect can create a partial charge only when a settlement-capable receipt binds the delivered output prefix and partial usage.",
    "streaming_failover": "Streaming failover is transparent only before response bytes are committed. After the first buyer-visible SSE event, a provider disconnect terminates the stream with provider_disconnected and the buyer may retry as a new request. That retry is a separate billable request with its own reservation and settlement; cross-request overlapping output is not deduplicated. Settlement remains limited to delivered, receipt-verified output prefixes and must not double-charge overlapping output if a future resume or failover protocol spans multiple provider attempts; verified here means receipt-bound under the provider-reported-hash caveat above.",
    "buyer_receipt_status": "Buyer receipt and status surfaces expose pending, verified, quarantined, and zero_settled labels without raw prompts or raw outputs."
  },
  "compute_integrity": {
    "schema_version": "buyer_compute_integrity_disclosure_v1",
    "current_status": "unavailable",
    "current_mode": "unavailable",
    "status_source": "live_telemetry_unavailable",
    "live_telemetry_available": false,
    "settlement_effect": "not_evaluated",
    "labels": {
      "unavailable": "no live sanitized telemetry currently backs buyer-visible per-model compute-integrity status",
      "observing": "live telemetry is sampled/overt observation only and does not affect settlement",
      "warn_only": "live telemetry reports warn readiness without blocking paid admission",
      "enforcing": "policy-backed live telemetry may affect covered verified-model settlement and admission gates",
      "quarantined": "live telemetry/adjudication marked compute drift or a related adverse state",
      "blocked": "covered paid admission is blocked for the affected compute-integrity scope",
      "stale_expired": "previous live telemetry is stale or expired and needs fresh evidence"
    },
    "disclosure": "Compute integrity is sampled/overt distribution-drift readiness telemetry against approved references. It is unavailable here until live sanitized telemetry backs the per-model status. It is not proof of honest computation, hardware integrity, runtime binary integrity, private inference, or malicious-provider resistance."
  },
  "sticky_affinity": {
    "enabled": false,
    "ttl_seconds": 0,
    "description": "Sticky affinity is disabled; related requests are not preferentially routed to the same provider."
  },
  "prefix_cache": {
    "enabled": true,
    "description": "Authenticated non-demo chat completions may let the serving Mac reuse an encrypted provider-local KV cache under an opaque HMAC conversation identifier. Reuse remains bounded by the conversation-cache TTL (12 hours by default); encrypted files are cleanup-bounded by the configured retention (12 hours by default) and cleanup does not extend reuse. Older provider versions may use up to 3 days for both. The identifier does not pin routing or reveal your account id to the provider. DELETE /v1/sticky durably revokes registered cache scopes; its response remains pending while a disconnected provider or coordinator restart delays provider acknowledgement. GET /v1/sticky reports whether acknowledgements remain pending without starting another revocation."
  }
}
```

Buyers consuming this field SHOULD display its content in human-readable form before sending sensitive prompts.

Gateway implementations MUST set this field automatically.

Operator override is forbidden; there MUST be no config opt-out.

The `compute_integrity` sub-object MUST be present in `tier1_disclosure`. Its label glossary MUST distinguish `unavailable`, `observing`, `warn_only`, `enforcing`, `quarantined`, `blocked`, and `stale_expired` states. Until a live sanitized telemetry source backs per-model buyer status, `current_status` and `current_mode` MUST be `unavailable`, `status_source` MUST be `live_telemetry_unavailable`, `live_telemetry_available` MUST be `false`, and `settlement_effect` MUST be `not_evaluated`. The disclosure MUST describe compute integrity as sampled/overt distribution-drift readiness telemetry and MUST NOT claim proof of honest computation, hardware integrity, runtime binary integrity, private inference, or malicious-provider resistance.

Gateway-owned disclosure and per-model status values are authoritative for this unavailable phase. The gateway MUST overwrite hostile, stale, or same-named upstream fields rather than forwarding them verbatim.

The `sticky_affinity` sub-object MUST be present. When `routing.sticky_enabled: false`, implementations MUST return `enabled: false`, `ttl_seconds: 0`, and a description that states no sticky routing is active. When `routing.sticky_enabled: true`, implementations MUST return `enabled: true`, `ttl_seconds` equal to the coordinator's effective SPEC-004 v0.2 `routing.sticky_ttl_s`, and this plain-language privacy tradeoff in substantively equivalent form: "Related requests with the same conversation tag are preferentially routed to one provider for up to this many seconds, so that provider can observe and correlate more of your traffic than under default routing."

The `prefix_cache` sub-object MUST be present. Implementations MUST return `enabled: true` and a description in substantively equivalent form to §1.6 property 12: authenticated non-demo chat forwards an opaque HMAC conversation identifier to the serving Mac for KV reuse; this does not pin routing; the provider cannot recover `account_id`; `DELETE /v1/sticky` does not clear that Mac-local cache.

**(v0.9.28 — SPEC-024 FR-CI10a item (i) closed for auto-prefix traffic.)** The
shipped `prefix_cache` disclosure states that the provider **receives** the
derived opaque identifier and **retains** it under the provider TTL that
`DELETE /v1/sticky` does not clear. **Residual (ii):** when sticky affinity is
later enabled, a sticky-path `conv:` key MAY still reach more than one provider
over a conversation's life (cross-provider linkability). That residual remains
tracked; it is not opened by auto-prefix keys, which travel
`X-MacProvider-Internal-Conv-Cache` and do not pin routing.

**(v0.9.207 — `free_access` rotation metadata on listed `-free` models.)** For each active configured `-free` model returned by `GET /v1/models` (non-demo callers only), the gateway MUST include a `free_access` object carrying `min_tier`, `requires`, `paid_alternative`, and `expires_at`. `expires_at` MUST always be present: an RFC 3339 UTC timestamp string (second precision) when a rotation end is configured in `router_backend.free_access.models[].expires_at`, or explicit JSON `null` when unset (open-ended), so clients can distinguish open-ended entries from legacy responses where the key is absent. `starts_at` is optional: when configured it MUST be emitted as an RFC 3339 UTC timestamp string (second precision), and when unset it MUST be omitted. Both timestamps are advisory metadata only; listing, routing, admission, and refusals are unchanged before `starts_at` or after `expires_at`, supporting a 24-hour overlap window when rotating `-free` IDs.

### 5.3.2 `GET /v1/openrouter/models`

`GET /v1/openrouter/models` is the OpenRouter ingest document. It is **additive**. Public `GET /v1/models` MUST remain the sanitized OpenAI list with `tier1_disclosure` / `compute_integrity`.

Authentication: unauthenticated. Subject to `kill_switch.all_public_api` like other public APIs. `/v1/status` stays carved out; this path is not.

Response status:

- `200` when the gateway can project from live pool state plus complete, positive coordinator rate-card rows for every paid row it will publish.
- `502` / `503` when coordinator pool or rate-card inputs are unavailable. The document MUST NOT invent `is_ready: true`.

Document shape (schema 2.4):

```json
{
  "data": [
    {
      "schema_version": "2.4",
      "id": "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2",
      "name": "GLM 5.3 Flash Uncensored (4-bit)",
      "created": 1794182400,
      "quantization": "int4",
      "hugging_face_id": "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2",
      "input_modalities": [
        {
          "type": "text",
          "supported_inputs": {
            "max_context_length": { "value": 50000, "unit": "token" }
          },
          "pricing": [
            { "type": "prompt", "unit": "token", "cost_usd": "0.0000000135" }
          ],
          "capacity": [
            { "type": "prompt", "unit": "token", "per": "minute", "value": 600 }
          ]
        }
      ],
      "output_modalities": [
        {
          "type": "text",
          "max_length": { "value": 32768, "unit": "token" },
          "streaming": true,
          "supported_parameters": {
            "max_tokens": { "type": "integer", "min": 1, "max": 32768, "unit": "token" },
            "temperature": { "type": "range", "min": 0, "max": 2 },
            "top_p": { "type": "range", "min": 0, "max": 1 },
            "stop": { "type": "array", "max_items": 4 },
            "stream": { "type": "boolean" },
            "tools": { "type": "boolean" },
            "tool_choice": { "type": "enum", "values": ["auto"] },
            "response_format": {
              "type": "object",
              "properties": {
                "type": { "type": "enum", "values": ["text", "json_object", "json_schema"] },
                "json_schema": { "type": "unknown" }
              }
            },
            "structured_outputs": { "type": "boolean" }
          },
          "pricing": [
            { "type": "completion", "unit": "token", "cost_usd": "0.000000027" }
          ],
          "capacity": [
            { "type": "completion", "unit": "token", "per": "minute", "value": 600 }
          ]
        }
      ],
      "capacity": [
        { "type": "request", "unit": "request", "per": "minute", "value": 1 },
        { "type": "concurrency", "unit": "request", "value": 1 }
      ],
      "deployment_region": "global-volunteer-fleet",
      "compliance": { "zdr": false },
      "is_ready": true,
      "is_free": false,
      "openrouter": { "slug": "z-ai/glm-5.3-flash-uncensored" }
    }
  ]
}
```

Normative rules:

- (v0.9.88) The document always publishes the gateway's fixed listing set (`Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2` and `aug11/Inkling-2-Mini-oQ4e-mtp-uncensored`, paid, no free alias). It also publishes every other model with a servable context that the coordinator lists on `/v1/models` and that resolves, by the coordinator's model equivalence, to its own positive rate-card row. Each exact id keeps its own row, so no provider can displace another's; a letter-case variant of a fixed row is not listed. A model without one MUST NOT be listed, and MUST NOT be priced at the `default` row. A model nobody serves leaves the document.
- A listing that declares a free alias emits dual rows when that pool id has enough ready-slot capacity to split without double-counting: paid id equals the pool `ModelID`; free id is that string plus `-free` with `is_free: true` and `$0` cost, and MUST be a declared SPEC-005 D1a free SKU. OpenRouter's catalog `:free` suffix is **their** display form, not the wire id.
- `supported_parameters` MUST declare `tools` and `tool_choice` only for a row whose modelID matches a SPEC-018 §3.1 tool-grammar family (v0.9.88; includes `qwen3` and `glm-5`). It MUST declare `response_format` and `structured_outputs` exactly when the coordinator's capability object for the row carries `response_format: true` (v0.9.85). The descriptor shapes are those in the example above; the `tool_choice.values` strings are `auto` plus `none` and/or `required` only when the eligible live capability projection in §5.6 supports them for that model. `named` MUST NOT be added to this string enum: named selection uses the function object defined by SPEC-018 §3.11. Rows outside the SPEC-018 family MUST omit `tools` and `tool_choice`.
- `is_ready` MUST be true only when that pool id currently has at least one free slot on a provider in `ready` state. It MUST be false for a model the coordinator does not list on `/v1/models` (v0.9.88).
- `supported_inputs.max_context_length` (v0.9.54) MUST be the largest `max_context_tokens` granted by a serving provider of that pool id: one in `ready` or `busy` state that the coordinator reports `serving_eligible` on `/poolz` (routing-eligible apart from free slots, SPEC-002 v1.6.17), so a provider that is full still counts. Unavailable and draining providers, providers failing any other routing gate, catalog maxima and RAM-tier defaults of providers not serving MUST NOT raise it. Against a coordinator without `serving_eligible` the gateway uses `routing_eligible`. With no serving provider the row keeps the 8192 placeholder and `is_ready: false`.
- Modality-owned `pricing[].cost_usd` MUST be decimal per-token strings from the live rate card (`credits_per_mtok × usd_per_million_credits / 1e12`). For the fixed set, missing paid catalog keys, non-positive paid rates, and non-positive/non-finite USD conversion inputs MUST fail the document projection instead of emitting a paid `$0` row. Free rows MUST be `"0"`.
- A row with ready slots MUST declare root capacity: conservative request/minute and concurrency limits from live ready slots, and text modalities MUST declare prompt/completion token-per-minute capacity using a conservative generated-token filing cap rather than the maximum output length. Until the gateway carries coordinator per-provider throughput estimates into this projection, that filing cap is 10 generated tokens/second per ready slot. If multiple rows route to the same backing pool, their advertised per-row capacity MUST be split so the rows do not imply independent full-pool capacity.
- `deployment_region` MUST be an honest volunteer-fleet descriptor. `datacenters` MUST be omitted unless the gateway has operator-verified country/region provenance for the live fleet. Neither field may invent a cloud datacenter region such as `us-east-1` or an unsupported country claim.
- `compliance.zdr` MUST be `false`. Prompts are plaintext on provider Macs.
- `openrouter.slug` MUST name the OpenRouter catalog slug for the row, not echo a Malibu pool id. A row outside the fixed set omits `openrouter` and `quantization`.
- The document MUST include one paid row for every listing in the set whose catalog key has a complete positive coordinator rate-card row; a missing or non-positive row fails the projection. Warm-provider count is not a listing gate. Rows with no current ready providers remain listed with `is_ready: false` and MUST omit `capacity` (v0.9.88): schema 2.4 rejects a zero value. The document MUST NOT invent `is_ready: true`.
- The document MUST NOT include legacy fields (`architecture`, `context_length`, root `cost_usd`, flat `supported_sampling_parameters`, `supported_features`, or `capacity_tpm`) and MUST NOT include `compute_integrity`, `tier1_disclosure`, provider ids, hostnames, or IPs.
- Gateway sanitizer for `/v1/models` MUST NOT run on this path.

### 5.4 `POST /v1/chat/completions`

For SSE Chat Completions, every content, reasoning and tool-call delta for a
choice MUST precede that choice's `finish_reason` chunk. A choice that emitted
tool calls MUST finish with `finish_reason: "tool_calls"`. The gateway MUST
hold terminal choices until upstream completion so late deltas can be emitted
before the finish chunk without buffering the complete answer. If a malformed
stream cannot be reordered safely within its bounds, the gateway MUST emit an
explicit stream error; it MUST NOT silently discard the delta or claim success.
Usage-only chunks may follow a finish chunk, before `[DONE]`.

For `/v1/responses`, output deltas MUST precede the corresponding
`response.output_item.done`; `response.completed` MUST follow all output items
and be the final successful event. Data received after the upstream terminal
marker MUST NOT generate additional successful output events.

`POST /v1/chat/completions` is the primary OpenAI-compatible inference endpoint.

Authentication:

- Bearer token required for normal API traffic.
- Demo traffic MAY omit bearer token only when it includes a valid `X-Demo-Token` from the front door and passes demo quota checks.

Required request fields:

- `model`
- `messages`

Supported request fields:

- `model`
- `messages`
- `max_tokens`
- `temperature`
- `top_p`
- `top_k` (native Chat Completions sampling extension below)
- `repetition_penalty` (native Chat Completions sampling extension below)
- `n`
- `stream`
- `stream_options`
- `stop`
- `presence_penalty`
- `frequency_penalty`
- `seed`
- `user`
- `response_format`
- `logprobs`
- `tools` (SPEC-018)
- `tool_choice` (selection-preserving behavior below)

For native MLX Chat Completions, `top_k` MUST be an integer in
`0...2147483647`; omission, null and zero disable its filter. K greater than
or equal to the loaded vocabulary size leaves all vocabulary entries eligible.
`repetition_penalty` MUST be a positive finite JSON number representable as a
positive finite Float; omission, null and one leave logits unchanged. Booleans,
strings, fractional K, negative K and nonpositive/nonfinite penalties MUST be
rejected with the ordinary invalid-request envelope, not silently ignored.
These fields do not expand Messages/Anthropic endpoint support.

The serial sampler MUST apply the sign-aware repetition factor to raw logits
for tokens in the last20 entries of the complete prepared prompt plus sampled
tokens: multiply negative logits by the factor and divide nonnegative logits
by it. History MUST be request-local and identical on cold and prefix-reused
requests, including locally chunked and recurrent-prefilled requests. Repeated
token occurrences MUST NOT compound the penalty within one sampling step.
If applying the factor to a finite logit overflows its output dtype, saturate
that result to the same-sign finite dtype bound; do not introduce infinity or
NaN into log-softmax. Existing nonfinite mask entries remain unchanged.
After log-softmax, apply top-p, then top-k, then temperature sampling, matching
the pinned native sampler. The20-token history is this provider's explicit
contract, not a claim that Qwen's model card prescribes that window.

A route unable to represent an active control MUST use its existing supported
serial fallback or reject explicitly; it MUST NOT drop that control to batch
or speculate. Exact-model client defaults are setup policy (SPEC-025), not
hidden generation defaults. Requests omitting these fields keep their current
behavior. This amendment extends the existing authenticated chat entrypoint
contract (SPEC-006-R001); it does not claim model tool-use qualification.

**SPEC-006-R021 — Selection-preserving dispatch and capability projection.**
The gateway and coordinator MUST preserve the selected mode after translating
its endpoint-specific representation. `required` and a named function MUST
NOT be rewritten to `auto`, nor retried on an incompatible provider or runtime.
Chat Completions uses the SPEC-018 §3.11 shapes; Responses function selection
is translated to that same named function object. Messages maps
`tool_choice.type:"auto"` to `auto`, `"none"` to `none`, `"any"` to
`required`, and `{"type":"tool","name":"NAME"}` to the named function.
The existing Messages feature flag is unchanged. Cleartext requests across
all three endpoints use the same routing and provider guarantees, including
when `stream:true`. Relay-blind/encrypted envelopes do not negotiate these
explicit modes; SPEC-018 §3.11 excludes them from the capability claim, and
the coordinator cannot infer hidden selections in legacy ciphertext.

SPEC-018-R006 owns the support matrix, strict tool-schema subset, complete
output validation, serial/parallel cardinality and full generated-output
holdback, including the explicit 1–16,384-token completion budget and finite
`2^53 - 1` numeric-magnitude domain for required/named modes. The coordinator
MUST enforce the same request bounds before dispatch and dispatch non-auto
requests only to a provider
whose capability matches the resolved model identity, runtime and mode.
A capability for another model, a family match, a legacy provider without a
claim, or an external runtime's OpenAI-compatible API MUST NOT establish
support. The provider MUST recheck against its actual loaded model/runtime
before inference. Unsupported requests fail explicitly before generation
with HTTP 400
`unsupported_tool_choice`. Malformed selection syntax or an unavailable named
function at the coordinator boundary is HTTP 400 `invalid_tool_choice`;
unsupported/malformed guaranteed parameter schemas are HTTP 400
`unsupported_tool_schema`. The provider-local boundary uses
`unsupported_tool_choice` for unavailable names and unsupported selection
syntax. Invalid generated output is a distinct
`tool_selection_validation_failed` failure, never a successful prose fallback or repaired call. Provider-local
native serving applies the same provider checks; external loopback adapters
reject non-auto selections until an enforcement implementation exists.

Buyer status and OpenRouter capability fields are discovery hints; routing
rechecks support for every request. They MUST NOT promise a successful model
generation, released-provider acceptance or live qualification. Missing claims
preserve legacy `auto` behavior, without adding any non-auto guarantee.

`n` is accepted for OpenAI SDK compatibility and MUST be 1 in v1. Values greater than 1 MUST be rejected with HTTP 400, `type: "invalid_request_error"`, and `code: "n_must_be_1"`.

`presence_penalty` and `frequency_penalty` are accepted for OpenAI SDK compatibility only when omitted or set to `0.0`. Valid non-zero values within the legacy `-2.0` to `2.0` range MUST be rejected for plaintext requests before provider dispatch with HTTP 400, `type: "invalid_request_error"`, `code: "unsupported_sampling_penalty"`, and `param` set to the rejected field name. Relay-blind encrypted envelopes cannot be inspected by the coordinator before dispatch; providers MUST reject the same non-zero plaintext after decryption but before generation or billing, and coordinators MUST surface that validation evidence as non-retryable HTTP 400 with `code: "unsupported_sampling_penalty"`. Malformed or out-of-range values remain `invalid_request`. This avoids charging buyers for a sampling control the native MLX provider runtime does not apply in all serving paths.

`logit_bias`, `top_logprobs` and `min_p` are applied only by some provider runtimes. A value is neutral when absent, `null`, zero (`top_logprobs`, `min_p`) or an empty object (`logit_bias`). `logit_bias` MUST be an object of numbers, `top_logprobs` an integer from 0 to 20 and `min_p` a number from 0 to 1; anything else is `invalid_request` with `param` set. For a plaintext request with a non-neutral value, the coordinator MUST route only to a provider whose live `probed_capabilities` report for the requested model includes that field name (a provider that has never reported capabilities is treated as supporting `logit_bias` and `min_p`, but never `top_logprobs`, which needs logprobs relayed back), and MUST return HTTP 400, `type: "invalid_request_error"`, `code: "unsupported_sampling_parameter"`, `param` set to the field, when a provider serves the model but none qualifies. A provider MUST NOT report a control its runtime does not apply, and MUST reject a non-neutral value before generation or billing on every dispatch path, including after relay-blind decryption; coordinators MUST surface that validation evidence as non-retryable HTTP 400 with `code: "unsupported_sampling_parameter"`. Native MLX providers apply none of the three.

`stream_options` MUST be accepted and forwarded to the provider. When `stream_options.include_usage = true`, the final SSE chunk MUST include a `usage` field so OpenAI SDK streaming token accounting works. `stream_options.include_usage = false` MUST be tolerated and MAY be ignored if the provider always emits usage.

Completion `usage` MUST include OpenAI `prompt_tokens_details.cached_tokens` (observed provider prefix reuse, including auto-prefix ConversationCache hits) and the billing-aligned flat `cached_prompt_tokens` field per SPEC-024 §8. For a valid first-attempt sticky hit or authenticated auto-prefix ConversationCache hit, both fields carry the accepted reused-token count. A valid observed count MAY still differ from the flat field only when SPEC-024 billing eligibility rejects it (for example a retry or unmarked non-hit report, which surfaces zero rather than an untrusted discount).

Wholesale partner accounts MUST always receive a final stream `usage` chunk even when `stream_options.include_usage` is omitted. If the provider stream omitted usage, the gateway MUST inject a gateway-estimated usage chunk before `[DONE]`. Public accounts are unchanged.

Wholesale partner streams MUST also receive gateway-only SSE comment keepalives (`: keepalive`) on an idle interval. SPEC-001 FR-5 provider-binary keepalives are unchanged. (v0.9.68) Every other streaming buyer receives them too, starting one interval after the stream opens (SPEC-006-R026). A SPEC-049 privacy-class stream, wholesale or not, receives bare empty lines instead (SPEC-006-R026, v0.9.187).

The free SKU wire id `mlx-community/Llama-3.2-3B-Instruct-4bit-free` MUST route to the same pool as `mlx-community/Llama-3.2-3B-Instruct-4bit`. Coordinator `NormalizeModelKey` MUST strip a trailing `-free` before other quantization suffixes. `request_log.model` MUST retain the original buyer string so SPEC-005 D1a can split $0 vs paid.

`user` is accepted as opaque diagnostics, stored in usage events, and MUST NOT be exposed in buyer-visible responses.

`logprobs` is accepted syntactically and forwarded to the provider as part of the request body. SPEC-001 v1.2.2 § 6.4 specifies unknown-field tolerance, so the provider MAY ignore unknown OpenAI-compatible fields including `logprobs`. Behavior is model-dependent; the gateway MUST NOT enforce `logprobs`-specific semantics. The coordinator MUST route `logprobs: true` only to a provider whose live `probed_capabilities` report for the requested model includes `logprobs` (a provider that has never reported capabilities is treated as supporting it), and MUST return HTTP 400 `unsupported_probed_capability` when a provider serves the model but none qualifies. A provider MUST NOT report `logprobs` unless its runtime returns them.

Inbound tool-call identifiers that OpenAI-compatible clients actually send (short `call_*` IDs, namespaced IDs such as `ns.bash:0`, Anthropic `toolu_*` IDs, hyphenated UUIDs) do not match SPEC-018 AC-31. Before forwarding to the coordinator, the gateway MUST rewrite those non-empty IDs to a deterministic `call_[a-f0-9]{32}` form so assistant `tool_calls[].id` and matching `role:"tool".tool_call_id` stay paired. IDs that already match `^call_[A-Za-z0-9]{16,64}$` MUST be forwarded unchanged. Empty or missing IDs remain coordinator-rejected as `invalid_tool_call_id`. Coordinator and provider validation stay SPEC-018-strict on the rewritten body.

For `system` and `user` messages, `content` MAY be a non-empty JSON string
or a text-only structured content array such as
`[{"type":"text","text":"hello"}]`. The buyer boundary MUST normalize
text-only arrays into a single string before provider dispatch. Image-bearing
Chat Completions follow §5.4.5; every other non-text content shape MUST be
rejected explicitly before inference. Text-only validation MUST NOT be relaxed
for unsupported models, roles or endpoints.

Gateway request caps:

- `max_tokens` MUST be capped at `limits.max_tokens_per_request`, default 32768. The cap bounds generated output tokens only (prompt plus output stays bounded by the provider context window); reasoning models spend part of the budget before the visible answer, so 4096 truncated real work.
- (v0.9.73) A model with a `limits.model_max_output_tokens` entry MUST be capped at that value instead, on Chat Completions `max_tokens`, Responses `max_output_tokens` and `/v1/messages` `max_tokens` alike. Entry keys MUST match request model ids by the coordinator's model equivalence (`NormalizeModelKey`), so the catalog id, its OpenRouter slug and its served artifact id resolve to one entry; values MUST be 1..262144, and two keys naming one model MUST fail config validation. A model without an entry MUST keep `limits.max_tokens_per_request`. When `max_tokens` is omitted the resolved budget (reservation, forwarded `X-MacProvider-Internal-Max-Output-Tokens`, stream ceiling) MUST stay `limits.max_tokens_per_request`, or the model limit when lower. (v0.9.191) This omitted default applies to coordinator-served models; a plaintext routed request (`SPEC-006-R030`) that omits its output limit on a model with a configured `max_output_tokens` instead resolves to `min(router_backend.default_omitted_max_output_tokens, that model's ceiling)`, used as both its upstream cap and its hold bound. The quota reservation and the #760 stream ceiling MUST be derived from the accepted `max_tokens`, so a larger accepted value reserves and allows proportionally more, up to `timeouts.stream_ceiling_max_seconds`.
- Demo `max_tokens` SHOULD be further capped by `demo.max_tokens_per_request`, default 512.
- (v0.9.84) On a plaintext request, a `max_tokens` (Responses `max_output_tokens`) above the cap that applies to the request MUST be clamped to that cap, not refused. Relay-blind envelopes keep refusing a value above the cap. The clamped value is the accepted `max_tokens` for the reservation, the forwarded `X-MacProvider-Internal-Max-Output-Tokens`, the #760 stream ceiling and the usage bounds; the request body is forwarded unchanged. A negative value MUST receive `400` `max_tokens_exceeded`.
- (v0.9.96) For a model with a `limits.model_shared_concurrency` entry, accounts outside `exempt_account_ids` MUST together hold at most `max_in_flight` requests in flight, on every inference route (hosted swarm seats, demo and relay-blind requests included). Listed accounts are not counted. Keys match as for `limits.model_max_output_tokens`. A request over the limit waits up to 10 seconds, before any quota reservation, then MUST receive the §7.8 capacity `429` `no_provider_available` with `Retry-After`. A hosted swarm seat instead keeps waiting until its own request time limit, and MUST rejoin the back of the queue every 10 seconds. An account's waiting and running requests on the model together MUST NOT exceed its concurrency limit; a request above it MUST receive the account concurrency `429` at once. A limited model MUST NOT be a member of a coordinator `routing.model_classes` entry, because a class name is not limited. A request holds its place until its response, streamed or not, has ended.
- (v0.9.179) A `limits.model_shared_concurrency` entry MAY set `long_prompt_tokens` and `long_prompt_max_in_flight`, together or not at all; `long_prompt_max_in_flight` MUST NOT exceed `max_in_flight`. Of the requests counted against `max_in_flight`, at most `long_prompt_max_in_flight` may then be in flight with a gateway prompt estimate of `long_prompt_tokens` or more (for an EHBP request, a quarter of its encrypted bytes; for a relay-blind request, its declared input token upper bound). A long prompt over that limit waits and is refused like any request over `max_in_flight`, and keeps its position in the queue, but MUST NOT hold back the requests behind it. A request that the gateway knows at admission to be from a funded, wholesale or listed account, or from an Unlimited Plan subscriber on the covered model, MUST NOT be counted as a long prompt, wallet sessions included. A request already in flight when the setting changes keeps its earlier count.
- (v0.9.97) Accounts serving on free daily allowance without confirmed spendable paid/promo credit (covering regular OAuth accounts and any `acct_inst_*`/wallet account manually set to `quota_class: "default"`, while excluding wholesale, `quota_class: "prepaid"` accounts including `prepaid_*`, wallet-only, and `acct_inst_*`, model-exempt `limits.model_shared_concurrency[model].exempt_account_ids` accounts, and, on the covered model only, accounts the coordinator recently admitted under the Unlimited Plan) MUST be bounded per account to `quotas.free_account_concurrency` (default 2, `0` disables) concurrent in-flight requests (`429` `account_concurrency_exceeded` on excess, including hosted swarm seat fan-out) and capped in streaming wall time to `timeouts.free_stream_max_seconds` (default 180 s, `0` disables) via the stream-ceiling `request_timeout` path. Unfunded `acct_inst_*` accounts separately keep their `SPEC-006-R031` bounds (`quotas.instant_signup_concurrency`, `quotas.instant_signup_request_rate_per_second`, no routed slot-queue wait, and media balance pre-check). Demo sessions (`demo:<ip>`) keep `quotas.demo_concurrency` for concurrency and are also capped in streaming wall time to `timeouts.free_stream_max_seconds`. Spendable-credit confirmation reuses the durable non-date `instant_funded` marker and coordinator balance cache from SPEC-006-R031 (fail-closed on lookup miss, lifted automatically on `/v1/balance*` positive replies or 402 probes while preserving full free daily quota access). `GET /v1/usage` `quota.concurrency_limit` MUST report the calling account's model-agnostic concurrency limit (reflecting `quotas.free_account_concurrency` while unfunded, or `quotas.account_concurrency` / `quotas.wholesale_account_concurrency` once funded or wholesale; per-model `limits.model_shared_concurrency` exemptions apply per request).

The gateway MUST match model IDs ASCII case-insensitively when interpreting coordinator availability.

### 5.4.5 Native inline-image Chat Completions

**SPEC-006-R022.** The first native image profile is `qwen2vl-inline-v1`, using
`mlx-community/Qwen2-VL-2B-Instruct-4bit` at revision
`01af461cdb9574acc09084a0ef94e216e142b085` with the existing pinned MLX runtime
and `Qwen2VLProcessor`. Its local artifact identity includes weights, model
configuration, image processor, tokenizer and chat template. The loader MUST
verify those bytes before creating a VLM container and keep the processor,
weights and template in the same immutable request-handle generation through
replacement. A model label, parser support or text-only qualification MUST
NOT establish image qualification.

1. **Endpoints and content.** Provider-local and plaintext buyer
   `POST /v1/chat/completions` support streaming and non-streaming images.
   User messages may contain ordered `text` and `image_url` parts; image-only
   user input is valid. Text/image interleaving, message order and image order
   MUST reach the native vision processor without a text projection. System
   and assistant messages remain text-only. Audio, video, image tool results,
   remote URLs, Responses and Messages media, encrypted media, and combinations
   with tool calls or structured output are unsupported and MUST fail before
   generation. Existing text-only tool selection is unchanged.
2. **Immutable bounded media.** Only `data:image/png;base64,` and
   `data:image/jpeg;base64,` with strict canonical base64 are accepted. The raw
   JSON body remains at most 4 MiB.
   Every native request body MUST reject duplicate JSON members and nesting
   deeper than 128 before ordinary JSON decoding, including bodies whose
   duplicate members would conceal an image as text-only content.
   At most two images are accepted per request;
   compressed decoded bytes are at most 1 MiB per image and 2 MiB aggregate;
   each axis is at most 2048 pixels and aggregate decoded pixels at most
   4,194,304. Headers and dimensions MUST be validated before pixel allocation;
   malformed/truncated images, MIME/format mismatches and animation/multiple
   frames are rejected. PNG `iCCP`, `zTXt` and `iTXt` ancillary chunks are
   unsupported to prevent metadata decompression before pixel bounds apply;
   PNG IHDR dimensions MUST be checked before ImageIO metadata parsing.
   Native decode MUST remain within these bounds. Before processor input, axes
   smaller than 28 pixels are deterministically expanded to 28 within the
   existing pixel budget. No
   network fetch occurs. `detail` is absent, null or `auto`; other values are
   unsupported. Errors and logs MUST NOT include image bytes or request text.
3. **Routing and qualification.** SPEC-001 image capability is an implementation
   assertion bound to the current artifact and runtime, not qualification.
   The coordinator MUST additionally match an operator-reviewed qualification
   tuple for that exact profile, artifact, processor and runtime, and exact
   provider ID, binary version, hardware chip, RAM, context limit and concurrency. Qualification
   records identify acceptance evidence; they MUST NOT be invented from a name
   or provider count. Missing qualification/capability fails closed. Filtering
   applies to initial selection, pinned routes, queued/reconnected sessions,
   retry and immediately before dispatch. A text-only provider MUST never be
   selected for images. Model replacement or omitted/mismatched capability
   withdraws eligibility. No new trust tier, catalog admission or settlement
   authority is granted. Qualification is deployment state, with no calendar
   expiry. Hardware qualification and approved released-provider buyer
   acceptance remain separate post-merge gates. Buyer
   `vision_capacity_unavailable` is a retryable 503. Unsupported content/media
   (`unsupported_content_shape`, `unsupported_media`), malformed inline input
   and per-image encoded-byte overflow (`invalid_image_input`) are non-retryable
   400 errors. Image count, dimension and aggregate-limit failures
   (`image_input_too_large`) are non-retryable 413 errors.
4. **Execution and resources.** Native generation MUST pass the processor's
   complete `LMInput`, including visual tensors, to the model. Image requests
   MUST NOT enter text-only prefix/conversation/disk caches, continuous batching,
   paged KV, speculative decoding or MTP. Existing scheduling, cancellation,
   disconnect handling and request-handle ownership MUST bound work and release
   resources. This profile uses unquantized KV, a fixed 512-token prefill step
   and the standard rotating KV policy, independent of text-serving overrides.
   Actual processor-expanded prompt positions count as prompt tokens;
   cached prompt tokens are zero. Image base64 bytes are never text tokens.
5. **Accounting and receipts.** Gateway reservations and coordinator routing
   bounds use 1024 positions per image (the processor is capped at 512 visual
   positions per image, plus template delimiters) plus the existing text
   estimates over a media-free accounting projection. This projection MUST NOT
   replace the forwarded request, receipt input or idempotency body. Reported
   native usage is the processor-expanded input count plus generated tokens,
   under the existing SPEC-005 caps and SPEC-022 settlement rules. SPEC-015
   §4.3.1 binds the exact ordered content and immutable data URLs; neither
   decoding/re-encoding nor URL refetch may change what inference consumes.
   Existing receipt schema, route identity, billing rates and privacy contracts
   remain unchanged. Input images MUST NOT enter diagnostics or durable caches.
6. **Acceptance.** Paired fixtures with identical questions and different
   images MUST produce image-dependent answers through the real native
   processor, locally and through the gateway. Acceptance also covers image-only
   and interleaved multiple-image input, stream/non-stream, cancellation,
   disconnect, repetition, replacement, hostile image bounds, exact capability
   selection, receipt binding and unchanged text/tool behavior. CI mocks do not
   substitute for Studio or approved released-provider live acceptance.

#### 5.4.6 OpenRouter `models` fallback array, `X-Malibu-Sort`, and routed-lane sticky prefix affinity (#152)

1. **OpenRouter `models: [...]` fallback array.** `POST /v1/chat/completions`,
   `POST /v1/messages`, and `POST /v1/responses` accept an optional `models`
   array of 1 to 5 non-empty model ID strings alongside or in place of `model`.
   Empty arrays, oversized arrays (`> 5`), `null`, non-array values, or
   non-string/blank elements MUST fail closed with HTTP 400 `invalid_request`.
   `model` and `models` together MUST name at most 5 distinct candidates
   (`model`, when present, is tried first unless `X-Malibu-Sort` reorders the candidates). Each candidate is normalized and
   deduplicated through `PublicModelIDFor` / `NormalizeModelKey` while
   enforcing per-model tier, free-SKU, and video-input gates. A request that
   carries a buyer-supplied identity (a UUID `X-Request-ID` or an
   `Idempotency-Key`) is served by its first candidate only: that identity
   deduplicates exactly one dispatch. EHBP-encrypted requests ignore `models`.
2. **Pre-stream fallback and hold conservation (ADR-003).** Fallback across
   `models` MUST occur ONLY on pre-stream failures (pre-dispatch admission
   gates, upstream HTTP 429 or `>= 500`, or connection/pre-token failure BEFORE
   any response headers/bytes or SSE chunks are written to the buyer). Once
   streaming or any 2xx response byte has started, fallback MUST NEVER occur.
   At most one billing hold/quota reservation may be active at any time; any
   opened hold on a failed candidate MUST be closed/refunded at zero before
   attempting the next candidate. The gateway falls back only when the failed
   attempt is proven uncharged: it never reserved coordinator-lane quota, and
   any routed hold it opened was confirmed closed at zero tokens without
   `use_bound`. A routed admit that fails without a definite 4xx refusal (a
   transport error, an unreadable reply, or a coordinator 5xx) may have created
   a hold and ends the request. A charged, bound, or unconfirmed close, a coordinator-lane
   attempt, `X-Should-Retry: false`, `settlement_failed`, an expired request
   deadline, or a buyer disconnect ends the request with that attempt's
   response. Fallback attempts run under derived request ids
   (`<request_id>:fb:<n>`).
3. **`X-Malibu-Sort` header.** Buyers may supply `X-Malibu-Sort` with one of
   `latency`, `throughput`, `price`, or `privacy`. Duplicate, empty, or unknown
   values MUST fail closed with HTTP 400 `invalid_sort_header`.
   - `privacy` MUST restrict candidate models and upstream selection strictly to
     attested Intel TDX TEE routes (`ehbp_enabled` with configured
     `ehbp_upstream_url`, with EHBP enabled on the gateway); only upstream legs
     on the TEE route origin (§5.4.7 item 2) may receive the request,
     including on failover. The prompt reaches the gateway in plaintext over
     TLS; use EHBP for end-to-end encryption. It fails closed with HTTP 400
     `privacy_mode_unsatisfied` if no attested TEE route is eligible; it MUST
     NEVER fall back to non-TEE or coordinator-pool routes.
   - `price`, `latency`, and `throughput` order eligible candidates using
     cached rate-card pricing and observed router latency/tokens-per-second
     metrics without violating `X-Malibu-Sort` invariants.
4. **Routed-lane sticky conversation/prefix affinity.** Multi-leg routed-lane
   models compute an opaque HMAC-SHA256 conversation/prefix key (using the
   §5.4.1 scaffold/first-user prefix discipline partitioned by `account_id`,
   `CacheScope`, `model`, `prompt_cache_key`, and `user`, storing zero prompt
   text) in a bounded-capacity, bounded-TTL LRU map to keep multi-turn coding
   sessions on the same healthy, unsaturated upstream leg, spilling over
   cleanly when that leg is unhealthy, saturated, or trips a breaker.
5. **Top-level `provider` is refused (#424).** The gateway does not implement
   OpenRouter-style `provider` routing preferences (`order`, `only`, `ignore`,
   `data_collection`, `zdr`, `sort`, `allow_fallbacks`, …). A plaintext request
   to `/v1/chat/completions`, `/v1/responses` or `/v1/messages` that carries a
   non-empty top-level `provider` MUST fail closed with HTTP 400
   `unsupported_parameter` (`param: "provider"` on the two OpenAI-shaped
   endpoints), before any quota reservation, billing hold or upstream dispatch.
   `/v1/messages/count_tokens` refuses it too, as it accepts exactly the bodies
   `/v1/messages` accepts.
   It MUST NOT be dropped silently. An absent field, `null`, `{}` and `[]`
   state no preference and are accepted; they are never forwarded to a routed
   upstream. A repeated or case-variant field name is a 400 like any other
   schema-owned field. The gateway cannot read the body of an EHBP or
   relay-blind request, so this item does not apply to them.

#### 5.4.7 `X-Malibu-Trust` trust tiers (`SPEC-006-R035`, malibu-core#40)

A buyer MAY send `X-Malibu-Trust` on `POST /v1/chat/completions`,
`/v1/responses` and `/v1/messages`, plaintext or EHBP. When `X-Malibu-Trust`
is present it overrides any per-key `default_trust_tier` for that request
(including an explicit `X-Malibu-Trust: standard` — `default_trust_tier` is a
per-key default for headerless SDK requests, not a mandatory floor; rotation
checks in SPEC-052-R006 prevent a rotation from silently dropping a configured
non-standard default). When `X-Malibu-Trust` is absent on an
authenticated API-key request, the key's `default_trust_tier` (SPEC-052-R006;
default `standard`) applies automatically across all routing, spillover
isolation, and fail-closed checks; if the gateway mirror for that key is
unsynced and the coordinator cannot answer, the request fails closed with `503`
`key_budgets_unavailable`. Absent on demo or wallet-session requests means
`standard`. The header value is ASCII-trimmed and case-insensitive; a repeated,
empty or unknown value is `400` `invalid_trust_header`.

1. `standard`: today's routing, unchanged.
2. `tee`: each candidate model resolves to its attested TEE route (§5.4.6
   item 3): the model itself when it is TEE-routed with EHBP enabled on the
   gateway, else the route whose id is exactly the model's canonical id with
   `-tee` appended, when that is a TEE route.
   The resolved route is dispatched and billed. Only upstream legs on the
   route's TEE route origin that serve the billed model may receive the
   request, including on failover (item 10). The TEE route origin is the
   scheme, host and port of `ehbp_upstream_url`: scheme and host compare
   case-insensitively (an IPv6 zone keeps its case), an omitted port is the
   scheme's default (`443` for `https`, `80` for `http`), and path and
   fragment are ignored, so every path on that origin counts as the TEE
   route. A host with non-ASCII characters never matches (write it as
   punycode). Any other difference (another port spelling, a trailing dot)
   is a different origin. A key's
   `allowed_models` is checked against the resolved route. An EHBP request is served only through the TEE
   route of its `X-Malibu-Model` (the client encrypted to that route's key, so
   no `-tee` resolution applies).
3. `zdr`: each candidate resolves to the model itself when at least one of its
   routed legs carries the operator flag `zdr: true` (on
   `router_backend.models[].upstreams[]`, or on the model for its own
   `base_url` leg; a model-level flag with `upstreams` or without its own
   `base_url` is a config error), else to its attested TEE route as in item 2.
   Only flagged legs and attested TEE route legs that serve the billed model
   (item 10) may receive the request. No leg is flagged by default. The flag asserts the operator's retention agreement with that
   upstream; it is not attested.
4. `relay-blind`: the request takes `X-MacProvider-Privacy-Mode:
   relay_blind_required` (§5.4.4); a plaintext body is refused with `400`
   `privacy_mode_unsatisfied`. An EHBP request is refused as an explicit
   privacy mode (`403` `privacy_mode_ehbp_unsupported`, SPEC-054).
5. `tee` and `zdr` are served only by gateway routed legs. They never reach
   the provider fleet, the coordinator, fleet-to-routed or routed-to-fleet
   spillover, relay-blind or privacy-class dispatch, or a leg outside the
   tier. A `tee` or `zdr` request carrying a relay-blind envelope (well-formed
   or malformed) or `X-MacProvider-Privacy-Class`, or from an account whose
   policy requires relay-blind, is refused. When no candidate or leg
   qualifies the gateway answers `400` `privacy_mode_unsatisfied` before any
   billing hold. Candidates in a `models` array that do not resolve (including
   a TEE route with no servable leg) are dropped.
6. A contradicting `X-MacProvider-Privacy-Mode` (anything but absent or
   `pool` with `tee`/`zdr`; anything but absent, `pool` or
   `relay_blind_required` with `relay-blind`) or `relay-blind` with
   `X-Malibu-Sort: privacy` is `400` `invalid_trust_header`. `tee` with
   `X-Malibu-Sort: privacy` is served as `tee` (a base model id still
   resolves to its `-tee` route).
7. A routed or EHBP TEE response under `tee` or `zdr` carries `X-Malibu-Trust`
   with the tier (CORS-exposed). A refusal issued after the tier's legs are
   selected (busy, slot limit, duplicate request id, admission) may also
   carry it. `/v1/messages` refusals use the Anthropic error shape.
8. `/v1/images/*`, `/v1/videos`, `/v1/swarm/completions` and
   `/v1/swarm/batch/completions` refuse any tier other than `standard` with
   `400` `privacy_mode_unsatisfied` (none of them has a route in any tier),
   and an invalid header with `invalid_trust_header`.
9. Backward compatibility: an explicit `-tee` model id without the header is
   routed exactly as before, including any configured failover legs, which
   need not be on the TEE host. Only a request with `X-Malibu-Trust: tee` is
   guaranteed to stay on TEE route legs that serve the billed model.
10. A leg serves the billed model when, judged against the model's first
   configured leg before any tier filter, it passes the routed equivalence
   gate (`verified_equivalent`, `equivalent_group`, strict gating) and is the
   first leg itself or has the first leg's `upstream_id`. Under `zdr`, a leg
   the router's own model equivalence accepts (a shared `equivalent_group`,
   `verified_equivalent: true` on both legs, or normalised-equal
   `upstream_id`s) also qualifies; under `tee` it does not, since
   equivalence says nothing about where a leg runs. A tier never promotes a
   non-equivalent leg to primary.

Since v0.9.155 (malibu-core#18), with `features.ehbp.tee_sealed_only` on, a
plaintext request that names or resolves to a `-tee` or TEE-routed model is
refused with `400` `ehbp_required` before any leg is chosen. A model is `-tee`
when the requested name, its id or one of its aliases ends in `-tee` (any
case); its `upstream_id`, the backend's own model name, does not count
(v0.9.192). It is TEE-routed when it has `ehbp_enabled` and an
`ehbp_upstream_url`. So `tee` is satisfiable only with EHBP, and `zdr` is
satisfied on plaintext only by non-TEE legs flagged `zdr: true`.
When `features.ehbp.enabled` is on, `GET /v1/models` keeps `-tee` models
listed and sets `capabilities.ehbp_required: true` on each final public `id`
that resolves to a gated-key model (`SPEC-006-R043`, even when
`tee_sealed_only` is off) and, when `features.ehbp.tee_sealed_only` is also on,
on each model whose `id` ends in `-tee` or whose routed config is TEE-only
(without altering `capabilities.ehbp`, creating `capabilities` if absent after
normalization and public-ID rewriting); otherwise `ehbp_required` is omitted.
`ehbp_required` is gateway-owned and stripped from upstream coordinator
responses so it cannot be spoofed (v0.9.202).

#### 5.4.8 `X-Malibu-TEE` and the gateway-owned `X-Malibu-*` namespace (`SPEC-006-R039`)

A response served by a model's attested TEE route (§5.4.7 item 2) carries
`X-Malibu-TEE`, `key=value` pairs joined by `"; "`. Version 1 sends `v=1`
first, then the pairs below. Clients MUST ignore unknown keys and unknown
values, MUST NOT depend on the order of the pairs after `v`, and MUST read a
missing header as unknown, not as "not a TEE route" (mixed gateway versions
and idempotent replays omit it).

| Key | Values | Meaning |
|---|---|---|
| `v` | `1` | Grammar version. |
| `ehbp` | `rfc9458`, `none` | Bodies sealed end to end with RFC 9458 EHBP (SPEC-054), or plain HTTPS. |
| `attestation` | `client-verify`, `none` | `client-verify` (sealed only): the body was encrypted to a key bound to the route's Intel TDX attestation at `/v1/ehbp/attestation`, which a client verifies itself (SPEC-054 §5). The gateway never sends `verified`; SDKs report their own verification result separately and do not rewrite this header. `none` (plain HTTPS): the plaintext crossed the gateway, so the route's attestation says nothing about this request's path. |
| `upstream` | `tls-unmeasured`, `gpu-tee-attested` | `tls-unmeasured`: inside the enclave the decrypted request goes over TLS to an inference host whose code is not measured. `gpu-tee-attested` (sealed only, malibu-core#18): tee-router sent the request, encrypted, only to a backend instance whose CPU TEE quote and GPU evidence it verified, with a fresh nonce, against an upstream policy whose SHA-256 the measured compose file carries. The response then carries `X-Malibu-Upstream-Evidence: sha256:<hex>`; the same digest is inside the sealed body (the first SSE event is the comment `: malibu-upstream-evidence sha256:<hex>`, or a JSON response has the top-level string field `malibu_upstream_evidence`), and `GET /v1/ehbp/upstream-evidence/sha256:<hex>` (Malibu API key required; pass the same `X-Malibu-Model`) returns the evidence bundle for the client to verify itself. Only the digest inside the sealed body is protected; a client must use only the first SSE event, parse the JSON field with an exact, case-sensitive key, require the EHBP end-of-stream sentinel, reject a sealed `200` that lacks the in-body digest when it requires an attested upstream (SPEC-054-R010), and appraise the backend TCB itself when the evidence says `tcb_status: not_appraised`. Error responses never carry this value. |

With `features.ehbp.tee_sealed_only` on (v0.9.155) a plaintext request for a
`-tee` or TEE-routed model is refused (`ehbp_required`), so only sealed
responses carry it; with it off, a plaintext request carries it only when the
leg that served it is on the model's TEE route origin (§5.4.7 item 2), and a
`-tee` model that fails over to another leg carries none; a
seller-served response, a provider-boundary EHBP response, an error
response and every other route carry none. On the TEE
EHBP path `X-Malibu-EHBP-Boundary` is always `proxy`. The value has no host, supplier or
account identifier.

Buyer responses carry only gateway-set `X-Malibu-*` headers. When the gateway
copies a coordinator response, it drops every upstream `X-Malibu-*` header
that is not on an explicit allowlist (empty in v0.9.136), so an upstream
cannot pose as a gateway trust, privacy or billing claim.

### 5.4a `POST /v1/messages` experimental facade

`POST /v1/messages` is a default-off Anthropic Messages compatibility facade.
It MUST be mounted only when `features.anthropic_messages_enabled` is true. It
MUST NOT introduce a parallel provider proxy, quota ledger, reservation path,
settlement path, sticky-routing path, cancellation path, or request-id path.
The gateway MUST translate supported requests into the existing
`POST /v1/chat/completions` handler and translate the resulting OpenAI-shaped
response back to Anthropic Message JSON or Anthropic SSE events.

Authentication:

- Bearer token MUST be accepted.
- `X-Api-Key` MUST be accepted as an alias for bearer authentication when
  `Authorization` is absent.
- Browser demo tokens are not part of the `/v1/messages` facade.

Supported Anthropic request fields:

- `model`
- `system` as a string or text-only content blocks
- `messages[]` with user/assistant text blocks
- assistant `tool_use`
- user `tool_result`
- `tools[].input_schema`
- `max_tokens`
- `stream`
- `tool_choice`
- `stop_sequences`
- `temperature`
- `top_p`

Unsupported Anthropic-only features MUST be rejected before reservation or
provider dispatch with an Anthropic-shaped error envelope that still carries
the gateway extension fields `code` and `retryable`. This includes image,
document, or file content blocks; server tools (`400 unsupported_tool_type`,
v0.9.194); malformed or unsupported
`tool_result.content[]` blocks; `top_k`; and unknown content-block types.
**v0.9.63:** `Anthropic-Beta` headers, body beta fields and other unknown
top-level keys are accepted and ignored; `thinking` is supported (change log
v0.9.63). The exception is a non-empty `provider`, which is refused (§5.4.6
item 5).
**v0.9.111 (#155):** `cache_control` breakpoints (`{"type":"ephemeral","ttl"?: "5m"|"1h"}`)
on `system`, `tools`, and `messages` content blocks are validated. On routed
Anthropic Claude upstreams (decided by the upstream model id, and switchable off
per route with `disable_anthropic_native`) `system` and `messages` breakpoints
are preserved, scoped to the sending credential: the gateway places an opaque
per-credential cache-scope text block first in the system prompt, so cached
prefixes are never shared between API keys or wallet sessions. The scope block
is a few tokens of prompt input, billed as input, and rotates with the routed
cache epoch (12 hours), after which a conversation's cached prefix is written
afresh. Tool-level `cache_control` is never forwarded on any routed surface, and
`ttl` is not forwarded (every breakpoint uses the upstream default lifetime);
`cache_control` on thinking blocks and on empty text blocks is dropped. A request
with no credential scope forwards no breakpoints. The per-route opt-out may be
set in the signed route snapshot or in the host configuration; the host can only
turn the passthrough off. Breakpoints are stripped without dropping message text on
OpenAI-compatible upstreams. Cache-write tokens are billed at the model's
cache-write rate (v0.9.195: 1.25x the input rate). Response `usage` surfaces both
`cache_creation_input_tokens` and `cache_read_input_tokens` in non-streaming
bodies and streaming `message_start` / `message_delta` events. Assistant
`thinking` (with `signature`) and `redacted_thinking` (`data`) blocks round-trip
cleanly across multi-turn parallel `tool_use` / `tool_result` loops. An assistant
message carrying any thinking block without a signature (or redacted block
without data), such as one produced by a non-Claude model, forwards no thinking
blocks and keeps the plain reasoning text instead. Responses surface signatures
and redacted/encrypted reasoning only when the serving routed upstream is a
Claude model whose route has not opted out; reasoning from any other upstream
(including fleet providers) is returned as plain thinking text. On
`role: "assistant"` `text` blocks, replayed `citations` metadata is accepted
when `null` or a JSON array of objects and dropped before forwarding to both
OpenAI-compatible upstreams and native Claude routes; malformed assistant
`citations` return `400 unsupported_content_shape`. On `role: "user"`,
`role: "system"` (top-level or in `messages[]`), and `tool_result` `text`
blocks, `citations: null` is tolerated while any non-null value returns
`400 unsupported_content_shape` (v0.9.203, #623). `count_tokens` accepts
exactly the bodies `/v1/messages` accepts, with `max_tokens` optional. When
`features.anthropic_messages_enabled` is true, `POST /v1/messages/count_tokens`
is also mounted (authenticated, bounded by `limits.request_body_bytes`, zero
billing hold/charge, returning deterministic `{"input_tokens": N}`). Routed
`/v1/messages` streams that abort or terminate with zero tokens and zero emitted
content blocks refund cleanly (`use_bound: false`); the same zero-charge rule
applies to routed Chat Completions and Responses streams that relayed no content.

For non-streaming responses, OpenAI chat choices MUST be converted to
Anthropic `message` envelopes with text and `tool_use` content blocks. For
streaming responses, OpenAI SSE chunks MUST be converted to Anthropic
`message_start`, `content_block_*`, `message_delta`, and `message_stop` events.
Tool-call argument deltas MUST be emitted as `input_json_delta` fragments.
When a request supplied `stop_sequences` and the upstream response reports
`finish_reason: "stop"` without a provider `stop_sequence`, the facade SHOULD
infer Anthropic `stop_reason: "stop_sequence"` only from a terminal suffix match
against returned visible text and SHOULD omit that matched suffix from emitted
text. If the upstream provider already stripped the sequence, the matched
sequence is not recoverable from the OpenAI-shaped response and the facade MUST
fall back to `stop_reason: "end_turn"` with `stop_sequence: null`.

The facade's settlement and retry semantics are exactly the underlying chat
completion semantics. Successful translated requests MUST reserve quota,
settle usage, honor sticky conversation headers, propagate cancellation, carry
gateway request IDs, and replay id-less duplicate requests through the same
mechanisms as `POST /v1/chat/completions`. `GET /v1/usage` and `/v1/models`
settlement disclosures MUST include `POST /v1/messages` only when the feature
flag is enabled.

The facade does not certify full Claude Code, Claude Agent SDK, or Anthropic SDK
product compatibility. Compatibility claims MUST be limited to the supported
wire subset above until a live end-to-end smoke explicitly proves a wider
client workflow. Translated `tool_use.id` / `tool_result.tool_use_id` values
are subject to the same SPEC-018 AC-31 rewrite as `POST /v1/chat/completions`
before coordinator validation.

The gateway MUST strip these inbound buyer request headers before forwarding to the coordinator:

- `X-MacProvider-Provider`
- `X-MacProvider-Session`
- any header starting with `X-MacProvider-` that is not on a documented allowlist

The documented buyer request allowlist is:

- `X-MacProvider-Conversation`, consumed only by the gateway for sticky conversation-key derivation.
- `X-MacProvider-Retry`, if SPEC-004 retry exposure is enabled by the operator.

Stripping MUST occur **before authentication** so a malicious buyer cannot influence provider selection or any pre-forwarding decision (auth, rate-limit, routing) by header injection. The gateway MUST emit an audit event at WARN level when a buyer-supplied `X-MacProvider-Internal-Conv` is observed and stripped; attempted injection is a high-signal security event. `X-MacProvider-Conversation` MUST NOT be forwarded to the coordinator as a buyer header; it is gateway input only.

The gateway MAY emit an audit event when an inbound request carried these headers.

The gateway MUST forward the request to the selected coordinator backend without adding buyer-visible provider preference headers. When `routing.sticky_enabled: true` and the request includes a valid `X-MacProvider-Conversation` value, the gateway MUST derive `routing_internal.conversation_key` per § 1.3 and transport it on the gateway-to-coordinator hop using `X-MacProvider-Internal-Conv: conv:<opaque-id>`. **(v0.9.28:)** Authenticated non-demo chat completions (including translated `/v1/messages` and `/v1/responses` bodies) MUST also forward a prefix-cache `X-MacProvider-Internal-Conv-Cache` when no sticky key was derived — the auto-prefix key is computed from messages through the first user turn (§ 5.4.1, SPEC-006-R012) and uses the same HMAC as § 1.3. Demo traffic MUST NOT receive a key.

`X-MacProvider-Internal-Conv` is an internal deployment header, not a buyer API header. The coordinator's externally reachable nginx vhost, proxy layer, or equivalent edge boundary MUST strip `X-MacProvider-Internal-Conv` and any other `X-MacProvider-Internal-*` header from every path that could be reached outside the gateway. The coordinator MUST treat `X-MacProvider-Internal-Conv` as valid only on authenticated or network-restricted gateway-originated traffic; it MUST NEVER accept this header from direct buyer traffic. A deployment where buyer-reachable requests can supply or preserve this header is non-compliant with SPEC-006 v0.8 and SPEC-004 v0.2.

The gateway MUST NOT expose coordinator route headers to the buyer.

The gateway MUST strip these upstream coordinator response headers before returning to the buyer:

- `X-MacProvider-Provider`
- `X-MacProvider-Route`
- `X-MacProvider-Session`
- `X-Provider-Id`, `X-Provider-Assigned-Id`, `X-Provider-Fingerprint`, `X-Route-Provider`, and any other response header starting with `X-Provider-`
- any response header starting with `X-MacProvider-` that is not on a documented response-pass-through allowlist

Buyers never receive provider identity. The gateway MUST NOT emit any of these under a different name, MUST delete them from every buyer response (including error, relay-blind, and id-less retry replay responses) immediately before the response head is written, and MUST NOT replay a stored provider identifier. The buyer-facing nginx vhost SHOULD also hide them (`proxy_hide_header`) as defense in depth. Provider identity remains available to operators in coordinator logs and `request_log`.

Exception: verification and encryption material that another SPEC requires the buyer to hold stays buyer-visible: the SPEC-015 receipt tuple's `provider_pubkey`, the `/v1/receipts` `provider_receipt_key_fingerprint`, and the SPEC-041/SPEC-049 reservation `kid`, `key_record` and `provider_binding`. The receipt key is the stable pseudonymous signing key that SPEC-015 verification requires; it is not a provider identifier. Nothing else identifies a provider or session to a buyer.

The documented response-pass-through allowlist is:

- `X-MacProvider-Receipt`, emitted by SPEC-015 v0.1.3 non-streaming
  receipt-capable providers and forwarded unchanged by the gateway.
- `X-MacProvider-Streaming-Mode`, the SPEC-018 AC-45 buyer-visible
  streaming-mode diagnostic set by the coordinator on streaming `200`
  responses. The gateway MUST forward it only when its value is one of
  the four canonical AC-45 values — `incremental`, `buffered_kill_switch`,
  `buffered_provider_downgrade`, or `buffered_tool_selection` — and MUST drop
  any other value rather than forward it verbatim (defense-in-depth: the value is coordinator-set,
  but the allowlist prevents a compromised or misconfigured upstream from
  smuggling arbitrary header content past the `X-MacProvider-*` strip). The
  header is observation-only (SPEC-018 §10d.4); buyers MUST NOT use it for
  negotiation.
- `X-MacProvider-Engine` (v0.9.34, §5.4.2), the coordinator-recorded
  runtime class of the serving provider. The gateway MUST forward it only
  when its value is byte-exactly `mlx_cache`, `llamacpp_loopback`,
  `lmstudio_loopback` (v0.9.37), `mlxlm_loopback` (v0.9.35),
  `ollama_loopback`, `omlx_loopback` (v0.9.38), `tensorfold_loopback`
  (v0.9.90), or `vllm_loopback` (v0.9.91), and MUST drop any other
  value.

When no provider can take the request, the status is the §7.8 capacity
status table: the `429` capacity shed when serving-capable providers exist
but are all full (after any allowed bounded pre-dispatch slot queue), and
`503 no_provider_available` when none is serving-capable.

The gateway MUST NOT queue buyer requests indefinitely waiting for
future capacity. Pinned provider or session requests MUST NOT enter the
bounded slot queue; a full pinned target sheds per the same table.

Non-streaming success response:

- MUST preserve OpenAI-compatible chat completion shape from the coordinator/provider.
- MUST include rate-limit headers.
- MUST include `X-Request-ID`.

Streaming success response:

- MUST preserve OpenAI-compatible SSE chunks from coordinator/provider.
- MUST frame each JSON chunk as `data: {json}\n\n` per OpenAI streaming behavior.
- MUST pass through `data: [DONE]`.
- MUST flush chunks promptly.
- MUST cancel upstream request within 500 ms after buyer disconnect.
- MUST append a usage event when usage can be measured or estimated.

#### 5.4.1 Sticky affinity buyer controls and internal transport

Sticky affinity is an operator-enabled extension and MUST default to disabled through `routing.sticky_enabled: false`.

Buyer opt-in source:

- Buyers MAY send `X-MacProvider-Conversation: <opaque-tag>` on `POST /v1/chat/completions`.
- The tag is buyer-chosen and opaque. It is not an account identifier, provider identifier, session ID, or security credential.
- The gateway MUST trim leading/trailing whitespace, reject empty tags, reject tags longer than 128 bytes, and reject tags containing characters outside `[A-Za-z0-9._:-]` with HTTP 400, `type: "invalid_request_error"`, and `code: "invalid_conversation_tag"`. **(v0.9.8:)** trimming is Go `strings.TrimSpace` **Unicode**-whitespace semantics (matching § 1.3 step 3 and shipped `chat_proxy.go`), not ASCII-only — a reimplementation that trims only ASCII whitespace diverges on Unicode-whitespace-wrapped tags.
- The gateway MUST silently ignore the tag when `routing.sticky_enabled: false` (200 OK, no error); it MUST NOT derive or forward a **sticky-affinity key** in the default config. Silent ignore (rather than rejection) lets portable buyer SDKs always include the header without breaking against operators running the default-off posture. **(v0.9.28:)** Even when `sticky_enabled: false` the gateway MUST still derive and forward an auto-prefix `X-MacProvider-Internal-Conv-Cache` for authenticated non-demo requests (see below), because this is a prefix-cache key, not a sticky-affinity key.
- The gateway MUST derive the internal `conv:` value with the HMAC-SHA256 algorithm in § 1.3. Gateway-managed deterministic request-shape hashing and gateway-managed sticky cookies are intentionally rejected for v0.8 because they are less explicit, harder to audit, and broaden the auth/session surface. **(v0.9.28 carve-out:)** Prefix-cache auto tags are the v0.9.28 exception to that rejection. Auto tags MUST use the reserved `auto.prefix.*` namespace only, MUST NOT mint cookies, and MUST use the same HMAC keyed on the authenticated `account_id`. Hashing is applied to the canonical auto-prefix input below, not to arbitrary request shape. The v0.8 rejection of gateway-managed sticky cookies and sticky identity remains unconditional.
- **(v0.9.28 auto-prefix algorithm — SPEC-006-R012, amended v0.9.31 / SPEC-006-R014:)** When no sticky key was derived for an authenticated non-demo chat completion request: (1) skip malformed `messages[]` objects that cannot be JSON-decoded to extract a role; (2) if no `role=="user"` message (case-insensitive) is found, do not derive a key; (3) collect the **scaffold** as every surviving message *before* the first user message, and take `tools` as the request `tools[]` JSON when it is a non-empty array (`null` and `[]` count as absent); (4) if the scaffold is non-empty **or** tools are present, `canonical_bytes = json.Marshal({"scaffold": scaffold, "tools": tools})` (omit `tools` when absent) — the first user message is **not** in this hash; (5) otherwise (user-only, no tools) `canonical_bytes = json.Marshal([]json.RawMessage(messages_through_first_user))` as in v0.9.28; (6) `prefix_hash = sha256(canonical_bytes)[:16]`; (7) `tag = "auto.prefix." + hex.EncodeToString(prefix_hash)`; (7a) **(v0.9.71; v0.9.81 adds `/v1/messages` `metadata.user_id` as the same key)** when the Chat or Responses body carries `prompt_cache_key` as a JSON string whose trimmed value is non-empty and at most 256 bytes, replace the tag with `"auto.prefix." + hex.EncodeToString(sha256(tag + "\nprompt_cache_key\n" + key)[:16])`; any other value leaves the tag unchanged and is not an error. On `/v1/messages` the key is `metadata.user_id` under the same rules (a JSON string, trimmed, non-empty, at most 256 bytes; `null`, non-string or oversized values leave the tag unchanged without an error), and the hash domain string stays `\nprompt_cache_key\n`; (7b) **(v0.9.97)** when the Chat or Responses body carries `user` as a JSON string whose trimmed value is non-empty and at most 256 bytes, replace the tag with `"auto.prefix." + hex.EncodeToString(sha256(tag + "\nend_user\n" + user)[:16])`, after step 7a; any other value leaves the tag unchanged and is not an error; (8) derive the `conv:` key with the § 1.3 HMAC using `account_id`, the credential `cache_scope` and `tag`; (9) forward it as `X-MacProvider-Internal-Conv-Cache` (not `X-MacProvider-Internal-Conv`). Same scaffold across unique user questions ⇒ same tag ⇒ ConversationCache LCP can skip-prefill the shared prefix. Same first-user prefix across tool turns still shares a key. Different `account_id` or different credential ⇒ different key. This key MUST NOT activate SPEC-004 sticky affinity; coordinator `applySticky` / `stickyStore` MUST read only `X-MacProvider-Internal-Conv`.

Gateway-to-coordinator transport:

- The gateway MUST send a sticky-affinity key to the coordinator only as `X-MacProvider-Internal-Conv: conv:<opaque-id>`.
- The gateway MUST send an auto-prefix cache key to the coordinator only as `X-MacProvider-Internal-Conv-Cache: conv:<opaque-id>`.
- The gateway MUST NOT forward raw `X-MacProvider-Conversation`.
- The gateway MUST NOT accept a buyer-supplied `X-MacProvider-Internal-Conv` or `X-MacProvider-Internal-Conv-Cache`; inbound buyer copies of those headers MUST be stripped before auth/routing and SHOULD generate an audit event.
- The coordinator boundary MUST strip `X-MacProvider-Internal-*` headers on buyer-reachable paths and MUST reject or ignore values outside the `conv:` namespace for sticky purposes, matching SPEC-004 v0.2.

Buyer-triggered deletion:

- `DELETE /v1/sticky` is authenticated with the same bearer-token account identity as normal API traffic.
- The operation is account-scoped and idempotent. It MUST purge all sticky entries attributable to the caller's `account_id` and MUST NOT affect other accounts.
- Success MUST return HTTP 200 and:

```json
{
  "purged": true,
  "entries": 0
}
```

`entries` is the number of account-scoped sticky entries deleted. A repeated request after prior deletion MUST still return `purged: true` and MAY return `entries: 0`.

#### 5.4.2 Buyer engine selection (v0.9.34, SPEC-006-R016)

A buyer MAY name the inference engine for a chat request with the request header `X-MacProvider-Engine-Select`. It applies to `POST /v1/chat/completions` and to the `/v1/responses` and `/v1/messages` facades that share its dispatch path. It is a control-plane header only, never a request-body field, so the data-plane body forwarded to the coordinator and provider carries no engine control metadata.

The vocabulary is closed. After trimming surrounding ASCII whitespace, the value MUST byte-exactly equal one selector below. Matching is case-sensitive.

| Selector | Runtime class (SPEC-046-R002 `runtime_source`) |
|---|---|
| `native` | `mlx_cache` |
| `llamacpp` | `llamacpp_loopback` |
| `lmstudio` (v0.9.37) | `lmstudio_loopback` |
| `mlxlm` (v0.9.35) | `mlxlm_loopback` |
| `ollama` | `ollama_loopback` |
| `omlx` (v0.9.38) | `omlx_loopback` |
| `tensorfold` (v0.9.90) | `tensorfold_loopback` |
| `vllm` (v0.9.91) | `vllm_loopback` |

Semantics are exact match only; there is no prefer mode. A request that names an engine is served by that runtime class or refused, and it MUST NOT be silently served by another engine.

1. **Absent or empty.** Today's behavior, unchanged: any engine the route allows (native only on a global route; SPEC-042-R004 on a pool route). Nothing is emitted upstream.
2. **Invalid.** An unknown value, a value in another case, or two distinct non-empty values MUST be rejected before quota reservation and dispatch with HTTP 400, `type: "invalid_request_error"`, `code: "invalid_engine_selection"`.
3. **Non-native without a pool.** `llamacpp`, `lmstudio`, `mlxlm`, `ollama`, `omlx`, `tensorfold`, or `vllm` on a request that selects no Trusted Pool (a global route, including demo and wallet-session traffic, which cannot select a pool) MUST be rejected before quota reservation with HTTP 503, `type: "service_unavailable"`, `code: "engine_unavailable"`. Global routes stay native-only (SPEC-042-R013).
4. **Pool route.** The coordinator applies the SPEC-042-R014 engine filter. A non-native class outside the pool's active runtime allowlist, a pinned provider of another class, or no provider for the requested model with the selected class fails with 503 `engine_unavailable`. `native` on a pool route excludes every external-runtime member session.
5. **Ordering.** The pool selection (SPEC-042-R002/R010) is resolved first, so an unknown or unauthorized pool still gets the generic `pool_unavailable`. A pool-route `engine_unavailable` therefore reaches only a caller already authorized for that pool; on a global route it reveals nothing about any pool.
6. **Relay-blind.** A relay-blind request (SPEC-041) carrying a non-empty engine selector MUST be rejected with the existing `relay_blind_downgrade_rejected`, the same way a pool selector is.

Both codes are `retryable: false` (§5.2).

Internal transport:

- The gateway MUST NOT forward the buyer header. For an authenticated account context it emits the mapped runtime class as `X-MacProvider-Internal-Engine`, next to `X-MacProvider-Account` under the gateway service-token bearer, and only when the buyer selected an engine.
- The coordinator honors `X-MacProvider-Internal-Engine` only on a gateway-authenticated request. A buyer-port request carrying any `X-MacProvider-Internal-*` header without the service-token bearer is rejected by the existing internal-routing rule. An internal value outside these runtime classes is 400 `invalid_engine_selection`.
- The coordinator re-applies rule 3 itself, so a request that reaches it with a non-native class and no pool fails closed even if the gateway did not reject it.

Disclosure:

- Every coordinator response that names its serving provider carries `X-MacProvider-Engine`, set to that provider's coordinator-recorded runtime class (SPEC-042-R004), whether or not the buyer selected an engine. The gateway forwards it only when the value is byte-exactly `mlx_cache`, `llamacpp_loopback`, `lmstudio_loopback`, `mlxlm_loopback`, `ollama_loopback`, `omlx_loopback`, `tensorfold_loopback`, or `vllm_loopback`, and drops any other value (§8.3).
- For a pool attempt served by an external runtime, the settlement route snapshot records the same class as `runtime_source`, together with the served artifact identity (SPEC-022-R012). The header and the snapshot name the same class.
- The header discloses the declared, coordinator-recorded runtime identity. It is not an attestation of the executing process (SPEC-042-R004 administrative trust).

Engines differ. Buyer docs MUST say that engines differ in throughput, time to first token, and quantization quality, and that the per-engine numbers come from the #1690 M0 benchmark harness (`docs/runbooks/runtime-agnostic-m0-benchmark-evidence-2026-09-24.md`). Pricing is unchanged by this version: a request is priced by its model row (SPEC-005), whatever the engine.

#### 5.4.3 Pool-attested models (v0.9.43, SPEC-006-R018, #1816)

A SPEC-042-R015 pool model is a model a Trusted Pool creator signed into one pool's policy. It is reachable only through the authenticated pool selection of SPEC-042-R002/R010, resolved before quota reservation exactly as for any pool route. Without an authorized selection of that pool, the gateway and coordinator treat a `pool/...` model id exactly as an unknown model: a global route, another pool's route, and an unauthorized pool all get the response they would get for a model that does not exist, so no pool's model set leaks.

1. **Default `/v1/models`.** The default response (§5.3), the tier-1 disclosure (§5.3.1), and `GET /v1/openrouter/models` (§5.3.2) MUST NOT contain a pool model.
2. **Pool view.** An authenticated `GET /v1/models` request carrying an authorized pool selection lists only that pool's current entries, excluding global catalog models, model classes, and entries from any other pool. Each pool model is a model object with `id` equal to its `pool_model_id`, `object: "model"`, and a closed `macprovider_pool_model` object with exactly: `pool_id`; `pool_model_id`; `disclosure_class` (`"pool_attested_unverified"`); `disclosure_text` (`"Pool-attested, not network-verified"` or a localization with the same meaning); `runtime_sources` (the entry's `allowed_runtime_sources`); `artifact_hash_algorithm`; `artifact_hash`; `max_context_tokens`; `price` (exactly `prompt_rate_per_mtok`, `prompt_cache_hit_rate_per_mtok`, `completion_rate_per_mtok`, and the `default` row's `global_multiplier_ppm`, the values a new reservation would use under SPEC-005-R015); `price_source` (`"pool_creator_signed"`); `manifest_version`; and `manifest_core_digest`. The object MUST NOT alias a SPEC-010 canonical id, carry a catalog-verified hash status, or imply global availability. An entry whose bindings are all ineligible is still listed, without `is_ready`-style availability claims.
3. **Chat requests.** A chat request on that pool's authorized route naming a `pool_model_id` is priced under SPEC-005-R015 and routed under SPEC-042-R004/R005. When no member is eligible the existing `pool_no_eligible_member` applies; there is no spill to a catalog model or to global. A request MAY instead name the part of the id before a final `--<build>` suffix (v0.9.92): one of that model's builds serves it, at the price they share (SPEC-042-R015).
4. **Response disclosure.** Every successful coordinator response served for a pool model carries `X-MacProvider-Model-Disclosure: pool_attested_unverified` and `X-MacProvider-Pool-Manifest-Core-Digest` set to the route snapshot's 64-lowercase-hex `manifest_core_digest`, next to the existing `X-MacProvider-Engine` (§5.4.2). The gateway forwards each only when it is byte-exactly that literal or 64 lowercase hex respectively, and drops any other value. The disclosure is committed at the first successful response write, only after actual provider dispatch, using that attempt's immutable route snapshot. A refused response, including a refusal after selection but before the first successful write, carries neither header. A response for any other model never carries either header. Once a successful streaming response is committed, a later stream failure does not retroactively change its headers.
5. **Copy.** Buyer docs MUST say that a pool model's identity and price are signed by the pool creator, that the artifact hash names the bytes the provider's CLI hashed and not proof that the serving process loaded them, and that the network does not verify the model (SPEC-042-R004 administrative trust).

Promotion requires tests for: the default lists and the OpenRouter document excluding pool models; the pool view listing only the selected pool's entries with the exact closed object; an unauthorized, other-pool, or global request for a `pool/...` id answering as an unknown model; both disclosure headers on a successfully served pool-model response with the exact route snapshot digest; their absence on refusals before response commitment and on other models, including stale-selection, failover, and wrong-engine paths; the gateway dropping malformed or refused-response values; and the price fields equalling the SPEC-005-R015 reservation inputs.

#### 5.4.3.1 Source-export authenticity foundation (v0.9.46, #1880)

Pool-model acceptance evidence requires proof from the service that observed
the fact. The envelope and registry contracts in
`schemas/source-authenticated-export-envelope-v1.schema.json` and
`schemas/source-evidence-key-registry-v1.schema.json` define the first
authenticity layer. The authoritative semantic and cryptographic validator is
`scripts/source_authenticated_evidence.py`; JSON Schema validation alone is
insufficient. This layer is private evidence transport, not a new buyer API.

The closed envelope has exactly `schema_version`, `signed`, and `signatures`.
Its version is `macprovider.source-authenticated-export-envelope.v1` and it
contains exactly one Ed25519 signature. The signed body version is
`macprovider.source-authenticated-export.v1`; its exact fields are
`schema_version`, `producer`, `role`, `instance_id`, `source_sha`, `export_id`,
`run_id`, `challenge_nonce`, `generated_at`, `request_scopes`, `snapshot`, and
`records`. Producer is `gateway` or `coordinator`; source identity is a
40-lowercase-hex reviewed commit, export identity is a UUID, the challenge is
32 random bytes encoded as canonical unpadded base64url, and generation time
is UTC with exactly millisecond precision. Request scopes are sorted unique
64-lowercase-hex opaque commitments. Envelope inputs are capped at 2 MiB,
records and request scopes at 1,000 each. Unknown envelope fields, duplicate
JSON keys, floats, unsafe integers, non-ASCII strings and oversized or deeply
nested inputs are rejected. This restricted canonical subset uses compact
sorted UTF-8 JSON and makes no claim of general Unicode/number JCS support.

Each signature object has exactly `algorithm` (`ed25519`), `key_id`,
`signed_sha256`, and `signature`. The digest is SHA-256 of the canonical signed
body. Ed25519 verifies the bytes
`macprovider.source-authenticated-export.v1\n` followed by that body; signing
the digest alone is invalid. The signature is canonical unpadded base64url
encoding exactly 64 bytes. The actual cryptographic domain, caller expectation
and registry permission MUST all be
`macprovider.source-authenticated-export.v1`; a challenge-response key or
caller-selected alias cannot authorize an export.

The reviewed registry is obtained from verifier source, never from the
captured envelope or an operator-provided registry override. Its closed
versioned structure binds each unique key ID to a 32-byte Ed25519 public key,
producer, deployment instance, permitted roles and actual signature domain,
UTC validity/revocation bounds, and explicit reviewed source SHA allowlist.
Duplicate key IDs are invalid. Missing or empty approved registry fails
closed. Key rotation may retain inactive historical public keys; only the
selected signer determines current eligibility, and an expired or revoked
selected signer fails verification. Export generation must fall within that
signer's validity interval. Private source keys are distinct from provider
receipt, payout, and static-feed keys and are never capture inputs.

The trusted caller supplies expected producer, role, deployment instance,
reviewed source commit, run, fresh challenge nonce and verification time. All
must match the signed body and selected registry entry; the body cannot
authorize its own source or key. Generation cannot be in the future or outside
the caller's bounded freshness interval (default 300 seconds). A protected
acceptance consumer must also establish reviewed release/deployment provenance
independently and enforce run/challenge use; the foundation performs no
stateful one-time challenge consumption.

`snapshot` and `records` are opaque canonical objects at this layer. Their
signature does not establish projection completeness, row absence, a refund,
dispatch/finality closure, or correspondence to private request intent. A
future producing-service contract MUST define closed role-specific projections,
authenticated bounded export access, complete authoritative snapshots, actual
accounting joins and privacy-preserving intent verification before acceptance
can consume them. Missing source facts cannot be replaced by an operator's
labels, empty captures or a protected signer's own signature. No producer
endpoint or acceptance integration is enabled by this foundation, and
SPEC-006-R018 remains pending. SPEC-017's blank unserved model rule is
unchanged; raw rejected model/selector/account input MUST NOT be persisted or
published through this envelope as a workaround.

#### 5.4.3.2 Coordinator no-dispatch source exports (v0.9.47, #1880)

The coordinator MAY provide `POST /admin/evidence/source-exports/coordinator-v1`
on its existing private administrative surface, authenticated only by its
operator-only credential. Buyer, provider, gateway-service, portal and creator
credentials MUST NOT authorize export. The surface is disabled by default,
bounded, non-cacheable, and does not broaden public gateway access. Invalid
or unavailable export requests return constant errors without reflecting raw
inputs. The closed request, snapshot and record contracts are
`schemas/coordinator-source-export-request-v1.schema.json`,
`schemas/coordinator-source-snapshot-v1.schema.json`, and
`schemas/coordinator-no-dispatch-record-v1.schema.json`.

The request supplies only a run ID, fresh challenge nonce, and bounded private
lookup scopes binding authenticated account, external request ID, exact
coordinator internal request ID and a stale-request time fence. These lookup
identities are ephemeral administrative input and MUST NOT appear in exported
records, responses, diagnostics or public evidence. Source SHA, instance,
signer identity, registry and its digest, signature domain and source freshness
policy are producer-owned reviewed build/release facts, never request or
reloadable-config selectors. Missing immutable source provenance, fixed
reviewed registry authorization or matching signing material fails closed.
The signer uses §5.4.3.1 unchanged with producer `coordinator` and role
`no_dispatch_refusal`; producer-specific facts belong in its closed snapshot.

This first producer supports only two no-dispatch chat terminals: unknown
unserved model (`model_not_found_no_dispatch`, status 404), and pool
unavailability before provider selection (`pool_unavailable_no_dispatch`,
status 503). Both persist a blank unserved model and the existing constant
failure message under SPEC-017 §5.2b.2. Historical blank `error_code` is not
terminal authority. Raw rejected model, prompt, message, selector, account or
request-identity material MUST NOT be copied into exported evidence. Export
identity uses distinct domain-separated HMAC commitments over unambiguous
length-prefixed private identity tuples; a caller's time fence is excluded
from the source-owned terminal identity.

A `closed_terminal` record requires the request-log row and immutable terminal
closure to be committed atomically, with exactly one matching source request,
no provider assignment and zero route, credit, output and receipt-verdict rows.
A durable database fence MUST prevent subsequent request-scoped settlement
inserts, updates or deletes. Merely observing zero current rows or an export
watermark is insufficient. Export rechecks the exact source row, closure,
active fence and zero settlement facts in one consistent source read
transaction. Ambiguous, stale, missing, unclosed, changed or unavailable scopes
fail the whole export; this version signs no partial or synthetic empty proof.
Optional evidence failure MUST NOT manufacture a closure or change buyer
accounting behavior.

Every record is strictly schema-validated and binds the matching constant
terminal kind/status, redaction facts, source-owned opaque identity, zero
settlement facts and closure timestamp. Unknown fields or inconsistent facts
fail validation. The first producer proves only those coordinator facts;
gateway intent, quota/refund, no-forward pre-quota refusals, provider attempts,
retry/failover, `/v1/models`, pool approval and acceptance finality remain
separate source obligations. No protected acceptance integration or conformance
promotion follows from a producer signature alone; SPEC-006-R018 stays pending
until the complete joined, released and signed journey passes.

#### 5.4.4 Buyer privacy mode (v0.9.51, SPEC-006-R019, #1355)

**SPEC-006-R019 — Buyer privacy mode.** A buyer MAY state the privacy boundary
a chat request requires with the request header `X-MacProvider-Privacy-Mode`.
It applies to `POST /v1/chat/completions` and to the `/v1/responses` and
`/v1/messages` facades that share its dispatch path. Like the engine and pool
selectors it is a control-plane header, never a body field. The mode maps
onto existing paths only; it adds no new privacy mechanism.

The vocabulary is closed. After trimming surrounding ASCII whitespace, the
value MUST byte-exactly equal one of the modes below. An unknown value, another
case, an empty value, or more than one value MUST be rejected before quota
reservation and dispatch with HTTP 400, `type: "invalid_request_error"`,
`code: "invalid_privacy_mode"`.

| Mode | Maps onto | Unsatisfied request |
|---|---|---|
| `pool` (default when absent, unless account has `privacy_required`) | Today's routing, unchanged. For accounts with `privacy_required` enabled, an absent header is treated as privacy-class required, and an explicit `pool` header is refused with 400 `privacy_mode_unsatisfied`. | Account has `privacy_required`: 400 `privacy_mode_unsatisfied`. Otherwise never. |
| `relay_blind_required` | The SPEC-049 privacy-class envelope layered on SPEC-041 in `required` mode. Once SPEC-049 privacy class is enabled, plain SPEC-041 envelopes without the privacy-class marker are refused (responses would otherwise be visible to relays). Every SPEC-041/SPEC-049 rule and failure still applies; no-provider outcomes stay fail closed. A SPEC-049 privacy-class envelope MAY carry an authorized Trusted Pool selection (SPEC-049-R032). | A plaintext body, a plain SPEC-041 envelope without the SPEC-049 privacy-class marker when privacy class is enabled, or a Trusted Pool selection on a request without the SPEC-049 privacy-class marker: 400 `privacy_mode_unsatisfied`. The request is never served as plaintext. |
| `owned_provider` | The authorized Trusted Pool selection of SPEC-042-R002/R010 (`X-MacProvider-Pool-Select`), routed only to that pool's members with no spill to the network. A SPEC-049 privacy-class envelope with that selection satisfies it too (SPEC-049-R032). For accounts with `privacy_required` enabled, plaintext `owned_provider` requests are refused with 400 `privacy_mode_unsatisfied`. | No pool selection (or plaintext body on a `privacy_required` account): 400 `privacy_mode_unsatisfied`. An unauthorized or unknown pool keeps the existing generic `pool_unavailable`. |

Both new codes are `retryable: false`. The mode is resolved before the
relay-blind gate, and the pool selection is still resolved before any pool
error, so `privacy_mode_unsatisfied` reveals nothing about any pool.
Pool-scoped relay-blind privacy is defined only for the SPEC-049 privacy
class (SPEC-049-R032, v0.9.56); a plain SPEC-041 envelope with a pool
selection still fails closed.

**Disclosure.** A response the gateway writes after the mode is resolved
carries `X-MacProvider-Privacy-Mode` set to the effective mode and
`X-MacProvider-Privacy-Mode-Disclosure` set to that mode's fixed string. The
effective mode is `relay_blind_required` for a relay-blind envelope,
including a pool-scoped privacy-class envelope, `owned_provider` for a
resolved Trusted Pool selection on a plaintext request, and `pool` otherwise,
whatever the buyer requested. The strings MUST be exactly:

| Effective mode | `X-MacProvider-Privacy-Mode-Disclosure` |
|---|---|
| `pool` | `content_visible_to_serving_provider_and_network_relays; no_confidentiality_claim` |
| `relay_blind_required` | `content_hidden_from_network_relays; serving_provider_runtime_reads_plaintext; metadata_visible_to_relays` |
| `owned_provider` | `served_only_by_selected_trusted_pool_members; content_visible_to_serving_member_and_network_relays` |
| `relay_blind_required`, pool-scoped privacy class (SPEC-049-R032) | `content_hidden_from_network_relays_and_pool_surfaces; served_only_by_selected_trusted_pool_members; serving_member_runtime_reads_plaintext; metadata_visible_to_relays` |

They never claim hardware isolation, attestation, end-to-end encryption that
excludes the provider, or that the buyer owns the serving Mac. The SPEC-049
`usage.macprovider.privacy` disclosure remains the authoritative statement for
privacy-class responses. Upstream values of either header are dropped. The
`invalid_privacy_mode` and `privacy_mode_unsatisfied` refusals carry neither
header, because no mode was served.

**Operator visibility.** For a plaintext route the gateway sends the effective
mode upstream as `X-MacProvider-Internal-Privacy-Mode` under the gateway
service-token bearer (existing internal-header rule). The coordinator accepts
only the three values, ignores any other, and records it as `privacy_mode` on
the SPEC-002-R007 `route_trace` line. It never changes coordinator routing.

**SPEC-006-R020 — Route trace forwarding.** The gateway MUST forward the
coordinator's `X-MacProvider-Route-Trace` header (SPEC-002-R007) to the buyer
only when its value byte-exactly matches the SPEC-002-R007 grammar, and drop
any other value. It applies to responses the gateway relays from the
coordinator; an error response the gateway writes itself (for example a
transformed provider error) may omit it. The header carries classes only
(phase, basis, evidence freshness, engine family, latency class); it never
names a provider, session, host or measured number. Browser CORS responses
allow the `X-MacProvider-Privacy-Mode` request header and expose
`X-MacProvider-Privacy-Mode`, `X-MacProvider-Privacy-Mode-Disclosure` and
`X-MacProvider-Route-Trace`, and their `SPEC-006-R038` `X-Malibu-*` aliases. Buyer docs MUST describe it as an explanation of the
routing choice, not a performance guarantee.

### 5.5 `GET /v1/usage`

`GET /v1/usage` returns account usage and quota state.

Authentication:

- Bearer token required.

Request query parameters:

- `window` MAY be `today`, `7d`, or `30d`.
- Missing `window` defaults to `today`.

Response shape:

```json
{
  "account_id": "acct_public_...",
  "billing_class": "donation",
  "window": "today",
  "window_start": "2026-05-28T00:00:00Z",
  "quota": {
    "window_date": "2026-05-28",
    "daily_tokens_limit": 100000,
    "daily_tokens_used": 12000,
    "daily_tokens_reserved": 0,
    "daily_tokens_remaining": 88000,
    "resets_at": "2026-05-29T00:00:00Z",
    "concurrency_limit": 2,
    "request_rate_per_second": 2
  },
  "keys": [
    {
      "key_id": "key_...",
      "prefix": "mp_abcd12345",
      "created_at": "2026-05-28T00:00:00Z",
      "status": "active"
    }
  ],
  "models": [
    {
      "model": "mlx-community/Qwen2.5-7B-Instruct-4bit",
      "requests": 4,
      "failed_requests": 1,
      "prompt_tokens": 1000,
      "cached_prompt_tokens": 400,
      "completion_tokens": 600,
      "total_tokens": 1600
    }
  ],
  "recent_requests": [
    {
      "created_at": "2026-05-28T02:00:00Z",
      "model": "mlx-community/Qwen2.5-7B-Instruct-4bit",
      "stream": true,
      "prompt_tokens": 250,
      "cached_prompt_tokens": 100,
      "completion_tokens": 150,
      "result": "success",
      "failure_reason": "",
      "total_latency_ms": 1800
    }
  ],
  "timeseries": [
    {
      "bucket_start": "2026-05-28T02:00:00Z",
      "requests": 1,
      "failed_requests": 0,
      "prompt_tokens": 250,
      "cached_prompt_tokens": 100,
      "completion_tokens": 150,
      "total_tokens": 400,
      "models": [
        {
          "model": "mlx-community/Qwen2.5-7B-Instruct-4bit",
          "requests": 1,
          "failed_requests": 0,
          "prompt_tokens": 250,
          "cached_prompt_tokens": 100,
          "completion_tokens": 150,
          "total_tokens": 400
        }
      ]
    }
  ],
  "rating": {
    "latest": 3,
    "updated_at": "2026-05-28T02:10:00Z"
  },
  "settlement_disclosure": {
    "included_paid_entrypoints": ["POST /v1/chat/completions"],
    "excluded_paid_entrypoints": [
      "legacy direct provider tunnels and the coordinator buyer listener that bypass the gateway paid ledger, unless those paths are separately disabled or migrated behind the gateway paid ledger"
    ],
    "model_identity": "/v1/models distinguishes provider-reported model IDs from catalog-known hash status and settlement-enforced receipt matching. Settlement enforcement applies only to included paid entrypoints in enforce mode after a receipt matches the route-time catalog snapshot; excluded legacy/direct paths are described separately.",
    "model_identity_caveat": "Verified model settlement means the provider-reported request-start model hash matched the route-time catalog snapshot and settlement receipt. It does not provide hardware attestation, runtime binary attestation, private prompts, malicious-output prevention, or detection of a provider falsifying its own loaded-model hash measurement.",
    "settlement_integrity": {
      "schema_version": "buyer_settlement_integrity_disclosure_v1",
      "receipt_binding": "Settlement-integrity labels are receipt-bound for covered paid entrypoints while verified-model settlement is in enforce mode: a settlement-capable receipt must match the route-time catalog snapshot before buyer debit or provider settlement can finalize. In observe mode, this label is disclosure-only and does not change buyer debit or provider payout.",
      "compute_integrity": "Compute integrity is a sampled, overt distribution-drift gate with observe, warn-only, and enforce-mode logic; buyer-visible compute-integrity settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available.",
      "claim_limit": "Do not describe settlement-integrity labels as proof of honest computation, hardware integrity, binary integrity, private inference, or malicious-provider resistance."
    },
    "observe_mode": "Observe mode may record receipt and model-hash diagnostics, but it cannot claim verified model integrity and it does not change buyer debit or provider payout.",
    "enforce_mode": "Enforce mode may settle only covered paid entrypoints listed in this disclosure whose settlement-capable receipt reaches verified finality; mixed pools are not described as fully verified.",
    "pending_reservation": "Pending means quota or balance can remain reserved while receipt verification is incomplete. Non-verified terminal outcomes release or refund that reservation.",
    "outcomes": {
      "pending": "pending: receipt verification is still incomplete and the reservation is not final usage.",
      "verified": "verified: a settlement-capable receipt matched the route-time catalog snapshot and can finalize buyer debit and provider settlement.",
      "quarantined": "quarantined: not charged because model-integrity or receipt verification failed; this is not labeled as buyer fault.",
      "zero_settled": "zero_settled: not charged because no billable verified work was produced; this is not labeled as buyer fault."
    },
    "partial_charge": "Buyer cancel, gateway timeout, provider error, or upstream disconnect can create a partial charge only when a settlement-capable receipt binds the delivered output prefix and partial usage.",
    "streaming_failover": "Streaming failover is transparent only before response bytes are committed. After the first buyer-visible SSE event, a provider disconnect terminates the stream with provider_disconnected and the buyer may retry as a new request. That retry is a separate billable request with its own reservation and settlement; cross-request overlapping output is not deduplicated. Settlement remains limited to delivered, receipt-verified output prefixes and must not double-charge overlapping output if a future resume or failover protocol spans multiple provider attempts; verified here means receipt-bound under the provider-reported-hash caveat above.",
    "buyer_receipt_status": "Buyer receipt and status surfaces expose pending, verified, quarantined, and zero_settled labels without raw prompts or raw outputs."
  }
}
```

The response MUST NOT include the full API key.

The response MAY include a key prefix for identification.

Implemented fields (v0.9.83). `window` echoes the resolved window and
`window_start` its RFC 3339 start: the UTC day for `today`, else 7 or 30 days
back, clamped to the oldest demand row the gateway keeps (`storage.demand_retention_hours`, default 24 hours).
`billing_class` is `donation` for public accounts (SPEC-005 D1) and
`wholesale_postpaid` for wholesale accounts (D1a) and `prepaid` for accounts
issued by SPEC-052-R005. `quota` carries
`daily_tokens_limit` (the limit chat admission enforces for this account),
`daily_tokens_used`, `daily_tokens_reserved`, `daily_tokens_remaining`,
`window_date`, `resets_at`, `concurrency_limit` and `request_rate_per_second`.
`keys` lists each key's `key_id`, `prefix` (its visible first characters, the
`key_prefix` key creation returns), `status`, `created_at` and, once revoked,
`revoked_at`. `models` has one entry per requested model in the window
(`model`, `requests`, `failed_requests` counting `failure` and `timeout` rows,
`prompt_tokens`, `cached_prompt_tokens`, `completion_tokens`, `total_tokens`),
from the caller's own demand rows. `recent_requests` lists the caller's newest
20 demand rows within the raw demand retention (`storage.demand_retention_hours`, default 24 hours), newest first, each with `created_at`,
`model`, `stream`, `prompt_tokens`, `cached_prompt_tokens`,
`completion_tokens`, `result` (`success`, `failure`, `cancellation`,
`timeout`), `failure_reason` and `total_latency_ms`. `timeseries` returns dense
full-window aggregated buckets (hourly UTC for `today`, daily UTC for `7d` and
`30d`, clamped to that retention window), each with `bucket_start`,
`requests`, `failed_requests`, `prompt_tokens`, `cached_prompt_tokens`,
`completion_tokens`, `total_tokens`, and per-bucket `models` breakdown. `failure_reason` is the
coarse §R028 demand vocabulary, empty on success; each value groups related
causes: `all_providers_busy` covers no Mac serving the model, every Mac busy
and any other unclassified 429 or 503; `tenant_concurrency_limited` covers the
concurrency and request-rate limits; `quota_exhausted` covers the daily token
quota and a spent stake allowance with overage off (SPEC-050-R007);
`unsupported_context` covers a prompt or requested output past the model's
limits; `unsupported_tools` covers tools and structured output;
`upstream_provider_failure` covers coordinator and serving-Mac failures. Neither list carries prompt or output text, a request id, a provider,
pool or routing label, or another account's rows. Relay-blind and
privacy-class requests write no demand row and are absent. `models` and
`recent_requests` are best-effort telemetry: a slow or failed read returns
them empty with the quota intact, and they need not sum to the quota. Reads
are capped per account at a burst of 30 refilling at 30 a minute (429
`usage_rate_limited`, retryable, with `Retry-After`). A wholesale account's
`daily_tokens_limit` is the sentinel 4611686018427387904 (2^62): no daily cap.

The endpoint MUST provide enough data for the console to show usage, remaining quota, key status, and rating widget state.

The response MUST include `settlement_disclosure` when SPEC-022 settlement
labels or reservations are exposed. That disclosure MUST explain pending
verification reservations, non-verified reservation release/refund behavior,
and the provider-reported-hash caveat without exposing raw prompts or raw
outputs.

### 5.5.1 `GET /v1/receipts/{request_id}`

`GET /v1/receipts/{request_id}` returns a metadata-only view of settlement
receipts for one buyer request (SPEC-022-R006 / SPEC-015 Q5 option (b)).

This surface is honest about persistence: the coordinator does not retain
raw signed v0.4 wire envelopes after ingest. The response is not a
re-download of the provider receipt and MUST NOT be described as signed
proof.

Authentication:

- Bearer API key for the owning `account_id`, or the operator key.
- Wallet-session bearers MAY retrieve for the session account.
- Demo tokens MUST return HTTP 403 `demo_receipt_forbidden`.
- Unauthenticated requests MUST return HTTP 401.

Authorization and lookup:

- The `{request_id}` path parameter is the buyer-visible request id
  (`X-Request-ID` / coordinator `external_request_id` or `request_id`).
- An authenticated caller whose account does not own the request MUST
  receive HTTP 403 `receipt_forbidden`.
- An unknown id MUST receive HTTP 404. Do not leak existence to
  unauthenticated callers (401 first).
- Pending and quarantined attempts MUST be visible to the owning buyer
  (`pending_quarantined_visible: true`). Empty `attempts` is a valid 200
  when the request is owned but no settlement-verdict row exists yet.

Retention:

- The metadata view is available for as long as a coordinator
  `request_log` ownership row exists for the request. Verdict fields are
  present only while the matching `settlement_receipt_verdicts` row
  exists. There is no separate receipt-blob TTL.

Rate limits and idempotency:

- The endpoint is subject to `kill_switch.all_public_api` like other
  public `/v1/*` routes.
- Responses MUST send `Cache-Control: no-store` (and `Vary` on
  `Authorization`, `X-Api-Key`, and `X-Demo-Token`) so intermediaries
  cannot reuse another account's metadata view.
- There is no extra receipt-specific quota in v0.9.19; authenticated
  retrieval follows the same abuse posture as `GET /v1/usage`.
- GET is read-only and idempotent: repeating the same authorized request
  returns the same metadata view or 404 if the ownership row is gone.

Response shape:

```json
{
  "schema_version": "macprovider.buyer-receipt-view.v1",
  "request_id": "11111111-1111-4111-8111-111111111111",
  "surface": "metadata",
  "pending_quarantined_visible": true,
  "attempts": [
    {
      "attempt_n": 0,
      "settlement_outcome": "pending",
      "receipt_result": "inconclusive",
      "closed": false,
      "prompt_hash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "output_hash": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    }
  ]
}
```

The response MUST NOT include raw prompts, raw outputs, bearer tokens,
private keys, or `X-MacProvider-Receipt` wire envelopes. Hash fields MAY
be present. `surface` MUST be `metadata`.

For gateway-metered routed backend charges recorded in `routed_billing_charges`
without a coordinator `request_log` row, `GET /v1/receipts/{request_id}` returns
HTTP 200 with `"surface": "metadata"`, `"receipt": "none"`, and one attempt entry
carrying `"settlement_outcome": "gateway_metered"` and `"settlement_source":
"gateway_metered"`, subject to the same owner authorization and 401/403/404 rules.

### 5.5.2 `GET /v1/activity`

`SPEC-006-R034`. `GET /v1/activity` lists the caller's own requests, newest
first, for debugging: what ran, how fast, what it cost and why it failed. It
is a metadata view.

Scope: every buyer request, in three lanes:

- fleet requests, the ones the coordinator records in `request_log`;
- routed requests, the ones the gateway sends to a router backend
  (including TEE), from their settled `routed_billing_charges` line items;
- image and video jobs, from their settled `media_billing_charges` line
  items.

A routed or media request is listed once it has settled; one still running
is not listed yet, and one refused before its hold was admitted (for
example an insufficient balance, an unpriced model or a spent key budget)
is never listed. It MUST NOT return any prompt, completion, request or
response header, tool call or tool result, buyer IP, provider id,
provider-assigned id, pool id, supplier or upstream name, route host, rate
card, or raw error text or settle reason.

Authentication:

- Bearer token required. The account read is the one the token belongs to;
  no parameter or header names another account.
- A key with a spending budget that cannot manage the account's keys
  (`current_key_locked` in `GET /v1/keys`, SPEC-052-R006) reads only its own
  requests: its reads are scoped to its own `key_id`, and a `key_id` naming
  another key is `403` `key_budget_locked`. When budgets exist but cannot be
  read the request fails closed with `503` `activity_unavailable`.

Request query parameters (each at most once):

- `limit`: integer 1 to 100, default 25.
- `cursor`: the `next_cursor` of a previous page, opaque. It is sealed and
  bound to the account that received it: it names a position in each lane
  and the walk's window start, grants no access, reveals nothing, and is `400`
  `invalid_cursor` when edited, sent by another account, issued before a
  gateway service token rotation, or when the walk's window start is more
  than 31 days old or more than a day older than the `request_log`
  retention.
- `key_id`: a key id or the visible `key_prefix` of one of the caller's keys.
  A value matching none of them matches no request. A prefix shared by more
  than one key is `400` `ambiguous_key_id`.
- `model`: a model id; matches requests whose model is the same model under
  the canonical model equivalence (aliases, `malibu/` spelling and public
  model IDs included). A filter that would match more spellings than the
  read bounds allow fails with `503` `activity_unavailable`; it never
  returns a partial match.
- `status`: `all` (default), `ok` or `error`.
- `window`: `24h` (default), `7d` or `30d`.

Invalid values are `400` with `invalid_limit`, `invalid_cursor`,
`invalid_key_id`, `invalid_model`, `invalid_status` or `invalid_window`.
Reads are capped at 30 a minute per account (`429`
`activity_rate_limited`).

Response shape:

```json
{
  "object": "list",
  "window": "7d",
  "window_start": "2026-12-05T12:00:00Z",
  "data": [
    {
      "request_id": "req_...",
      "created_at": "2026-12-12T11:00:00Z",
      "kind": "text",
      "model": "glm-5.3-flash",
      "key_id": "key_...",
      "key_prefix": "mp_live_ab12",
      "ttft_ms": 211,
      "total_latency_ms": 1234,
      "decode_tok_per_s": 125.0,
      "prompt_tokens": 2000,
      "cached_prompt_tokens": 1000,
      "completion_tokens": 500,
      "cost_usd_micros": 2750,
      "cache_savings_usd_micros": 750,
      "status": "ok",
      "http_status": 200,
      "failure_reason": null,
      "billing_mode": null
    }
  ],
  "has_more": true,
  "next_cursor": "q7Vd..."
}
```

Rows:

- One row per logical request. A logical request is the `X-Request-ID` the
  gateway returned for it, and `request_id` is that value, so a row matches
  the response the buyer got; a pinned retry shows once. The row is the
  request's latest attempt that reached a provider, or its latest attempt
  when none did: an attempt that did no provider work (an idempotent
  replay's `409`, an admission refusal) never hides one that ran.
  A request is in a window when that shown attempt started in it.
- Order: newest recorded first. A request is recorded when it ends (a
  routed or media request when it settles), and each lane is read in the
  order its requests were recorded; the lanes are merged on when each
  request ended (a fleet request's start plus its total latency, a routed
  or media request's settlement), a tie going to fleet, then routed, then
  media. `created_at` is the request's start, so it can be out of order
  between rows: a long request is listed by when it ended.
- A walk is a snapshot: its first page fixes the newest row of each lane,
  so a request recorded after the first page appears in no page of that
  walk (a new walk lists it), and a row written mid-walk (a retry of a
  request the walk has not reached yet) never hides one the walk lists.
  Pages never repeat a row and never skip one, and a walk at any `limit`
  lists the same rows in the same order as one page holding them all.
- `kind` is `text` for fleet and routed chat requests, `image` or `video`
  for media jobs.
- `billing_mode` is `"payg_overflow"` for an Unlimited Plan request that
  busy plan slots or slow-lane pacing moved to PAYG billing because the
  account opted in (SPEC-005 Appendix I.17), else `null` (v0.9.208).
- A failed fleet attempt that reached no provider and spilled over to the
  routed lane under the same `X-Request-ID` is listed once, as its routed
  row: the fleet attempt is hidden when the routed row is the account's, in
  the walk's snapshot and window, and (under a `model` filter) of a
  matching model. The `key_id` and `status` filters then apply to the
  routed row alone, so under `status=error` a request that failed on the
  fleet but succeeded on the routed lane is not listed. A page can
  therefore hold fewer than `limit` rows while `has_more` is true.
- `model` is the canonical public model ID when one is registered, else the
  model as the request named it. It is `null` when the request recorded no
  model (an unknown model is recorded blank) or a value outside the model
  alphabet; such a row is still listed.
- `key_id` and `key_prefix` are set when the request was attributed to one
  of the caller's keys (prepaid key attribution, SPEC-052-R006; a media
  job's key is recorded on its hold), else `null`. An allowance-funded
  routed request has no key attribution, so a `key_id` filter or a
  budget-locked key does not list it.
  The key itself and its hash are never returned.
- `ttft_ms`, `decode_tok_per_s` and the token counts are `null` when
  unknown. `decode_tok_per_s` is completion tokens over decode time. Routed
  and media rows have no `ttft_ms` or `decode_tok_per_s`; media rows have no
  token counts. A routed or media row's `total_latency_ms` runs from
  admission to settlement.
- `cost_usd_micros` is the exact amount charged to the prepaid balance for
  the request, in credits (1 credit = 1e-6 USDC): its charged prepaid hold,
  promo and USDC parts together. `null` while the hold is open (including a
  hold a retry reopened), and for requests no prepaid hold paid (allowance or
  plan funded). For a routed or media row it is the line item's charge
  (`gross_credits`, promo and USDC parts together, the amount billing
  conservation settled) when prepaid funded, `0` for a media job that failed,
  was cancelled or timed out (its hold was refunded in full), and `null` when
  allowance funded.
- `cache_savings_usd_micros` is what the cached prompt tokens saved against
  the uncached prompt rate, summed over the request's payable attempts, each
  priced with the config-snapshot rates frozen with it and the charge
  formula. An attempt counts only when that recomputation reproduces the
  amount the ledger recorded for it. `null` when any payable attempt with
  cached tokens cannot be priced that way (not yet in the ledger, a pool
  model, a missing or unreadable snapshot, or rates or amounts that disagree
  with the ledger). It is reported whatever paid for the request. For a
  routed row it is the line item's charge recomputed with every prompt token
  at the uncached rate, minus the charge: the routed charge formula with the
  rates and multiplier frozen on the line item, video-input credits added
  and capped at the hold's bound as settlement caps them. `null` when that
  formula does not reproduce the recorded charge (a bound settlement, a
  restatement). Always `null` for media rows.
- `status` is `ok` for a 2xx request that recorded no error, else `error`.
  A routed row is `ok` when it settled as completed (with or without
  reported usage); a media row is `ok` when the job succeeded.
- `http_status` is the fleet request's response status; `null` for routed
  and media rows, which record none.
- `failure_reason` is `null` for `ok`. For `error` it is the recorded error
  code when that code is a registered buyer-visible code (§5.2), else
  `request_failed`. A routed or media failure is reported as
  `request_canceled` (client disconnect, cancelled job), `provider_timeout`
  (upstream timeout, timed-out job), `provider_error` (another upstream
  failure) or `request_failed`; the settle reason itself is never returned.
- Relay-blind requests are not listed.

Window:

- `window_start` is where the read actually started: `window` back from now,
  moved forward to the coordinator's `request_log` retention
  (`storage.request_log_retention_days`, 14 by default; SPEC-005 §2.1b). A
  `30d` window on a 14-day deployment therefore starts 14 days back. The
  same start applies to every lane. A routed or media request is in a window
  when its hold was admitted in it.
- A walk keeps its first page's window: a page read with a cursor uses the
  window start the cursor carries, whatever `window` it names, so a later
  page never drops a row because the window's lower bound moved meanwhile.

Gateway to coordinator:

- The gateway reads `GET /internal/activity/requests` on the coordinator
  buyer listener with the gateway service token and the caller's validated
  account in `X-MacProvider-Activity-Account-ID`. Query: `since`, `limit`,
  `status` and, when set, `cursor`, the resolved `key_id` and `model`. The
  coordinator rejects unknown or repeated parameters.
- The coordinator mounts the route only when it requires gateway context
  (`coordinator.require_gateway_context`), so every `request_log` account
  id it reads was set by the gateway.
- The coordinator reads through its read-only database handle, bounds each
  read to 3 seconds, allows at most 2 reads in flight across all accounts
  and 1 per account (a read past either is `503` at once), and filters
  every query by the account.
- The gateway builds each public row from an explicit field list; a field
  the coordinator adds is not passed on without a change here. It checks
  every row first: a well-formed request id, time and status, `kind` one of
  `text`, `image` or `video` (a row without `kind`, from a coordinator that
  predates it, is a fleet `text` row and must carry its `http_status`),
  `http_status` `null` or 100 to 599, no negative number, and under a key filter (including a budget-locked key's) only
  rows of that key; a missing or unusual model is shown as `null`, not
  refused. A cursor the coordinator refuses is passed on as `400`
  `invalid_cursor`. Any other failure of the coordinator, or an answer that
  is malformed, fails those checks or is longer than asked, is `503`
  `activity_unavailable`.
- `coordinator migrate-indexes` builds the read index
  `idx_request_log_account_id` on `request_log(account_id, id DESC) WHERE
  account_id IS NOT NULL`, reported by `migrate-indexes --check` as the
  `account_id_order` key (SPEC-002 v1.6.49). The read stays correct without
  it, only slower. Its first build holds the database writer lock, so it is
  made on the full-restart path or under a brief buyer hold, not under live
  zero-downtime traffic (SPEC-002 v1.6.49).
- The routed lane reads `routed_billing_charges` through the index
  `idx_routed_charges_account_id` on `(account_id, charge_id)`, created with
  the routed billing schema at coordinator start (the media lane's
  `idx_media_charges_account_id` already exists). Its first build holds the
  database writer lock for the time it takes to index the table, so the
  coordinator version that adds it is deployed on the full-restart path or
  under a brief buyer hold, not under live zero-downtime traffic; time the
  build on a copy of the live database before the release. Each lane read
  is bounded below by the lowest line item of the window's days, read on
  the `(account_id, funding, day)` index (pinned with `INDEXED BY`; the
  coordinator keeps no planner statistics), so it never walks the
  account's older history.
- Each page is read in one read-only transaction, so every lane, lookup
  and snapshot of the page sees the same database state.

### 5.6 `GET /v1/status`

`GET /v1/status` returns buyer-safe network status.

Authentication:

- SHOULD be public.

Response shape:

```json
{
  "status": "up",
  "degraded": false,
  "coordinator": {
    "status": "up",
    "checked_at": "2026-05-28T00:00:00Z"
  },
  "pool": {
    "total_providers": 4,
    "ready": 3,
    "busy": 0,
    "degraded": 0,
    "draining": 0,
    "unavailable": 1
  },
  "models": [
    {
      "id": "mlx-community/Qwen2.5-7B-Instruct-4bit",
      "provider_count": 2,
      "ready_provider_count": 2,
      "total_slots": 3,
      "slots_free": 2,
      "max_context_tokens": 8192,
      "degraded": false,
      "available": true,
      "availability": "available"
    }
  ],
  "auth": {
    "github": true,
    "google": false
  }
}
```

`auth` reports which OAuth sign-in rails are enabled on the gateway so front doors only render active sign-in buttons.

Allowed top-level `status` values:

- `up`
- `degraded`
- `idle`
- `down`

`down` is reserved for coordinator/control-plane unreachability: `/poolz` is unreachable, returns a non-2xx response, or cannot be decoded. A reachable coordinator with zero ready providers MUST NOT produce `down`.

A provider is **in service** as SPEC-002 v1.6.35 FR-B1 defines it: in state `ready` or `busy` and reported `in_service` on `/poolz` (routing-eligible, or blocked only by capacity: every slot in flight, or a thermal or queue-full hold). Against a coordinator without `in_service` the gateway uses `serving_eligible`, then `routing_eligible`. A summary-only `/poolz` reply uses `summary.in_service` (v0.9.80).

`idle` means the coordinator is reachable but no provider is in service. This is a normal sleep-tolerant capacity state and MUST be rendered by front doors as non-alarming "no providers awake right now" copy.

`degraded` means the coordinator is reachable and at least one provider is in service, but providers in service are below the configured threshold. Busy providers are never a reason for `idle` or `degraded`.

`pool` counts every routing-eligible or in-service provider once by state; `ready`, `busy`, `degraded`, `draining` and `unavailable` sum to `total_providers`. A summary-only `/poolz` reply carries only `ready` and `in_service`: `busy` is `in_service` minus `ready` and the rest of `total_providers` is `unavailable`. For per-model `degraded`, a model that has a provider in service also counts its unavailable, draining and degraded rows in its FR-B1 provider total; those rows list no model and add to no exposed count. A model's `slots_free` counts routable rows only, so a held provider's slots are not reported free. `pool.busy` counts state `busy`; `pool.degraded` counts only state `degraded`.

The network-wide degraded flag MUST be true only for the `degraded` status. It MUST be false for `up`, `idle`, and `down`.

Per-model `degraded` is defined normatively in SPEC-002 v1.1.4 § 4, FR-B1. The gateway MUST compute per-model degraded values from `/poolz` aggregation using SPEC-002's rules.

Per-model rows MUST include:

- `ready_provider_count`: ready providers currently serving that model.
- `available`: true only when at least one routing-eligible provider (`ready` or `busy`) has an immediately routable free slot.
- `availability`: one of `available`, `no_awake_provider`, or `no_free_slots`.

A model is listed only while at least one of its providers is routable or in service: against a coordinator that reports `routing_eligible`, a model with no provider in service has no row at all, and `availability: "no_awake_provider"` appears only for rows from a coordinator that omits `routing_eligible`, meaning the model has no provider in service. A model with `availability: "no_free_slots"` has at least one provider in service but no immediate free slot, including a model whose providers are all busy on every slot (v0.9.80); front doors MUST render it as busy, not as warming up or a fault. Front doors MUST use these fields rather than deriving availability from top-level status alone.

Per-model `tool_choice_modes` (v0.9.58, SPEC-006-R021) projects the union
of compatible modes from eligible providers currently serving that model.
Modes use the closed vocabulary `auto`, `none`, `required`, `named`;
`named` describes support for the function object rather than the string
`"named"` as a request value. The internal source is
`tool_selection_capabilities` entries with `model_id`, `runtime`, `modes`,
and `validation:"schema-holdback-v1"`. Only entries matching the serving
model and runtime may add non-auto modes. Unavailable/ineligible providers,
foreign model entries and missing/unknown validation methods MUST NOT raise
the advertised guarantees. A legacy provider contributes only legacy `auto`.
The gateway MUST expose only the per-model aggregate, never these internal
per-provider entries. The projection follows the existing `/poolz` cache
bounds and is not a reservation; support and free capacity may change before
a request is dispatched.

The endpoint MUST NOT expose:

- individual provider hostnames.
- individual provider IDs.
- provider RAM/CPU specs.
- operator identity.
- endpoint URLs.

Gateway-internal coordinator status bridge:

- The gateway MUST source pool status for `/v1/status` by consuming the coordinator's internal `/poolz` endpoint at `http://127.0.0.1:{coordinator_provider_port}/poolz`, typically `:8444`.
- `/poolz` requires the coordinator operator bearer key when `auth.operator_key` is configured.
- This is an internal contract; the gateway MUST NOT proxy raw `/poolz` content to buyers.
- The gateway MUST redact `provider_id`, `assigned_id`, `hostname`, endpoint URLs, per-provider RAM/CPU specs, and operator identity metadata.
- The gateway MAY aggregate counts for ready, degraded, draining, unavailable providers, per-model slot totals, degraded-state booleans, and per-model availability fields.
- Cache TTL for `/poolz` polling is 10 seconds.
- When `/poolz` is not reachable or returns an HTTP error, the gateway MAY keep serving the last good answer for up to 60 seconds from when it was read, and MUST NOT refetch more often than every 2 seconds after a failure. One shared fetch runs at a time, bounded at 10 seconds; a caller with no answer younger than 60 seconds waits for it at most until its own deadline.
- The gateway MUST flush cached `/poolz` data, and return the error, when it has no good answer younger than 60 seconds or when `/poolz` rejects the operator key (`401`/`403`).
- While `coordinator.status` is `up`, `coordinator.checked_at` reports the last successful `/poolz` read.
- SPEC-002 v1.1.4 defines the `/poolz` summary fields consumed by the gateway for these aggregation rules.

### 5.7 `POST /v1/feedback`

`POST /v1/feedback` records authenticated feedback.

Authentication:

- Bearer token required for `request`, `session`, and `account` feedback.
- Demo token required in `X-Demo-Token` for `playground` feedback.
- The gateway SHOULD check bearer auth first, then demo token auth.
- A request with neither valid bearer token nor valid demo token MUST return 401.

Request shape:

```json
{
  "rating": 4,
  "comment": "optional free text",
  "request_id": "optional prior request id",
  "scope": "request"
}
```

Validation:

- `rating` MUST be an integer from 1 through 4.
- `comment` MUST be optional.
- `comment` MUST be length-limited by config, default 2000 bytes.
- `request_id` MUST be optional.
- `request_id` MUST be validated as a bounded safe identifier.
- `scope` MUST be optional and, when present, one of `request`, `session`, `account`, or `playground`.
- `scope` defaults to `request` when `request_id` is present.
- `scope` defaults to `account` when `request_id` is absent.
- `request`, `session`, and `account` feedback MUST require a valid `mp_*` bearer token.
- `playground` feedback MUST require a valid demo token per Section 6.8.

The `comment` field MUST be treated as untrusted input.

Storage writes preserve raw UTF-8 bytes.

Rendering surfaces, including dashboard, console, and admin views, MUST escape HTML entities at output time.

The gateway's JSON responses MUST NOT include pre-rendered HTML for feedback content.

Comments MAY contain newlines; clients rendering as text MUST preserve them.

Idempotency:

- If `request_id` is present, repeated submissions from the same account with the same `request_id` MUST be idempotent.
- Idempotency MUST NOT require updating a hot-path usage event row.

Response shape:

```json
{
  "ok": true,
  "feedback_id": "fb_...",
  "received_at": "2026-05-28T00:00:00Z"
}
```

Storage:

- Feedback MUST be append-only.
- Duplicate idempotent submissions MAY return the original `feedback_id`.
- Playground feedback events MUST store the demo token's IP hash and expire from queryable feedback summaries after 30 days.

### 5.8 OAuth callbacks

`GET /auth/github/callback` handles GitHub OAuth callback.

`GET /auth/email/callback` MAY exist only if email magic link ships in v1.

Callbacks MUST:

- validate `state`.
- generate `state` values with at least 128 bits from a CSPRNG.
- bind `state` to the user's browser session.
- reject callbacks whose `redirect_uri` does not exactly match an allowlisted value.
- exchange provider code server-side.
- create account on first successful identity.
- enforce per-IP signup issuance limit.
- issue one default active API key on signup.
- show the full key once.
- never log the full key.
- never re-display the full key.

The GitHub OAuth app MUST be configured with a strict callback URL allowlist containing only:

```text
https://api.malibu.tech/auth/github/callback
```

Local development MAY use `http://localhost:{port}/auth/github/callback` as a separate OAuth app with its own callback registration.

The callback allowlist MUST be defined in `gateway.yaml` under `auth.oauth.callback_allowlist` and validated at gateway startup.

An empty callback allowlist MUST cause startup failure.

### 5.9 Account UI

The console at `https://malibu.tech/console` is the account UI. The gateway MUST NOT serve an account page. Its API MUST support:

- current account identity.
- default active key shown only at creation.
- key list with prefixes and status.
- key regeneration.
- key revocation.
- usage summary.
- quota remaining.
- rating widget.
- capacity/signup closed banner.

### 5.10 `GET /privacy`

Unauthenticated HTML page. MUST state honestly:

- Ordinary default-mode prompts and completions are plaintext to the gateway and the serving Mac.
- The opt-in SPEC-049 privacy class applies to chat completions only and requires the encrypting reference client. The gateway and coordinator cannot read request or response content, but the provider runtime reads plaintext to infer. Routing requires an enrolled provider with a freshly verified posture reporting an approved signed hardened runtime; the claims and residual risks remain those of SPEC-049, including modified-runtime posture forgery under the default device-bound assurance. Request metadata remains visible to relays.
- There is no zero-data-retention (ZDR) guarantee. `compliance.zdr` on the OpenRouter document is `false`.
- MacProvider does not train foundation models on buyer prompts.
- Request metadata needed for routing, quota, settlement, and D1a wholesale statements is retained for 14 days by default, matching the shipped coordinator `storage.request_log_retention_days` value (SPEC-005 §2.1b). Before an account's rows leave, its successful requests are kept as per-day, per-model request and token totals that D1a statements read; they hold no request id, prompt, or output. If an operator changes that configuration, the public page MUST be updated in the same change.

MUST NOT claim private inference for default mode, provider-blind inference, confidential compute, a hardware enclave, end-to-end encryption that excludes the provider, hardware attestation of provider machines, or a US datacenter region. The limited SPEC-049 privacy-class claims MUST remain distinct from default-mode disclosures.


### 5.11 `/v1/creator/*` self-serve creator proxy (v0.9.48, SPEC-043 0.3.0, #1880)

`/v1/creator/*` is the gateway surface for SPEC-043 self-serve private Trusted Pools. SPEC-043-R001/R005-R008/R010 own the operations and their rules; this section owns only the gateway contract.

1. **Authentication.** Every request MUST carry a valid account API key (§6), validated exactly as for chat. A missing, invalid, or revoked key, or a blocked account, gets the §6 error. Wallet-session bearers and demo tokens are refused with `403 permission_error` before any upstream call.
2. **Principal.** The gateway MUST drop every client-supplied header whose name starts with `X-MacProvider-Creator-` and MUST build a new upstream request that carries only `Content-Type`, `Idempotency-Key`, `X-Request-ID`, the gateway service token (§15 `coordinator.service_token`), and the verified principal: `X-MacProvider-Creator-Account-ID` (the key's account id), `X-MacProvider-Creator-Credential-ID` (the key id), and `X-MacProvider-Creator-GitHub-User-ID` when the account has a linked GitHub identity. No other client header is forwarded.
3. **Mapping.** `/v1/creator/<rest>` maps to the coordinator's `/internal/creator/trust-pools/<rest>` with the same method and query string. Only `GET` and `POST` are proxied. The request body is capped at 64 KiB and the upstream response at 1 MiB. The coordinator's status and JSON body are returned unchanged with `Cache-Control: no-store`. An unreachable coordinator, an oversized response, or an upstream `401` (the coordinator refusing the gateway service token after the caller's key already passed) returns `502 api_error` / `creator_upstream_error`.
4. **Scope.** The surface never selects a pool for chat, never changes quota or billing state, and is not listed in `/v1/models`. Its operations are Agreement acceptance, pool creation and signed-event submission, root-registration nonces, member admission and revocation, buyer grants, restrictive lifecycle, self-serve promotion, pool reads and exports, the owned-provider list, and the earnings read.

### 5.12 `/v1/stake` MALIBU stake allowance (v0.9.51, SPEC-050, #1062)

`GET /v1/stake` and `POST /v1/stake/lock`, `/v1/stake/unlock`,
`/v1/stake/overage` let an account stake MALIBU from providers it owns and see
its daily allowance. SPEC-050-R011 owns the authentication, the forwarded
principal, and the response fields; SPEC-050-R012 owns the disclosure text. The
gateway holds no stake or allowance state.

---

### 5.13 `POST /v1/images/generations`, `POST /v1/images/edits`, `GET /v1/media/charges`

Routed image generation (`SPEC-006-R032`). These routes call only the operator's configured image upstreams. They never reach provider Macs: SPEC-001-R014 still keeps a Mac's local image listener off the gateway.

### 5.14 `/v1/videos`

Asynchronous video generation (`SPEC-006-R033`): create, poll, list, cancel and download jobs on the operator's configured video upstreams, billed per second through the media lane. These routes never reach provider Macs.

### 5.15 `POST /v1/audio/speech`, `POST /v1/audio/transcriptions`, `GET /v1/realtime`

Routed voice (`SPEC-006-R041`) on the operator's configured voice upstreams, billed per character or per second through the media lane. These routes never reach provider Macs.

### 5.16 `/admin/accounts/deletion` permanent account deletion

An owner who cannot use §5.16a asks for deletion by email. An operator checks that the account is theirs and deletes it here (`SPEC-006-R045`). There is no waiting period and no undo. Both routes take the general operator key (SPEC-006-R042) and only `POST`.

1. **Lookup.** `POST /admin/accounts/deletion/lookup` with `{"query"}`, which is an account id, a sign-in email (any case) or a wallet address, matched whole. It returns at most 5 `accounts` (`more: true` when there are others), each with its status, sign-ins, `preview` (SPEC-005 §2.1i; `null` when the coordinator cannot be asked) and the state of a started `deletion`. A sign-in email that was only typed in (`instant_email`, SPEC-006-R031) carries `unverified: true`: it proves nothing about ownership. A seller who signed in with a wallet only (SPEC-056) has no account row; such an account, `seller_wallet_…`, is found by its wallet address or id, and beside an account that signs in with the same wallet. It is a `POST` so that the email stays out of URLs and access logs. For an account with no sign-in the operator needs other proof of ownership: an API key alone is not enough.
2. **Deletion.** `POST /admin/accounts/deletion` with `{"account_id","confirm","note","waive_referral_earnings"}`. `confirm` MUST repeat the account id (`400` `deletion_not_confirmed`). `note` is the operator's reference for the request, at most 200 characters; it is kept for good in the audit event, so a note with an `@` is refused (`400` `invalid_account_deletion`). An unknown account answers `404` `deletion_account_not_found`, a preview with blockers `409` `account_deletion_blocked`, and an unreachable coordinator `503` `account_deletion_unavailable`. Nothing is changed in any of these cases. The gateway adds the blocker `partner_account` for a wholesale account. Referred customers keep earning the owner a commission, so `affiliate_earnings_unpaid` may never clear by itself: with `waive_referral_earnings: true`, which the operator sets only when the owner gave the earnings up in writing, that one blocker is lifted and the amount is recorded in the audit event. An account whose billing side is already closed has no blockers, in the lookup as well.
3. **At once, in one transaction:** the account is blocked, its API keys and wallet sessions are revoked, and pending sign-ins, the email address and support chats written while signed out under a verified address of the account are removed. No request authenticates as the account after that, and an OAuth sign-in to a blocked account returns `?error=account_blocked`.
4. **Then:** the coordinator closes the billing side first (forwarding `wholesale_account` and any audited `waive_referral_max_credits` cap; on `409 account_deletion_blocked`, seller offers/keys are left intact and `waiting_on` records `billing_blocked`), which cancels the subscription, expires unpaid checkouts and refunds a card, Alipay or WeChat Pay payment that still arrives (SPEC-005 §2.1i). Once billing commits, seller offers and seller keys are removed, sticky routing is purged, and the gateway erases the sign-ins, signup IP, key labels, support threads, email log (`payment_email_log.provider_message_id` cleared while keeping idempotency rows), feedback comments, wallet fingerprints and content hash key, and removes the wallet address or fingerprint, device name and network from the payloads of the account's audit events. The answer is `status: "deleted"` with `deletion.completed_at` once every step is done, also at Stripe. Until then it is `"in_progress"`, with `deletion.erased_at` once the personal data here is gone and `deletion.waiting_on` naming the step that is left: `open_dispute` while a card dispute holds the records, `stripe` while the subscription or customer is still there. A worker retries every minute at first and at most every 6 hours later. Repeating the call, also for a finished deletion, runs every step again, the erasure included, and reports the state (and accepts `waive_referral_earnings: true` before erasure to record an `account_deletion_referral_waiver` event). A seller offer or key that a request in flight still wrote is removed again (`403` `seller_account_deleted`). While `seller_marketplace.enabled` is `false`, they are removed from the database it left behind (`seller_marketplace.db_path`, by default `seller-market.db` next to the gateway database), also for accounts deleted before; the file is never created. A deletion waits (`waiting_on: "seller_market"`) while that database cannot be cleaned, but previews and lookups still answer. A marketplace that starts removes those of every deleted account whose billing side is closed before it serves, and stays off if it cannot.
5. **What stays:** the account id with its usage, quota, payment and key-event rows, and audit events without the fields above. The id of a wallet-only seller is made from the wallet address, so its payment records keep that address, and the wallet cannot open a new seller account (`403` `seller_account_deleted`). Everyone else can open a new account, within the sign-in hold of §5.16a.
6. **Restores and failovers.** After restoring a backup the operator MUST delete again the accounts deleted since it was taken, before serving traffic. The same holds when a gateway goes on with databases that miss the last writes: after a promotion without a final sync, a forced demotion or a forced unfence. It may serve by itself then, so the operator does this right after the failover. A planned role switch carries every deletion over. After a restore of the coordinator database alone, repeating the call closes the billing side again.

### 5.16a `/v1/account/deletion` deletion by the owner

An owner deletes their own account in the Console (`SPEC-006-R047`). It is the same deletion as §5.16, items 3 to 6, with the account itself as the audit actor. All routes take an ungated API key of the account; gated app keys (R043) cannot reach them.

1. **Preview.** `GET /v1/account/deletion` returns what is lost, the `blockers`, and `sign_in_methods`: the proofs this account can give (`github`, `google`, `evm`, `solana`, `email`), with `email_hint`, a masked address. `separate_seller_account` tells an owner whose wallet also has a wallet-only seller account (SPEC-056) that is not deleted that this deletion leaves that one open. Requests are limited per key. Blockers are those of §5.16, plus `no_sign_in` for an account without a usable proof (a key only, or an Apple private relay address), and `amount_owed`. Those owners write to support.
2. **Proof.** An API key alone MUST NOT delete an account. The owner signs in again with one of the account's own methods and gets a ticket (`madt_…`), which is stored hashed, is valid for 10 minutes, works once and only for that account:
   - GitHub or Google: `/auth/{provider}/start?action=delete_account`. The callback returns the ticket as `delete_ticket` in the URL fragment. It never creates an account or a key; a sign-in without an account returns `?error=deletion_account_not_found`. Custom-scheme return URLs are refused.
   - Wallet: `POST /v1/account/deletion/wallet/challenge` and `/wallet/verify`. The signed message says that the account will be deleted, and its nonce does not work for a sign-in, nor the reverse. A wallet that is not the account's answers `403` `deletion_wallet_mismatch`.
   - Email: `POST /v1/account/deletion/email/start` with `{}` and `/email/verify` with `{"challenge_id","code"}`. The code goes only to the account's own verified address, shares the send limits of email sign-in with at most 3 an hour and 5 delivered ones in 24 hours for the account, cancels earlier deletion codes, and does not work for a sign-in, nor the reverse.
3. **Deletion.** `POST /v1/account/deletion` with `{"confirm":"DELETE","ticket","shown"}`. `shown` repeats `unspent_balance`, `promo_credit`, `subscription_active` and `subscription_ends_utc` from the preview the owner saw; when the account has more to lose by then, a later end of the paid period included, nothing is deleted and the answer is `409` `account_deletion_changed`. A missing field counts as nothing shown. A missing, used, expired or foreign ticket answers `403` `deletion_sign_in_required`. The ticket is spent in the transaction that blocks the account. `waive_referral_earnings` is an amount string: it lifts `affiliate_earnings_unpaid` only while the unpaid amount is no more than what the owner was shown. The answer is `{"status"}`: `deleted`, `in_progress` (the worker finishes the rest) or `needs_support`, when billing refused after the account was shut. The last stays until billing has closed, also through an outage, and opens one urgent support ticket for staff, who settle the blocker and repeat the deletion (§5.16). A ticket resolved too early is opened again at the next refusal. A key of a deleted account answers `403` `account_deleted` or `account_deletion_needs_support` on these routes; `api_key_revoked` and `account_blocked` there mean that no deletion was started. A request that finds a deletion already started answers with its `status`, and one that cannot tell answers `503` `account_deletion_unknown`.
4. **Sign-in hold.** Deleting and signing up again must not renew free offers. Every deletion, staff ones included, stores a keyed hash of each recoverable sign-in and of the verified email for 30 days. An account opened with one of them in that time has quota class `prepaid`, and promo codes and referral attribution answer `403` `promo_sign_in_held` (`503` when the hold cannot be read). Paid use is not limited. An account opened more than a minute before the deletion is left alone. When the hold ends, the hashes are removed and the account gets its normal quota class.

## 6. Identity and auth

### 6.1 GitHub OAuth

GitHub OAuth is the primary identity method.

The gateway MUST use web-app OAuth credentials, not device-flow credentials.

The gateway MUST create an account on first successful callback.

The gateway MUST bind exactly one account to each GitHub identity.

The account identity key MUST be stable across username changes.

The account record SHOULD store a provider-specific immutable ID, not only username.

The gateway MUST request only the `read:user` and `user:email` GitHub OAuth scopes (v0.9.123; `user:email` lets the gateway read a verified address for the optional quota-refill email). A failure to read `/user/emails` MUST NOT fail the sign-in.

Scopes for repository, organization, gist, or write access MUST NOT be requested.

The OAuth app's registered scope list MUST match this minimum scope set.

The GitHub OAuth app MUST be configured with a strict callback URL allowlist containing only `https://api.malibu.tech/auth/github/callback` for production.

The gateway MUST reject callbacks whose `redirect_uri` does not exactly match an allowlisted value.

Local development MUST use a separate OAuth app when using `http://localhost:{port}/auth/github/callback`.

The allowlist MUST be configured at `auth.oauth.callback_allowlist`, and an empty list MUST fail gateway startup.

A sign-in MUST end at an address in `auth.oauth.return_to_allowlist`. A start without a `return_to` parameter MUST redirect to the console's sign-in, which shows the §12.6 disclosure; an address not in the list MUST be refused. The redirect carries a single-use handoff token, and the API key is created only when that token is exchanged.

### 6.1a Google OAuth

Google OAuth is an optional identity rail, disabled by default (`auth.google_oauth_enabled: false`). When disabled, `GET /auth/google/start` and `GET /auth/google/callback` are unmounted and `GET /v1/status` reports `auth.google: false`.

When enabled:

- Startup validation MUST require non-empty `auth.oauth.google.client_id` and `client_secret`, HTTPS URLs for `authorize_url`, `token_url`, and `userinfo_url`, and a `/auth/google/callback` entry in `auth.oauth.callback_allowlist`. When disabled, `env:` secret resolution MUST be skipped so placeholder configs can boot without credentials.
- `GET /auth/google/start` and `GET /auth/google/callback` MUST isolate session cookies (`mp_google_oauth_session`, `Path: /auth/google`), enforce `/auth/google/callback` path isolation against cross-provider callback/state replay (`400 oauth_callback_not_allowed`), and reject GitHub-only `action=seller_bind` (`400 oauth_action_unknown`).
- The gateway MUST request only `openid email profile` scopes and reject tokens with empty or broader scopes before fetching `/v1/userinfo` (`oauth_scope_forbidden`).
- Accounts MUST be keyed strictly on `(provider="google", provider_user_id)` using Google's immutable OIDC `sub` (`1..255` bytes), provisioning `quota_class: "default"` without auto-merging with GitHub or instant accounts by email. `account_identities.email` MUST be stored or backfilled only when `email_verified` is `true` and the address is deliverable.
- New Google sign-ups MUST be bounded against isolated `signup_google` (per-IP), `signup_google_subnet` (per `/24` IPv4 or `/48` IPv6), and `signup_google_global` buckets configured by `quotas.google_signup_*` (defaults `20`, `40`, `2000`).

### 6.2 Email magic link

Email magic link is secondary.

Email magic link MUST ship only if a practical free tier is available with low operator-onboarding cost.

Acceptable candidate providers include Resend, SendGrid, and Postmark.

If no practical free tier is available for v1, the spec-compliant behavior is:

- ship GitHub OAuth only.
- omit `/auth/email/callback`.
- document email magic link as deferred to v0.2.

### 6.3 Account uniqueness

The gateway MUST enforce one account per identity.

Multiple identities MAY be linked to one account in a later version.

v1 MAY keep GitHub and email accounts separate if identity linking is deferred.

### 6.4 API key shape

API keys MUST start with:

```text
mp_
```

The random portion of every API key MUST contain at least 256 bits of entropy drawn from a cryptographically secure pseudo-random number generator before base64url encoding.

The encoded form MUST preserve at least 256 bits of effective entropy and MUST NOT truncate the random portion.

The fixed `mp_` prefix is in addition to the random portion.

The full key MUST be shown once at issuance.

The full key MUST NOT be logged.

The full key MUST NOT be stored.

The full key MUST NOT be redisplayed.

### 6.5 Key hashing

The server MUST store only a SHA-256 hash or HMAC of the secret.

HMAC is preferred if an operator-managed secret is available.

The hash lookup column MUST be indexed.

The key prefix MAY be stored for UI identification.

### 6.6 Key lifecycle

On signup, the gateway MUST issue one active key by default.

The account MAY have multiple active keys.

Regeneration MUST create a new key.

Key regeneration MUST NOT affect usage history, quota state, or feedback history.

Revocation MUST make the old key unusable.

Revocation MUST take effect within 60 seconds across all gateway components.

Storage-layer revocation MUST be observed by validation immediately on the next request.

Any caches MUST invalidate within 60 seconds.

Multi-instance deployments after the D1 storage migration MUST honor the same bound across all instances.

Revocation MUST NOT reveal the full key.

Key issuance records MUST be immutable.

### 6.6a Device authorization (`SPEC-006-R040`)

RFC 8628 device authorization lets a CLI or agent that cannot open a browser
callback get an API key: the client shows a short code, the buyer approves it
in Console, and the client's next poll receives the key. The flow is behind
`features.device_auth.enabled` (default off); while it is off all four routes
answer 404. Every response carries `Cache-Control: no-store`.

1. `POST /v1/auth/device/start` (no auth). Body `{"client_name", "ref", "intent"}`
   (all optional). `client_name` is 1-64 characters of `a-z 0-9 . _ -` starting
   with a letter or digit, case-folded; default `cli`. `ref` is an optional
   referral slug validated strictly by syntax (no database or coordinator lookup,
   so start cannot enumerate codes): 3-32 characters matching
   `^[a-z0-9][a-z0-9_-]{1,30}[a-z0-9]$` after trimming and ASCII lowercasing,
   with no doubled separators (`--` or `__`) and excluding the canonical
   reserved slug set defined by coordinator `NormalizeReferralCode` (`SPEC-053`);
   invalid or reserved slugs are silently omitted. `intent` is optional
   (`payg`, `plans`, or `unlimited`); invalid values are silently omitted.
   Response 200:
   `device_code` (`mdc_` + 32 random bytes, base64url), `user_code`
   (`XXXX-XXXX`, eight characters drawn uniformly from
   `BCDFGHJKLMNPQRSTVWXZ`), `verification_uri`
   (`features.device_auth.verification_uri`, absolute https, no query),
   `verification_uri_complete` (the same with `?code=<user_code>`, plus
   `&ref=<ref>` and `&intent=<intent>` when valid),
   `expires_in` 600 and `interval` 5. Refusals: 400 `invalid_client_name`;
   429 `rate_limited` with `Retry-After` over `start_per_ip_per_minute` per
   client IP; 503 `device_auth_busy` with `Retry-After: 60` when `max_live`
   unexpired authorizations already exist (nothing is stored). The per-IP limits
   key an IPv4 address or an IPv6 /64; start also has
   `start_per_subnet_per_minute` per IPv4 /24 or IPv6 /48, and a /24 or /48
   may hold at most `max_live_per_subnet` (default 20) live authorizations
   (429 `rate_limited`), so filling `max_live` takes many networks.
2. `POST /v1/auth/device/lookup` (Console bearer). Body `{"user_code"}`,
   matched case-insensitively with dashes and spaces ignored. Returns
   `user_code`, `client_name`, `requested_at`, `requested_from_network`
   (the IPv4 /24 or IPv6 /48 that called start; never the full address) and
   `expires_in` for a live pending authorization. `client_name` is chosen by whoever called start, so the
   Console page shows the time and network and asks the buyer to approve only a
   code they started themselves.
3. `POST /v1/auth/device/approve` (Console bearer). Body
   `{"user_code", "decision": "approve" | "deny"}`. Binds the caller's account
   (which must be active) to a live pending authorization, or denies it, once.
   No key is minted here. Approving needs an unrestricted key, as rotation
   does (`SPEC-052-R006`): a key with a budget, model allowlist, spend alert
   or non-standard default trust tier gets 403 `device_approve_restricted_key`
   (denying stays open to it), and 503 `key_budgets_unavailable` when the
   coordinator cannot say. Approval runs under the account's key-management
   lock. 409 `too_many_api_keys` when the account already holds
   `max_active_keys_per_account` (default 25) active keys. Lookup and approve
   share `decide_per_account_per_minute` per account, and three times that per
   client IP (429 `rate_limited`). Ten wrong, expired or used codes within an
   hour from one account, or fifty well-formed ones from one client (IPv4
   address or IPv6 /64), lock lookup and approve for the rest of that hour
   (429 `device_code_attempts_exceeded` with `Retry-After`). The Console calls
   lookup and approve from the buyer's browser (both routes allow CORS); it
   MUST NOT proxy them through a shared server address. These counters and
   the per-minute limits are kept in each gateway process's memory. An unknown, expired,
   decided or malformed code answers 404 `device_code_not_found`; 400
   `invalid_decision` for any other decision. Audit event
   `device_authorization_decided` records status, client name and the
   approving key ID.
4. `POST /v1/auth/device/poll` (no auth). JSON `{"device_code"}` or the RFC
   form body (`grant_type=urn:ietf:params:oauth:grant-type:device_code`,
   `device_code`). Errors use the RFC 6749 §5.2 shape `{"error": ...}`:
   `authorization_pending` (400, with `interval`); `slow_down` (400, the
   interval grows by 5 s up to 60 s, when a poll arrives more than 1 s before
   the current interval has passed since the previous poll; 429 when the
   client IP exceeds `poll_per_ip_per_minute`); `access_denied` (denied, or
   the approving account is no longer active); `expired_token` (past
   `expires_in`, approved or not); `invalid_request` (no `device_code`);
   `invalid_grant` (malformed, unknown or already collected; answered from a
   read without taking the database write lock); `unsupported_grant_type`.
   More than 12 polls of one live device code per minute answer `slow_down`
   after a plain read, without a database write.
   `access_denied` also covers an approval withdrawn before collection: the
   approving key was revoked or gained a budget, model allowlist, spend alert
   or non-standard trust tier, or the account reached
   `max_active_keys_per_account`. The poll checks the approving key's
   coordinator budget under the same key-management lock as budget changes;
   when it cannot be read it answers `authorization_pending` and mints
   nothing. A key is generated only for an approved authorization. On approval it answers 200
   with `access_token` and `api_key` (the same new key), `token_type:
   Bearer`, `key_id`, `key_prefix` and `client_name`. When coordinator
   `/internal/plans/me` answers within 300 ms (fetched only by the single
   winning poll after releasing the key-management lock and consuming the
   one-time device code, so concurrent polls issue at most one lookup and
   withdrawn approvals issue zero), it also
   includes a best-effort non-PII `account_status` object (`funded`,
   `plan_tier`, `unlimited_active`); `funded` reflects current spendable
   balance (`available_credits > 0`), uncommitted plan deposit credits, or an
   active plan or Unlimited period. Upstream failures omit `account_status` and
   never block key delivery.

Secrets: only the SHA-256 of the device code is stored, and the key is never
stored. The approved poll generates the key and, in one `BEGIN IMMEDIATE`
transaction, re-checks that the authorization is approved and unexpired, that
its account is active, that the approving key is still active with no model
allowlist or non-standard trust tier, and that the account is under its key
limit, inserts the key (with its
`api_key_allowed_models` row, like every key-creation path, and an
`api_key_labels` row naming the client) and deletes the authorization. A device code therefore yields at most one key, however many
polls race; an expired or denied poll also deletes the row. Neither the device
code nor the key appears in logs or audit payloads; audit event
`api_key_minted_via_device` records key ID, key prefix and client name. The
minted key is an ordinary unrestricted account key: `GET /v1/keys` lists it
with `label` set to the client name, and it is revoked like any other (§6.6).
If the key response is lost after the commit, a retried poll gets
`invalid_grant`; the key stays listed and can be revoked. Expired rows are deleted by the start
transaction and by the gateway's periodic auth-state pruner.

### 6.7 Auth failure semantics

Missing bearer token on an authenticated-only endpoint MUST return 401.

Invalid bearer token MUST return 401.

Revoked key MUST return 403.

Blocked account MUST return 403.

Disabled signup does not disable existing keys unless a kill switch says so.

### 6.8 Demo token semantics

`X-Demo-Token` identifies front-door demo sessions.

The demo token MUST NOT be treated as an account key.

Demo tokens MUST use HMAC-SHA256 signatures with an operator secret stored at `auth.demo.signing_secret` in `gateway.yaml`.

Static shared demo secrets are forbidden.

Token format:

```text
{base64url(payload)}.{base64url(hmac)}
```

Payload JSON MUST include:

```json
{"v":2,"sid":"<128-bit hex>","ip":"1.2.3.4","iat":1710000000,"exp":1710086400}
```

(`v: 1` tokens without `sid` remain accepted until expiry.) For IPv6 clients, the `ip` value MAY be the `/64` prefix instead of the full address.

The HMAC MUST be computed over the payload bytes using `auth.demo.signing_secret`.

The gateway MUST issue tokens from:

```text
POST /auth/demo-session
```

`POST /auth/demo-session` MUST also set a `HttpOnly`, `SameSite=Lax`, `Path=/` (and `Secure` on HTTPS public URLs) binding cookie `mp_demo_session` whose HMAC is domain-separated (`demo-cookie-v1:`) and binds the same `sid` and `exp`. Demo-capable endpoints (`/auth/demo-session`, `/v1/chat/completions`, `/v1/models`, `/v1/feedback`) MUST emit `Access-Control-Allow-Credentials: true` for allowlisted origins while `/v1/status` keeps `Access-Control-Allow-Credentials: false`.

`POST /auth/demo-session` MUST be rate-limited per IP, default 10 requests per IP per hour.

The token maximum TTL is 24 hours.

Validation MUST check signature and expiry, and MUST either:
1. Verify a supplied `mp_demo_session` cookie (failing closed with `401 invalid_demo_token` without IP fallback if invalid, expired, or mismatched), accepting across client IP/subnet changes when both token and cookie share the verified `sid`; or
2. When no `mp_demo_session` cookie is present, enforce a `/24` IPv4 or `/64` IPv6 subnet match between the token `ip` and request client IP.

The operator MAY rotate `auth.demo.signing_secret`; existing demo tokens and binding cookies invalidate immediately.

The gateway MUST combine demo token identity with the bound session/IP for quota enforcement.

---

## 7. Quotas and rate limits

### 7.1 Defaults

Default quotas:

- Account daily total tokens: 100,000.
- Demo daily total tokens per IP: 1,000.
- Per-account concurrent requests: 4.
- Per-account request-start rate: 30 requests per second per gateway instance.
- Per-IP signup issuance per day: 3 accounts.
- Authenticated max tokens per request: 32,768.
- Demo max tokens per request: 512 unless configured otherwise.

All defaults MUST be configurable in `gateway.yaml`.

### 7.2 Token accounting

The gateway MUST record prompt tokens, completion tokens, and total tokens when available.

If the provider response lacks usage, the gateway MUST estimate usage deterministically.

The estimation method MUST be documented in implementation notes.

Quota decisions MAY use preflight estimates before forwarding.

Final usage events MUST record whether token counts were provider-reported or gateway-estimated.

Coordinator-side slot queue wait is routing latency, not token usage or provider billable work. If a coordinator waits for an otherwise eligible provider's `slots_free` to recover before dispatch, the wait MAY be recorded for latency diagnostics, but it MUST NOT create buyer debit, provider payout, prompt tokens, completion tokens, or non-zero usage settlement by itself. Expired queued requests that return the §7.8 capacity shed (or its `503` form) remain failed requests under the refund policy below.

Quota enforcement MUST use a reservation ledger to prevent concurrent over-spend.

For each admitted request, the gateway:

1. Reads the account's current daily reservation total via a transactional `SELECT ... FOR UPDATE` or storage-layer equivalent atomic primitive.
2. If `current_reserved + max_tokens_for_request <= daily_quota`, inserts a reservation row keyed by `(account_id, request_id)` and commits.
3. If the request completes, settles the reservation to actual `prompt_tokens + completion_tokens` and writes an immutable usage event.
4. If the request fails, refunds or settles the reservation according to the streaming and upstream-error policy below.

For SQLite v1, the storage-layer equivalent of `SELECT ... FOR UPDATE` MUST be `BEGIN IMMEDIATE` transactions around the reservation check and insert.

Minor overshoot up to `max_tokens_per_request` is acceptable only in the event of system failure between reservation and settlement.

Failed reservations MUST expire and be reclaimed by a reaper job within 24 hours.

(v0.9.74, amended v0.9.103) On startup, before it accepts connections, the gateway MUST expire every active quota reservation without a settlement hold, and every active concurrency reservation, that was created before the process started (compared to the whole second; a row from the start second is left to the reaper) AND is owned by the starting gateway instance. The quota transition MUST be the reaper's: status `expired`, zero settled tokens. Only one process per instance can run, so such a row belongs to an exited process whose stream is gone. The gateway MUST NOT expire another instance's rows at startup, because during a blue/green swap that instance may still be serving them. It MAY expire them, at any age and with the same transition and exemptions, only while it holds that instance's exclusive instance lock, and only after that instance's settlement journal has been re-driven with no effect left pending. Gateways that predate the lock ran as the single-process instance and never took it, so for that instance the lock alone is not proof. The deploy tooling must also have marked it retired after it stopped, and no journal write may have happened after the mark. The first adoption consumes the mark. A gateway that predates instance ownership MUST NOT be started while another instance is running. Rows with a settlement hold stay with the SPEC-022 reconciler. Rows bound to a wallet-session reservation stay with the wallet-session recovery. A failed sweep MUST NOT stop startup; the reaper still reclaims the rows.

For streaming requests (`stream: true`), the gateway MUST reserve `max_tokens` or the configured per-request cap, whichever is smaller, before forwarding.

For both streaming and non-streaming requests, the gateway MUST send that same
resolved completion budget to the coordinator in the gateway-authenticated
`X-MacProvider-Internal-Max-Output-Tokens` header. It MUST NOT synthesize
`max_tokens` in the JSON body: omitted/null remains omitted/null for prompt-hash
canonicalization. The coordinator and provider apply the out-of-band ceiling
before inference as specified by SPEC-001 v1.9.27 and SPEC-002 v1.6.4.

On SSE completion after a provider `[DONE]` chunk, settlement MUST adjust the reservation to actual usage as reported by the provider, subject to the symmetric streaming clamp policy below.

#### 7.2.1 Prompt-token estimates (v0.9.54)

The gateway and coordinator have no tokenizer. Three prompt-token estimates
exist, and they MUST NOT be conflated.

Both class-weighted estimates walk the decoded JSON text of the request body
(every string, object key and scalar literal; no quotes, separators or escape
sequences) and price each character in milli-tokens. A run of ASCII letters and
digits is priced as one unit: a letters-only run costs `ceil(n * 1000 /
letter_divisor)` for its first `long_run` letters plus `ceil(rest * 1000 /
long_divisor)`; a digits-only run costs the digit weight per digit; a run with
both letters and digits (identifiers, hex, base64) costs the mixed weight per
character. Every other character costs its class weight. The sum is rounded up
to whole tokens.

| Class | Upper weight | Central weight |
|---|---:|---:|
| Letters-only run divisor | 2.5 letters per token | 4.5 letters per token |
| Letters beyond the first 12 of a run (upper only) | 1.5 letters per token | n/a |
| Mixed letter-digit run, per character | 1.0 | 0.5 |
| Digit in a digits-only run | 1.2 | 0.9 |
| Space | 0.25 | 0.1 |
| `\n`, `\r`, `\t` | 1.0 | 0.5 |
| Other ASCII (punctuation, controls) | 1.0 | 0.5 |
| 2-byte UTF-8 character | 1.1 | 0.22 |
| 3-byte UTF-8 character | 2.2 | 0.45 |
| 4-byte UTF-8 character | 3.0 | 2.0 |

The weights were calibrated against the Qwen3.6 tokenizer (the OpenRouter
listing model) on 23 corpora: prose, Go, Swift and Python code, JSON, digits,
CSV, hex, base64, random letters, common and rare Chinese, Russian, emoji,
indented code, punctuation, and random Cyrillic, Greek, Arabic, Hangul,
hiragana, Latin-1 and letter-punctuation strings. The upper estimate, taken as
`max(ceil(bytes/4), upper)`, is at or above the tokenizer count on every
corpus: about 1.7-2x on prose, code and JSON, 1.0-1.5x on digits, hex, base64
and random strings, and about 4.5-5x on Chinese and Russian prose, whose holds
grow accordingly. The central estimate is at or below the tokenizer count on
every corpus, and 0.9-1.0x on prose, code, JSON, Chinese and Russian. The
gateway and the coordinator MUST use identical weights; a test fails when the
two copies of the estimator or its golden table differ.

1. **Prompt reservation** (gateway quota hold and usage validation cap;
   coordinator independent bound on a provider's reported `prompt_tokens`):
   `max(ceil(bytes/4), upper estimate) + 64`, the same formula at the gateway
   and the coordinator. A provider-reported count above it is charged at it,
   as before. The reservation is never smaller than the pre-v0.9.54
   `ceil(bytes/4) + 64`.
2. **Context-fit estimate** (coordinator routing and provider preflight): the
   central estimate, minimum 1, or `floor(bytes/4)` when the body is not valid
   JSON. It decides whether a provider's advertised context can hold the
   prompt. The provider's tokenized `context_length_exceeded` check remains
   authoritative.
3. **Billed fallback estimate**: `ceil(bytes/4)` when the provider reports no
   usage (gateway) or the coordinator's byte estimate, unchanged.

#### Streaming completion-token symmetric clamp (#255 downward, #278 upward)

The gateway runs two checks on every successful streaming settlement, sharing the SAME pure-absolute clamp window:

- Let `observed = ceil(bytes_emitted_so_far / 4)` (the existing § 7.2 disconnect-fallback heuristic).
- Let `reported = usage.completion_tokens` (provider's tokenizer count from the final usage chunk).
- Let `clampFloorTokens = 2`, `clampCeilingTokens = 20` (shared constants; no direction-specific tuning).

**Downward direction (#255, 2026-06-29): provider reported more than observed.**

- Let `overshoot_down = reported - observed`.
- Clamp DOWN to `observed` iff `clampFloorTokens < overshoot_down ≤ clampCeilingTokens`.
- In-window: usage event records `token_source = "gateway_estimated"`, preserves provider's reported `prompt_tokens`.

**Upward direction (#278, 2026-06-30): byte-estimator ran higher than reported.**

- Let `overshoot_up = observed - reported`.
- Clamp UP to `reported` (i.e. trust the provider's tokenizer) iff `clampFloorTokens < overshoot_up ≤ clampCeilingTokens`.
- In-window: usage event records `token_source = "provider_reported"`, preserves provider's reported `prompt_tokens` AND `completion_tokens`.

**Outside the window the gateway MUST NOT clamp:**

- `overshoot ≤ 2` (either direction): benign tokenizer noise (EOS / chat-template stop tokens that count as completion but never stream as delta content; or sub-byte rounding noise in the `ceil(N/4)` estimator). Existing settlement source applies — downward branch trusts the provider (`provider_reported`); upward branch trusts the byte estimate (`gateway_estimated`).
- `overshoot > 20` (either direction): too large to be tokenizer noise. Downward: density mismatch — byte-based estimate is unreliable on dense content (CJK, code, short-token text where 1 token < 4 bytes); clamping would risk under-billing the provider for legitimately generated content; trust provider (`provider_reported`). Upward: stream truncation or zero-report-fraud guard — the provider's usage chunk plausibly under-reports content actually generated; trust byte estimate (`gateway_estimated`).

When EITHER clamp fires, the gateway SHOULD emit a structured log line carrying `request_id`, `account_id`, `reported`, `observed`, `overshoot`, `window_floor`, `window_ceiling`, and `outcome` for audit visibility. The log MESSAGE field MUST distinguish direction (e.g. "clamped over-reported" vs "clamped under-reported").

The pure-absolute window is a deliberate trade and applies symmetrically. A percentage-scaled ceiling (50% × observed in earlier #255 drafts) was rejected because it still false-positive-clamped moderate-density legitimate reports (e.g. observed=225 byte-tokens with a legitimate 300-token actual count fell inside a percentage window and got clamped). The fixed 20-token ceiling caps the per-request adversarial exposure at 20 tokens regardless of completion size in EITHER direction, and trusts the more-reliable source for any overshoot large enough to plausibly reflect a real disagreement.

Skim surfaces NOT closed by the clamp (symmetric in both directions):

- `overshoot ≤ 2`: trusted as benign noise. Bounded; no structured-log emission. A provider can over- or under-report by up to 2 tokens per request without triggering the clamp.
- `overshoot > 20`: trusted as legitimate density / truncation. A provider can over- or under-report by any amount above 20 tokens (bounded only by `max_tokens`) without triggering the clamp.

Only the `3 ≤ overshoot ≤ 20` band (either direction) is both clamped and structured-log-visible for triage. Closing the residual skim surfaces requires a tokenizer-grounded observation (replacing the byte heuristic) — out of scope.

For streaming requests where the buyer disconnects mid-stream, the gateway settles the daily-quota reservation as follows:

1. The gateway sends a `cancel_request` to the coordinator, which forwards it to the provider, per the existing cancellation path.
2. The provider responds with `inference_response_end` carrying a `usage` field per SPEC-001 v1.2.3 § 6.6. The gateway MUST settle the reservation to `usage.prompt_tokens + usage.completion_tokens`, the exact tokens the provider actually consumed and emitted.
3. If the provider's `inference_response_end` omits the `usage` field, the gateway MUST fall back to `estimated_completion_tokens = ceil(bytes_emitted_so_far / 4)` plus the original prompt-token reservation. This fallback covers pre-v1.2.4 phase3-binaries, including v1.2.0 through v1.2.3, which do not guarantee usage on cancel. The 4-bytes-per-token constant remains the documented coarse approximation for English-leaning content.

Once all production-active providers run phase3-binary v1.2.4 or later, the estimation fallback path becomes unreachable in practice. A future SPEC-006 patch, v0.6 candidate, may remove the fallback when the operator confirms no pre-v1.2.4 binaries remain in the pool.

On 502 or 504 from the provider, Section 17's refund matrix applies.

On 503 where no provider was reached and the request was never forwarded, the reservation MUST be refunded in full.

The guiding rule is that quota is debited only for work the provider actually performed.

Disconnect fallback estimation is a coarse approximation for English-leaning content. The gateway MUST record in the usage event whether completion tokens were provider-reported or gateway-estimated.

### 7.3 Daily windows

The default daily quota window MUST be UTC calendar day unless configured otherwise.

`X-RateLimit-Reset` MUST identify the reset time as a Unix timestamp.

The docs MUST explain reset behavior.

Rate-limit headers MUST reflect post-decision quota state. For admitted requests this means after reservation; for rejected requests this means after the failed admission decision without subtracting rejected work.

Request-start token buckets are preflight abuse-shedding controls, not quota ledgers. A request rejected by the request-start bucket MUST NOT create a quota reservation, usage event, coordinator request, buyer debit, or provider payout. In v1 the bucket is process-local, so the limit applies per gateway instance rather than globally across all replicas.

### 7.4 Quota enforcement order

The gateway SHOULD enforce in this order:

1. all-public-api kill switch.
2. demo-only kill switch for demo traffic.
3. request body size limit.
4. auth or demo classification.
5. account/key status.
6. request-start rate bucket for chat completions.
7. signup closed state for signup paths.
8. per-request caps.
9. quota availability, after SPEC-050 allowance admission for API-key plaintext and relay-blind requests (SPEC-050-R007).
10. concurrency reservation.
11. coordinator availability.

### 7.5 Concurrency

The gateway MUST enforce per-account concurrency outside in-process memory.

The v1 implementation MAY use SQLite transactional reservations.

A reservation MUST expire or be released on request completion, timeout, or cancellation.

If the account has 4 active requests and the cap is 4, the fifth request MUST return 429 by default. Operators MAY tune the cap in `gateway.yaml`.

### 7.6 Request-start rate exceeded response

When the per-account request-start token bucket is exhausted before the first coordinator attempt, the gateway MUST return 429 before forwarding to the coordinator. If an already-admitted request exhausts the bucket while deciding whether to retry a transient coordinator response, the gateway MUST NOT make the extra retry attempt and MAY relay the current coordinator response.

The error code SHOULD be:

```text
account_request_rate_exceeded
```

The response MUST include `Retry-After`.

The gateway SHOULD emit a structured log line with at least `request_id`, `account_id`, `limit_rps`, and `retry_after_s`.

### 7.7 Quota exhausted response

When quota is exhausted, the gateway MUST return 429.

The error code SHOULD be:

```text
quota_exhausted
```

The error type MUST be `insufficient_quota` (v0.9.82), the type Codex reports
as a quota error. The response MUST include `X-RateLimit-Reset`. `retryable` is
`false` and no `Retry-After` is sent, since the refill can be a day away
(v0.9.79).

When an account's SPEC-050 allowance cannot cover a request and its overage
setting is off, the gateway returns `429 insufficient_quota` with code
`allowance_exhausted` and `X-RateLimit-Reset` at the next 00:00 UTC. When the
coordinator cannot answer and the account's last known overage setting is off,
it returns `503 api_error` with code `allowance_unavailable`. SPEC-050-R007 and
SPEC-050-R014 own both.

When an account has a SPEC-052 balance that cannot cover a request past its free
quota, the gateway returns `402 insufficient_quota` with code
`insufficient_balance` (`retryable` `false`).

### 7.8 Bounded slot queueing

The gateway MUST NOT queue requests indefinitely waiting for provider slots.

For non-pinned requests, the coordinator MAY hold a request in a bounded pre-dispatch slot queue when at least one otherwise eligible `ready` provider for the model reports `slots_free=0` or is under a capacity safety hold, or while that provider is draining waiters already admitted during a zero-slot observation. The queue MUST be FIFO per `provider_id` within each lane, MUST cap pending plaintext waiters per `provider_id` at 4 or the provider's advertised `slots_total`, whichever is larger, and MUST use a total deadline no longer than 10 seconds. The coordinator MUST NOT use this queue to park requests that are blocked only because the coordinator has already reserved the provider's positive `slots_free` capacity for other in-flight selections and there is no existing zero-slot queue for that provider; those same-moment overflow requests MUST shed immediately as the capacity shed below. Every reservation and blocking check (direct, queued head, pinned, relay-blind and private-provider selection) MUST read the provider's live `slots_free` (0 under a capacity safety hold) under the slot-queue lock, not the selection snapshot.

A coordinator-local reservation of advertised `slots_free` MUST be released once the selected provider has accepted the request (successful WebSocket relay start, or HTTP response headers from the provider). Accept consumes one seat from the coordinator count, and that consume and the reservation release MUST be observed together, so no selector counts one request twice. Failover and retry MUST release before selecting the next route. While forwarded chats the coordinator dispatched are in flight, or until a ready report after they finish, the coordinator owns occupancy: while chats are in flight a provider report MUST NOT lower the coordinator count, because the provider retires a chat only after sending its end frame. After the last one finishes, the coordinator MAY ignore one ready report lower than its count (built before the provider retired the finished chats) and MUST apply the next consecutive lower report, so a genuine capacity drop is never ignored for more than one report. Explicit refusal and thermal reports lower capacity at once.

A provider `error_queue_full` refusal means no inference ran. The coordinator MUST return the refused attempt's seat to its count and MUST hold routing to that provider until its next forwarded completion, or until a ready report with free seats when nothing is in flight. While other forwarded chats are open on that provider, the refused non-pinned request MAY wait in that provider's slot queue for at most one queue deadline before it is excluded like any other fault. Thermal holds still last until a ready report.

**Capacity shed.** If the model has at least one serving-capable provider but none can take the request, return `429` with `code: no_provider_available`, `type: rate_limit_exceeded`, `retryable: true` and `Retry-After: 1`. This covers four cases: no slot became available before the bounded queue deadline, the queue was at its cap, reservations already claim every free seat, or the provider refused with `error_queue_full` or relay backpressure and no alternate route exists. The capacity shed is a pre-dispatch outcome. A dispatched attempt behind it stays an unbilled `503` attempt row, and the response carries the no-prior-dispatch marker exactly as the `503` it replaces did. If the only candidate leaves `ready` state, or no serving-capable provider exists, return `503 no_provider_available`.

**Pinned lane.** Relay-blind and privacy-class chats wait only on their reserved session, in a second lane of the same per-provider queue (SPEC-049-R029). Its cap is half the plaintext cap, at least 1. Neither lane counts against the other's cap. While both lanes wait, queue grants alternate between them, so each gets at least every other grant.

Plaintext requests pinned by provider or session routing headers MUST NOT enter this queue. This does not cover relay-blind and privacy-class chats bound to a reservation, which use the pinned lane above. If the pinned target is full or reservation-blocked, return the capacity shed. If it is otherwise not routable, return 503.

Wholesale partner accounts (`auth.wholesale_account_ids`) MAY enter this queue because they are non-pinned traffic. A coordinator capacity shed reaches them as the same `429`. A coordinator `503 no_provider_available` MUST still be translated at the gateway to `429` with `retryable: true` and a `Retry-After` hint. OpenRouter scores HTTP 503 against uptime; 429 is capacity-shed.

**Capability header and version skew.** The coordinator MUST write the capacity shed as `429` only when the request carries `X-MacProvider-Capacity-Shed-429: 1`. The gateway MUST send it on every coordinator chat request. A request without it MUST receive the pre-v0.9.49 `503 no_provider_available` for the same outcome, with the same message, request-log status and no-prior-dispatch marker as before, because an older gateway settles an unknown `429` as a provider error. The header changes only the status shape of the caller's own request, so it is not gated on the service token.

**Capacity status table (canonical).** Every other status statement in this spec defers to this table. "Header" is `X-MacProvider-Capacity-Shed-429: 1` on the coordinator request; the gateway always sends it.

| Case | Coordinator, header | Coordinator, no header | Buyer via gateway |
|---|---|---|---|
| Public, non-streaming or streaming: serving-capable providers exist, all full (queue deadline, queue cap, reservations claim every seat, or `error_queue_full` / relay backpressure with no alternate) | `429 no_provider_available`, `rate_limit_exceeded`, `Retry-After: 1`, marker | `503 no_provider_available`, marker | `429`, `Retry-After`, refunded under the marker |
| Wholesale, same case | `429` as above | `503` as above | `429` (passed through, or the `503` rewritten), refunded under the marker |
| Pinned provider or session, target full or reservation-blocked | `429` as above | `503` with the pinned message | `429` (public and wholesale) |
| Pinned provider or session, target otherwise not routable | `503 no_provider_available` | `503 no_provider_available` | `503` public, `429` wholesale |
| No serving-capable provider for a known model | `503 no_provider_available` | `503 no_provider_available` | `503` public, `429` wholesale |

Attempt rows for dispatched attempts behind any of these terminals stay unbilled `503` rows. Streaming requests reach these terminals only before the first byte; after it, the stream ends per §5.4.

If the account concurrency cap is reached, return 429.

---

## 8. Provider transparency

### 8.1 Publicly visible provider data

Buyers MAY see:

- model identifiers.
- provider_count.
- total_slots.
- slots_free on `/v1/status`.
- max_context_tokens.
- aggregate degraded state.
- aggregate pool counts.

### 8.2 Hidden provider data

Buyers MUST NOT see:

- stable provider IDs.
- assigned session IDs.
- provider hostnames.
- provider IP addresses.
- geographic location.
- provider RAM.
- provider CPU.
- endpoint URLs.
- tunnel URLs.
- operator identity.
- individual provider contribution counters.
- provider earnings.
- provider payouts.

### 8.3 Header scrubbing

The gateway MUST strip inbound buyer-supplied coordinator routing headers before forwarding:

- `X-MacProvider-Provider`
- `X-MacProvider-Session`
- `X-MacProvider-Pref`
- any other `X-MacProvider-*` header not on a documented allowlist

Buyers MUST NOT be able to influence provider selection through these headers.

The current coordinator may emit route headers such as provider or route identifiers.

The gateway MUST remove any upstream header that discloses provider identity before returning the response to buyers.

The explicit outbound strip list is:

- `X-MacProvider-Provider`
- `X-MacProvider-Route`
- any other `X-MacProvider-*` response header not on a documented response-pass-through allowlist

The documented response-pass-through allowlist is:

- `X-MacProvider-Receipt`, emitted by SPEC-015 v0.1.3 non-streaming
  receipt-capable providers and forwarded unchanged by the gateway.
- `X-MacProvider-Streaming-Mode`, the SPEC-018 AC-45 buyer-visible
  streaming-mode diagnostic set by the coordinator on streaming `200`
  responses. The gateway MUST forward it only when its value is one of
  the four canonical AC-45 values — `incremental`, `buffered_kill_switch`,
  `buffered_provider_downgrade`, or `buffered_tool_selection` — and MUST drop
  any other value rather than forward it verbatim (defense-in-depth: the value is coordinator-set,
  but the allowlist prevents a compromised or misconfigured upstream from
  smuggling arbitrary header content past the `X-MacProvider-*` strip). The
  header is observation-only (SPEC-018 §10d.4); buyers MUST NOT use it for
  negotiation.
- `X-MacProvider-Engine` (v0.9.34, §5.4.2), the coordinator-recorded
  runtime class of the serving provider. The gateway MUST forward it only
  when its value is byte-exactly `mlx_cache`, `llamacpp_loopback`,
  `lmstudio_loopback` (v0.9.37), `mlxlm_loopback` (v0.9.35),
  `ollama_loopback`, `omlx_loopback` (v0.9.38), `tensorfold_loopback`
  (v0.9.90), or `vllm_loopback` (v0.9.91), and MUST drop any other
  value.

The inbound `X-MacProvider-Engine-Select` buyer header (§5.4.2) is read by
the gateway and never forwarded verbatim; the gateway emits the internal
`X-MacProvider-Internal-Engine` itself.

The gateway MAY expose a public request ID.

The gateway MAY expose a public model ID.

### 8.4 Aggregation

If multiple providers serve the same model, the buyer sees one model entry.

`provider_count` is the count of eligible providers for that model.

`total_slots` is the sum of total slots across eligible providers for that model.

`slots_free` is the sum of free slots across eligible providers for status responses.

`max_context_tokens` is the maximum advertised context across eligible providers for that model.

---

## 9. Kill switches

### 9.1 `kill_switch.demo_only`

When `kill_switch.demo_only` is true:

- unauthenticated demo chat MUST return 503.
- authenticated API traffic MUST continue.
- `/v1/status` MAY remain available.
- `/v1/models` MAY remain available.
- signup MAY remain available unless a capacity tier closes it.

The response message SHOULD say the demo is paused while API keys still work.

### 9.2 `kill_switch.all_public_api`

When `kill_switch.all_public_api` is true:

- all public API requests MUST return 503.
- chat completions MUST return 503.
- demo traffic MUST return 503.
- authenticated traffic MUST return 503.
- signup SHOULD show beta paused or closed.
- `/v1/status` MAY return a minimal status explaining beta paused, but MUST NOT leak internals.

The response message SHOULD be friendly and explicit:

```text
Malibu beta is paused while capacity catches up. Please retry later.
```

### 9.3 Runtime toggling

Kill switches MUST be togglable without restarting the gateway.

Acceptable mechanisms:

- reload `gateway.yaml` on signal or file watch.
- operator-only `/admin/kill-switch` endpoint.
- storage-backed runtime config row.

The implementation MUST document the chosen mechanism.

Kill-switch activation latency MUST be measurable.

Activation MUST take effect within 5 seconds across all in-flight and new requests.

Kill-switch state MUST persist across gateway restarts.

Admin endpoint mutations MUST write the new state to `gateway.yaml` and update in-memory state.

On gateway startup, kill-switch state MUST be read from `gateway.yaml`.

SIGHUP MUST trigger re-read of `gateway.yaml`.

---

## 10. Capacity-burst protection

### 10.1 Mechanical tiers

Capacity-burst tiers MUST be executed mechanically by monitoring jobs.

Capacity-burst tiers MUST NOT depend on discretionary operator judgment once signals are recorded.

Operator input may be a signal only where explicitly defined, such as operator self-reported reactive-ops time.

### 10.2 Tier 1: close signups

Tier 1 fires when any configured signal is true:

- Pearl VPS sustained CPU over 70% for 4 hours.
- Coordinator memory over 80%.
- Bandwidth over 70% of VPS quota.
- Any provider explicitly requests reduced load.
- Projected monthly cost reaches 80% of `capacity.monthly_budget_usd`.

Signal measurement MUST follow this table:

| Signal | Source | Sample cadence | Aggregation window | Threshold | Hysteresis |
|---|---|---:|---:|---|---|
| CPU | `/proc/stat` on Linux or `host_processor_info` on macOS | 10s | rolling 4h mean | 70% | 5% below for de-escalation |
| Memory | `/proc/meminfo` available_kb / total_kb | 10s | rolling 1h mean | 80% | 5% below |
| Bandwidth | nginx access logs `bytes_sent` aggregated | 60s | rolling 24h | 70% of VPS quota | 10% below |
| Provider feedback | `/admin/provider-feedback` POST events | event-driven | 7-day count | 1+ event | manual clear required |
| Cost | sum of VPS, email, and storage projected against `capacity.monthly_budget_usd` | hourly | current month | 80% / 100% | 10% below |
| Provider drops | coordinator `/poolz` `summary.total_providers` series | 60s | rolling 48h | 2+ drops | 48h since last drop |
| Operator load | `/admin/operator-load` POST events | event-driven | 7-day | >70% of any week | manual clear |

Every signal MUST emit an audit event on threshold crossing.

Tier 1 action:

- signup page returns closed status.
- OAuth callbacks MUST NOT issue new accounts unless they complete an already-started flow within a short grace window.
- existing users continue at current quotas.
- front door shows signup closed state.

### 10.3 Tier 2: quota tighten

Tier 2 fires when:

- Tier 1 has been active for 7 or more days.
- at least one Tier 1 signal is still firing.

Tier 2 action:

- all account daily quotas reduce by 50% through config or capacity policy.
- front door shows capacity tightening banner.
- existing users remain authenticated.
- usage endpoint reports the effective lowered quota.

### 10.4 Tier 3: hard pause

Tier 3 fires when any configured signal is true:

- monthly cost exceeds `capacity.monthly_budget_usd`.
- two or more providers drop within a 48-hour window.
- operator self-reports reactive-ops time over 70% of any week.

Tier 3 action:

- set `kill_switch.all_public_api` true.
- public API returns 503 with beta-paused message.
- pool gets to rest.
- signup is closed.

Tier 3 MUST NOT contain a deprecation clause.

Tier 3 MUST NOT require project shutdown.

### 10.5 Capacity expansion branch

At any tier, operator may choose to:

- raise budget cap.
- upgrade Pearl VPS.
- recruit more providers.

Choosing capacity expansion MAY reverse the active tier without requiring root-cause resolution.

The reversal MUST be recorded as an audit event.

If capacity expansion raises `capacity.monthly_budget_usd`, the budget-cap mutation MUST emit an audit event with old value, new value, and actor.

Automatic de-escalation: when all signals that triggered a tier stop firing for a configurable cooldown, default 1 hour, the monitoring job MUST de-escalate to the previous tier.

De-escalation from Tier 3 to Tier 2 requires the additional condition that the capacity-expansion off-ramp was not taken; otherwise the system may return directly to Tier 0.

Manual de-escalation by the operator is permitted via `/admin/capacity-tier` POST with operator key.

Every de-escalation MUST emit an audit event with signal state and elapsed time below threshold.

### 10.6 Capacity signal storage

Capacity signals MUST be recorded as append-only events.

Tier changes MUST be recorded as audit events.

The gateway MUST expose enough operator-only data to explain which signal triggered the tier.

SPEC-006 gateway capacity-burst tiers (Tier 0/1/2/3) are independent from SPEC-002 coordinator admission tiers (`pinned`, `provisional`, `rejected`). SPEC-006 capacity tiers control buyer-side admission, quotas, signup state, and kill switches at the gateway. SPEC-002 admission tiers control provider-side admission at the coordinator. A SPEC-006 Tier 3 hard pause MUST NOT mutate SPEC-002 admission state. SPEC-002 provider exhaustion MUST NOT trigger SPEC-006 tier escalation directly; SPEC-006 observes provider-availability signals through `/poolz` and escalates only under its own thresholds.

---

## 11. User feedback

### 11.1 Rating scale

Rating scale is:

- 1 = bad.
- 2 = average.
- 3 = good.
- 4 = excellent.

The gateway MUST reject ratings outside 1 through 4.

### 11.2 API endpoint capture

`POST /v1/feedback` is required for v1.

It is authenticated.

It captures optional per-session or per-request ratings.

It is idempotent when `request_id` is provided.

### 11.3 Dashboard widget capture

A persistent dashboard or account widget is required for v1.

The widget captures overall experience.

The widget MUST call `POST /v1/feedback` with `scope: "account"` explicitly, or MAY use a thin account-specific feedback endpoint if implementation documents it.

The storage result MUST still be an append-only feedback event.

### 11.4 Chat playground capture

The Vercel demo MAY prompt the user for a rating after N exchanges.

This is recommended but not normative for v1.

Anonymous playground ratings MUST be stored as anonymous or demo-principal feedback events.

### 11.5 Aggregation

Feedback aggregation MUST support:

- 7-day rolling distribution.
- 14-day window comparison.
- count by rating.
- share of ratings that are 1 or 2.
- optional comment sampling for operator review.

Operator-readable aggregation endpoint:

```text
/admin/feedback-summary
```

This endpoint MUST NOT be exposed publicly at `api.malibu.tech` without operator auth.

The endpoint MUST support `?window=7d` and `?window=14d`; missing `window` defaults to `7d`.

Response shape:

```json
{
  "window_start": "2026-05-21T00:00:00Z",
  "window_end": "2026-05-28T00:00:00Z",
  "rating_count": 42,
  "mean": 3.1,
  "distribution": {"1": 3, "2": 6, "3": 20, "4": 13},
  "by_scope": {
    "request": {"rating_count": 10, "mean": 3.0},
    "session": {"rating_count": 5, "mean": 2.8},
    "account": {"rating_count": 20, "mean": 3.2},
    "playground": {"rating_count": 7, "mean": 3.0}
  },
  "trend": {
    "7d_share_1_2": 0.21,
    "14d_share_1_2": 0.18,
    "delta_pct": 16.7
  },
  "comment_samples": [
    {"rating": 2, "comment": "optional text", "scope": "request", "timestamp": "2026-05-28T00:00:00Z"}
  ]
}
```

A single account submitting multiple ratings with the same `request_id` counts only the most recent event for aggregation.

Each distinct rating event has equal weight after idempotency.

`comment_samples` MUST contain the 20 most recent non-empty comments at most.

### 11.6 Iteration signal

The operator MUST review root cause when the 7-day share of ratings 1-2 exceeds 40% in any window containing at least 20 distinct rating events.

This trigger fires automatically via an `/admin/feedback-summary?window=7d` poll executed by the monitoring job at minimum hourly cadence.

There is no MUST-pivot trigger.

There is no MUST-deprecate trigger.

The rating data replaces the previous falsification deprecation mechanism.

---

## 12. Front door contract

### 12.1 Existing state

The existing Vercel demo under `beta/web/` currently calls direct provider tunnel URLs for M1 and M4.

SPEC-006 front-door work MUST repoint demo chat traffic to:

```text
https://api.malibu.tech/v1/chat/completions
```

### 12.2 Gateway endpoints consumed by front door

The front door MUST be able to consume:

- `GET /v1/models` for model list.
- `GET /v1/status` for status panel.
- `POST /auth/demo-session` to obtain HMAC-signed demo tokens.
- `POST /v1/chat/completions` with `X-Demo-Token` for demo chat.
- GitHub OAuth start URL for "Get API key".
- account API endpoints for usage and keys.
- `GET /v1/usage` for authenticated usage.
- `POST /v1/feedback` for rating widget.

For status-panel model rows, per-model `degraded` is defined normatively in SPEC-002 v1.1.4 § 4, FR-B1. The front door consumes the gateway's computed field and MUST NOT derive a competing definition.

The front door MUST render top-level `status: "idle"` as friendly no-awake-provider copy. It MUST NOT present `idle` as a hard outage, red infrastructure error, or coordinator-down condition. When model rows are present, the front door SHOULD display per-model `availability` detail so buyers can distinguish "no provider awake for this model" from "provider busy".

### 12.3 Demo token contract

The front door MUST create or obtain a demo session token.

The front door MUST send:

```text
X-Demo-Token: <token>
```

with demo chat requests.

The token MUST be tiny enough for browser headers.

The token MUST not be a bearer API key.

### 12.4 Account UI contract

The console MUST show:

- identity provider.
- key creation result once.
- active/revoked keys by prefix.
- regenerate key action.
- revoke key action.
- daily quota used.
- daily quota remaining.
- reset time.
- rating widget.
- capacity closed or paused state if active.

### 12.5 Docs section contract

The docs live at `https://malibu.tech/docs`. The gateway's `/docs` MUST redirect there.

Docs MUST include curl, Python, and JavaScript examples.

Docs MUST explain that this is a live Mac pool and occasional 503s are expected.

Docs MUST include the Tier 1 plaintext-to-provider disclosure from Section 1.6.

When `routing.sticky_enabled: true`, docs MUST include the sticky affinity disclosure from Section 1.6 before the first example that uses `X-MacProvider-Conversation`.

Docs MUST include the model identity caveat from Section 13.5.

Docs MUST avoid premium inference positioning.

Docs MUST not include donation links. Payment docs cover only the SPEC-052 balance.

### 12.6 Signup disclosure contract

The front-door signup flow MUST show a prominent Tier 1 disclosure before the user receives an API key.

The disclosure MUST include the Section 1.6 Tier 1 properties, including the
settlement-integrity boundary, in substantively equivalent language:

> MacProvider Tier 1 is cooperative inference. Buyer prompts and provider responses are processed as plaintext on provider hardware, so providers can technically observe prompts and outputs routed through their machine. Model identity is provider-reported. Verified model settlement, when enforce-active for covered paid traffic, means the provider-reported request-start model hash matched the route-time catalog snapshot and settlement receipt; it does not provide hardware attestation, runtime binary attestation, private prompts, malicious-output prevention, or detection of a provider falsifying its own loaded-model hash measurement.

The same pre-key disclosure MUST also state, in substantively equivalent
language:

> Settlement-integrity labels are receipt-bound for covered paid entrypoints while verified-model settlement is in enforce mode: a settlement-capable receipt must match the route-time catalog snapshot before buyer debit or provider settlement can finalize. In observe mode, this label is disclosure-only and does not change buyer debit or provider payout. Compute integrity is a sampled, overt distribution-drift gate with observe, warn-only, and enforce-mode logic; buyer-visible compute-integrity settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available. Settlement-integrity labels are not proof of honest computation, hardware integrity, binary integrity, private inference, or malicious-provider resistance.

The signup flow MUST require this disclosure to be visible before key issuance.

When `routing.sticky_enabled: true`, the signup flow MUST also state, in substantively equivalent language: "If you use a conversation tag, related requests may be routed to the same provider for up to the configured sticky TTL, so that provider can observe and correlate more of your traffic than under default routing." Operators running the default `routing.sticky_enabled: false` posture MUST NOT be required to show sticky-specific language.

The signup flow MUST NOT describe Tier 1 as provider-private, attested, encrypted-to-provider, malicious-provider-resistant, or model-integrity-verified without the provider-reported-hash caveat in the same view.

---

## 13. Documentation contract

### 13.1 Required docs content

The docs MUST include:

- how to get a key.
- OAuth flow walkthrough.
- `GET /v1/models` curl example.
- `GET /v1/models` SDK-compatible example.
- `POST /v1/chat/completions` curl example.
- OpenAI Python SDK example.
- OpenAI JavaScript SDK example.
- streaming example.
- `GET /v1/usage` example.
- every HTTP error code and user action.
- quota explanation.
- reset behavior.
- live Mac pool caveat.
- Tier 1 plaintext-to-provider disclosure.
- conditional sticky affinity disclosure when `routing.sticky_enabled: true`.
- model identity caveat.
- `POST /v1/feedback` example.

### 13.2 OpenAI Python example

Docs MUST include an example equivalent to:

```python
from openai import OpenAI

client = OpenAI(
    api_key="mp_replace_me",
    base_url="https://api.malibu.tech/v1",
)

resp = client.chat.completions.create(
    model="mlx-community/Qwen2.5-7B-Instruct-4bit",
    messages=[{"role": "user", "content": "Say hello from a Mac"}],
)
print(resp.choices[0].message.content)
```

### 13.3 OpenAI JavaScript example

Docs MUST include an example equivalent to:

```javascript
import OpenAI from "openai";

const client = new OpenAI({
  apiKey: process.env.MACPROVIDER_API_KEY,
  baseURL: "https://api.malibu.tech/v1",
});

const resp = await client.chat.completions.create({
  model: "mlx-community/Qwen2.5-7B-Instruct-4bit",
  messages: [{ role: "user", content: "Say hello from a Mac" }],
});

console.log(resp.choices[0].message.content);
```

### 13.4 Error action table

Docs MUST map:

- 400 to request fix.
- 401 to missing or invalid key.
- 403 to revoked or blocked key.
- 404 to unknown model.
- 429 to quota or concurrency limit.
- 502 to upstream provider error (`upstream_provider_error`); retry, except `tool_calls_dropped` (v0.9.99): the turn was billed and is not retryable (`retryable:false`, `X-Should-Retry: false`); change the request (tools, prompt or `max_tokens`) instead.
- 429 `no_provider_available` to all providers full (§7.8); retry after `Retry-After`.
- 503 to no serving-capable provider/beta paused.
- 504 to provider timeout; retry later.

### 13.5 Tier 1 and model identity caveats

The docs MUST include a "Tier 1 disclosure" subsection explaining that buyer prompts and provider responses are processed as plaintext on provider hardware; providers can technically observe prompts and outputs routed through their machine; hardware attestation is not performed; model identity is provider-reported; verified settlement language is constrained by the provider-reported-hash caveat; settlement-integrity labels are receipt-bound for covered paid entrypoints while verified-model settlement is in enforce mode and disclosure-only in observe mode; compute integrity is sampled distribution-drift gate logic whose buyer-visible settlement effect remains unavailable until live policy activation, conformance reconciliation, and production verification explicitly make it available; and Tier 1 makes no private-inference, hardware-attestation, runtime-binary-attestation, provider-private-prompt, untrusted-provider, malicious-output-prevention, provider-falsified-model-measurement detection, honest-computation-proof, hardware-integrity-proof, or binary-integrity-proof claims.

When `routing.sticky_enabled: true`, the docs MUST include a "Sticky affinity" subsection explaining `X-MacProvider-Conversation`, `DELETE /v1/sticky`, the configured `sticky_ttl_s`, and the privacy tradeoff that related requests may be preferentially routed to the same provider during the TTL. When `routing.sticky_enabled: false`, this subsection is optional and, if present, MUST clearly state sticky affinity is disabled.

The docs MUST include a "Model identity caveat" subsection explaining that model `id` is provider-reported, catalog-known hash status is distinct from settlement enforcement, and neither detects a provider falsifying its own loaded-model hash measurement.

The docs MUST avoid wording that invites buyers to infer provider-private prompts from statements about avoiding AWS, GCP, Azure, or other hyperscalers.

Any README.md for an operator-distributed client SDK MUST include the same Tier 1 disclosure and model identity caveat before its first sensitive-prompt example. When `routing.sticky_enabled: true`, that README MUST also include the sticky affinity disclosure before its first `X-MacProvider-Conversation` example.

---

## 14. Storage layer

### 14.1 Interfaces

The gateway MUST define storage interfaces before concrete SQLite details leak into handlers.

Handlers MUST depend on interfaces, not SQLite-specific types.

### 14.2 SQLite v1

SQLite is the concrete v1 implementation.

SPEC-006 v1 is a single-gateway-instance deployment when using SQLite.

Multi-instance horizontal scaling requires migrating the `AuthStore`, `UsageStore`, and `FeedbackStore` interface implementations to a multi-writer-safe backend such as PostgreSQL, Cloudflare D1, or similar.

Handler code MUST require zero changes for this migration.

SQLite v1 MUST use WAL mode unless deployment evidence shows WAL is unsafe.

v1 does not require SQLite encryption at rest because storage runs on an operator-only VPS.

Migration to multi-tenant storage MUST require encryption at rest or an equivalent platform guarantee.

SQLite v1 MUST define indexes for:

- key hash lookup.
- identity provider + provider user ID.
- account daily usage by account and date.
- demo daily usage by IP/token and date.
- request ID lookup for idempotent feedback.
- usage event timestamp.
- audit event timestamp.

### 14.3 Required logical tables

Required logical storage:

- accounts.
- account_identities.
- api_keys.
- api_key_events.
- usage_events.
- quota_reservations or concurrency_reservations.
- feedback_events.
- signup_events.
- demo_usage_events.
- audit_events.
- capacity_signal_events.
- runtime_config or config_snapshot events if runtime toggles are storage-backed.

The `audit_events` table MUST record:

- every kill-switch toggle, including switch name, new state, and actor.
- every quota configuration change, including account_id when applicable, old value, new value, and actor.
- every key revocation and regeneration, including account_id, key_hash_prefix, and actor.
- every account block and unblock.
- every capacity tier transition, including signal state and audit-event chain.
- every budget cap mutation.

`usage_events` and `audit_events` MUST use the gateway `X-Request-ID` UUID v4 as the request correlation value for request-scoped entries. The physical row identity is the composite `(account_id, request_id)` (per #196); `request_id` alone is a logical join key, ambiguous on cross-account collisions. All request-scoped log surfaces that flow through the gateway MUST include the same `X-Request-ID`; uniqueness assertions and reconciliation joins MUST be account-scoped.

Events are append-only, immutable, and queryable through `/admin/audit-log` with operator-key authentication. The one exception is the bounded retention of `usage_events` and `concurrency_reservations` in §14.3a.

### 14.3a Retention of usage_events and concurrency_reservations

Decision log Entry 77A (2026-12-18) supersedes Entry 77 for these two tables only; every other event table keeps its always-abort delete trigger.

- `usage_events` rows are kept at least 35 days; `concurrency_reservations` rows at least 8 days, and an `active` row is never deleted. The floors are fixed in code and in each table's `BEFORE DELETE` trigger, which aborts any delete of a row inside the floor or whose `created_at` is not an RFC 3339 UTC timestamp. The trigger compares `created_at` with `strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-35 days')` (or `'-8 days'`); the pruner's cutoff is one minute older still, so a pruner delete never trips it. Configuration cannot shorten a floor.
- The pruner runs in the background, never on the request path, in its own short write transactions of `storage.retention.batch_size` rows with `batch_pause_ms` between them and at most `max_rows_per_pass` rows per table per pass, every `interval_minutes`. Each table has its own mode: `off` (default), `dry_run` (count only) or `delete`.
- `usage_events` is taken oldest first through `idx_usage_created_at`. Before a batch is deleted, its rows are added to `usage_daily_rollups` (per `account_id`, `window_date`, `token_source` and `outcome`: request count and prompt, completion and total tokens) in the same transaction, so the totals and the delete commit together. Demo identities (`demo:` plus a client address) are folded into a single `demo` account there.
- Request-id reuse: concurrency admission refuses a request id that already has a `usage_events` row for the account (answered `409` `duplicate_request_id`, hold refunded), so pruning a finished `concurrency_reservations` row after 8 days does not let the id be served again while its usage row exists. After 35 days a reused id is a new, normally billed request.
- `concurrency_reservations` has no `created_at` index; it is walked in rowid windows from the oldest row and the walk stops at the first window whose oldest row is inside the floor; a pass stopped by `max_rows_per_pass` resumes where it stopped. A finished row whose request still has an `active` `quota_reservations` hold is kept.
- Readers: `/v1/usage` reads today; the operator explorer's buyer list reads windows of at most 31 days and its sessions windows of 7 (an older window is empty once pruned); SPEC-040 account-key usage detail ranges start no earlier than the 35-day floor. An operator explorer lookup of a request by id older than the floor finds no usage or concurrency row, and the explorer's per-account last request id only spans retained rows. The quota-refill email's engagement check reads usage since its last send; a gap longer than 35 days counts only retained usage.
- Freed pages are reused by later inserts; the file does not shrink. `gateway_sqlite_freelist_pages`, `gateway_sqlite_db_size_bytes` and `gateway_sqlite_auto_vacuum` report it.
- Rollback: turn the pruner `off`. Deleted rows cannot be recovered from the live database. Rollback stays a plain binary swap: the schema version is unchanged (no bump), an older gateway keeps the guarded triggers (they keep their names, so its `CREATE TRIGGER IF NOT EXISTS` is a no-op), never deletes from either table, and ignores `usage_daily_rollups`. Gateway start compares each trigger's stored text with the guarded text, ignoring case and whitespace, and rewrites only a trigger that differs. An always-abort trigger, if one were present, would make pruner deletes fail closed (counted in `gateway_retention_errors_total`). The zero-downtime checks flag it: `scripts/station-schema-compat.py` marks the new trigger text and the pruner's deletes for review, and the station updater's runtime schema check treats any changed trigger as incompatible, so the release that carries this takes the snapshot (full-restart) path rather than the zero-downtime one. That is accepted because it happens once, the changed triggers only let through deletes that an older binary never issues, and the other schema addition (the new `usage_daily_rollups` table) is compatible. Those review items must not be acknowledged in `scripts/station-schema-compat-reviewed.json`: the script files the new trigger text as unanalyzable rather than as a changed trigger, and an acknowledged release would try the zero-downtime path and fail the updater's runtime check. After a rollback to a gateway without the settled-request-id check, request ids whose concurrency rows were already pruned can be admitted again (served, then refused at settlement) for as long as that gateway runs; keep `concurrency_reservations` in `off` or `dry_run` while a pre-change gateway is a rollback target.
- First run: a database that has never been pruned may hold a large backlog. Run each table in `dry_run` first, then switch to `delete` off-peak, watching settle latency and `SQLITE_BUSY`; `max_rows_per_pass` spreads the backlog over several passes. Where the gateway configuration is part of a measured deployment (the TEE compose file), changing a mode, including back to `off`, is a configuration change of that deployment with its usual approval and restart, not an instant switch.

v0.2 records append-only audit events; v0.3 SHOULD add hash-chain tamper evidence if attack surface grows.

### 14.3b Paid daily quota use

The paid daily quota's use for an account and UTC day is the sum of `total_tokens` over that day's `usage_events`, leaving out events whose `quota_reservations` row is SPEC-050 allowance-funded (SPEC-050-R007). The gateway keeps it as a running total in `quota_daily_usage` (`account_id`, `window_date`, `used_tokens`), read with one primary-key lookup inside the reservation transaction. Triggers on `usage_events` (insert, delete) and on `quota_reservations` (insert, delete, and an update of `account_id`, `request_id` or `funding_source`) keep it equal to that sum after every write, including retention deletes and funding changes. On start the gateway compares the stored trigger text with its own; when a trigger is missing or differs it replaces them and empties the table in one short write transaction, and a background task then recomputes it from `usage_events` in batches of rowids, each in its own short transaction. Until that task finishes the reservation transaction sums `usage_events` as before; triggers apply only to events the task has already read or that were written after the install, so every event is counted once. A recompute left unfinished starts over on the next start. A migration that rebuilds `usage_events` or `quota_reservations` drops these triggers first and, in the same transaction, marks the total pending, so every gateway sums `usage_events` until the end of that migration reinstalls them. No schema version bump: an older gateway leaves the triggers in place, they keep the table current, and it sums `usage_events` as before.

### 14.4 Hot path writes

Hot path writes MUST be append-only except for bounded reservation acquire/release mechanics.

If concurrency reservations use updates, they MUST be isolated to reservation state and MUST be safe on crash through expiry.

Quota reservations MUST use storage-backend-specific atomic semantics.

SQLite v1 MUST acquire token quota reservations with `BEGIN IMMEDIATE` before reading daily reservation totals and inserting the reservation row.

Usage event rows MUST NOT be updated after insertion.

Feedback event rows MUST NOT be updated after insertion.

Audit event rows MUST NOT be updated after insertion.

### 14.5 Global replication readiness

Schemas MUST avoid mutable counters as source of truth.

Aggregates SHOULD be derived from append-only events.

Configurable rollups MAY exist as caches but MUST be rebuildable.

API keys MUST be immutable once issued.

Timestamps MUST be monotonic enough for deterministic ordering.

---

## 15. Configuration

### 15.1 `gateway.yaml`

The gateway MUST load `gateway.yaml`.

All operator-tunable limits in SPEC-006 MUST be configurable without code changes.

### 15.2 Required configuration shape

The config MUST support fields equivalent to:

```yaml
listen:
  bind_address: 127.0.0.1
  port: 9443

public:
  base_url: https://api.malibu.tech

coordinators:
  - name: pearl-local
    base_url: http://127.0.0.1:8443
    weight: 1
    enabled: true

coordinator:
  # Buyer-facing coordinator URL for inference forwarding in single-host deploys.
  buyer_url: http://127.0.0.1:8443
  # Provider/operator listener for /poolz, /healthz, and /admin/* consumption.
  operator_url: http://127.0.0.1:8444
  # Operator key for /poolz authentication; value comes from env, not YAML.
  operator_key: env:COORDINATOR_OPERATOR_KEY
  # /poolz polling cadence.
  poolz_poll_interval_s: 10

storage:
  driver: sqlite
  db_path: gateway.db
  background_wal_checkpoint: true

auth:
  key_prefix: mp_
  key_hash: hmac_sha256
  github_oauth_enabled: true
  google_oauth_enabled: false
  email_magic_link_enabled: false
  oauth:
    callback_allowlist:
      - https://api.malibu.tech/auth/github/callback
  demo:
    signing_secret: env:MACPROVIDER_DEMO_SIGNING_SECRET

quotas:
  account_daily_tokens: 100000
  demo_daily_tokens_per_ip: 1000
  demo_sessions_per_ip_per_hour: 10
  account_concurrency: 4
  account_request_rate_per_second: 30
  signup_accounts_per_ip_per_day: 3
  github_signup_accounts_per_ip_per_day: 20
  github_signup_accounts_per_subnet_per_day: 40
  github_signup_global_per_day: 2000
  google_signup_accounts_per_ip_per_day: 20
  google_signup_accounts_per_subnet_per_day: 40
  google_signup_global_per_day: 2000
  wallet_signup_accounts_per_ip_per_day: 10
  wallet_signup_accounts_per_subnet_per_day: 40
  wallet_signup_global_per_day: 1000

limits:
  max_tokens_per_request: 32768
  demo_max_tokens_per_request: 512
  model_max_output_tokens: {}
  model_shared_concurrency: {}
  max_feedback_comment_bytes: 2000
  request_body_bytes: 1048576

kill_switch:
  demo_only: false
  all_public_api: false

capacity:
  monthly_budget_usd: 500
  ready_provider_degraded_threshold: 1
  projected_cost_tier1_percent: 80

timeouts:
  coordinator_request_seconds: 300
  streaming_cancel_ms: 500

settlement:
  reconcile_enabled: true
  reconcile_interval_s: 30
  reconcile_batch_limit: 100
  reconcile_request_timeout_s: 10
```

The gateway MUST authenticate `/poolz` requests with `coordinator.operator_key`.

If `coordinator.operator_url` or `coordinator.operator_key` is missing, gateway startup MUST fail with an explicit configuration error.

`coordinators[].base_url` remains the inference forwarding backend list. `coordinator.operator_url` is the operator/control-plane URL used for `/poolz` and MUST NOT be exposed to buyers.

### 15.3 Runtime reload

The implementation MUST document which config fields reload at runtime.

Kill-switch fields MUST reload without restart.

Quota defaults SHOULD reload without restart.

OAuth client secret changes MAY require restart if documented.

---

## 16. Instrumentation and metrics

### 16.1 Access metrics

The gateway MUST instrument:

- visit to key issuance conversion.
- key issuance to first `/v1/models`.
- key issuance to first successful completion.
- time to first successful completion.

### 16.2 Usage metrics

The gateway MUST instrument:

- daily active keys.
- requests per key.
- tokens per key.
- streaming vs non-streaming share.
- models requested.
- quota exhaustion count.

### 16.3 Reliability metrics

The gateway MUST instrument:

- 200/4xx/5xx by endpoint.
- 503 rate by model.
- 502/504 rate by provider internally.
- median and p95 time to first token, as the two SPEC-006-R028 quantities
  (first reasoning delta, first answer delta) per model.
- median and p95 total latency.

Provider-specific reliability metrics MUST remain operator-only.

### 16.4 Capacity metrics

The gateway MUST expose or record:

- connected provider count.
- ready provider count.
- total slots.
- provider utilization.
- request rejection due to no slots.
- capacity tier state.
- monthly projected cost.

Capacity metric collection MUST use the signal sources, cadences, aggregation windows, thresholds, hysteresis, and audit events defined in Section 10.2.

### 16.5 Abuse metrics

The gateway MUST record:

- signup attempts per IP.
- keys per IP.
- disabled keys.
- top token consumers.
- repeated high-output requests.
- error-heavy accounts.

### 16.6 Learning metrics

The operator workflow SHOULD capture:

- first prompt category by rough operator review.
- repeat prompt category.
- docs pages copied from.
- support questions.
- capability requests.

If these are manual at v1, the manual process MUST be documented.

### 16.7 Feedback metrics

The gateway MUST compute:

- rating counts by value.
- 7-day rating distribution.
- 14-day trend toward ratings 1-2.
- account-level latest overall rating.
- feedback count by endpoint source.

---

## 17. Failure modes

### 17.1 Status code map

The gateway MUST use:

- `400` for malformed JSON, invalid schema, invalid field value, or request over configured request cap.
- `401` for missing or invalid bearer token.
- `403` for valid token with revoked key, disabled key, blocked account, or forbidden action.
- `404` for unknown model.
- `405` for wrong method.
- `413` for request body too large.
- `429` for quota exhausted, signup issuance exceeded, or account concurrency exceeded.
- `502` for selected provider failed mid-request.
- `503` for known model with no serving-capable provider, demo paused, public API paused, or coordinator unavailable. A known model whose serving-capable providers are all full returns the §7.8 capacity shed (`429 no_provider_available`).
- `504` for provider timeout.

A coordinator-issued `500` with `code: "route_snapshot_failed"` (a SPEC-022 pre-dispatch durable route-snapshot write failure — no provider reached) is passed through to the buyer verbatim rather than re-mapped, and is settled per § 17.7 (no charge on a genuine first-attempt failure). See § 17.7 for the cross-attempt exception.

405 Method Not Allowed MUST use `type: "invalid_request_error"` and `code: "method_not_allowed"`.

413 Payload Too Large MUST use `type: "invalid_request_error"` and `code: "request_too_large"`. The gateway rejects an oversized body with this 413 only after a bounded drain of the unread body (at most 8 MiB in total), so a reverse proxy that streams a body within that bound receives the 413 instead of a connection reset. (v0.9.147) On the chat routes, a declared `Content-Length` above the route's largest accepted body gets this 413 before any of the body is buffered.

(v0.9.201) The `POST` routes under `/v1/plans/`, `/v1/balance/` (`account`, `deposit-intent`, `deposit-tx`), `/v1/payout/`, `/v1/affiliate/`, `/v1/creator/`, `/v1/promos/`, `/v1/stake/` and `/v1/flop/`, and `/v1/images/generations`, MUST NOT answer 413 for a body that failed for another reason. A body that timed out gets the retryable `408 request_body_timeout`; one that was cut short gets `400 invalid_request_body` (`400 invalid_request` on `/v1/images/generations`). Nothing is forwarded or created for either.

### 17.1.1 Context overflow for agent compaction

A request rejected because its prompt exceeds the selected model's context
MUST return HTTP `400`, `type: "invalid_request_error"`,
`code: "context_length_exceeded"`, and `retryable: false` on the OpenAI
endpoints, including `/v1/responses`. Its message MUST contain
`maximum context length is N tokens`, where N is the authoritative rejected
capacity, not an estimate of prompt length. The coordinator MUST preserve the
numeric limit when translating a provider's context error. Arbitrary provider
error text MUST NOT be exposed to recover that limit. Byte-size request limits
remain HTTP `413 request_too_large`. If HTTP headers have already been sent,
the same context error MUST use the endpoint's terminal stream-error envelope
instead of a successful completion.

### 17.2 Model unknown

If a model is not in any provider's served, **declared** (`supported_models`), or recently seen model list, return 404. **(v0.9.12 clarification — runbook item 22:)** a provider's "seen" model list is the union of its served `model_id` and every model it declared in `supported_models` (SPEC-010 v1.5 R-3.3.4, authoritative; SPEC-002 v1.5.4 R-3.X.6). So a model some connected provider **declares supported but has not warmed** is *known* and falls through to § 17.3's `503 no_provider_available` (retryable), not 404 — matching the shipped `ModelKnown()` gate (#555). This changes no dispatch outcome, only the error code a declared-but-cold request receives (404 → 503).

Code:

```text
model_not_found
```

### 17.3 Model unavailable

If a model is known — served, **declared in `supported_models`**, or recently seen (§ 17.2 / SPEC-010 R-3.3.4) — but no serving-capable provider can take it, return 503. If a serving-capable provider exists but every one is full after any allowed bounded pre-dispatch slot queue, return the §7.8 capacity shed (`429`, `Retry-After: 1`) instead.

Code (both statuses):

```text
no_provider_available
```

### 17.4 Provider failure

If the selected provider fails mid-request, return 502 before response headers are sent.

Code:

```text
upstream_provider_error
```

HTTP 502 means the upstream coordinator returned an error from the selected provider. The gateway MUST forward an OpenAI-shaped error envelope with `type: "api_error"` and `code: "upstream_provider_error"`.

If the coordinator returns SPEC-002 v1.1.4 `provider_error`, the gateway MUST normalize it to SPEC-006 `upstream_provider_error`. This matches SPEC-002 v1.1.4 provider-failure close-code semantics while keeping buyer-facing gateway terminology stable.

If failure occurs after streaming headers are sent, emit an SSE error frame and `[DONE]`.

Quota settlement MUST follow Section 17.7.

### 17.5 Provider timeout

If provider exceeds timeout, return 504 before response headers are sent.

Code:

```text
provider_timeout
```

Quota settlement MUST follow Section 17.7.

### 17.5.1 Streaming request ceiling (v0.9.67)

A streaming request is bounded by a ceiling armed once at gateway first byte
of request and never re-armed: `clamp(stream_ceiling_floor_seconds +
max_tokens * stream_ceiling_per_token_ms, >= coordinator_request_seconds, <=
stream_ceiling_max_seconds)`, default maximum 3600 s. (v0.9.98) Both the
max_tokens term and the `coordinator_request_seconds` floor are first raised by
the prompt's prefill allowance, `ceil(estimated_prompt_tokens /
first_token_prefill_tokens_per_second)` seconds (SPEC-006-R026), the same
allowance the first-token phase grants; the maximum still binds, and a
`coordinator_request_seconds` above it still floors the result. The ceiling
counts from the first byte of the request and the first-token phase from the
commit of streaming headers, so admission time still counts against the
ceiling. A relay-blind envelope, whose prompt the gateway cannot see, uses its
validated `input_token_upper_bound` as the prompt estimate. A plain stream that
reaches it MUST end as specified in SPEC-006-R024 (`request_timeout`).
Structured-output streams keep the SPEC-019 AC-V2-9 300 s sub-ceiling and its
`provider_timeout` envelope. The first-token and decode-idle deadlines keep
`provider_timeout`: there the provider stalled. (v0.9.68) The first-token
deadline scales with the prompt as specified in SPEC-006-R026.

### 17.6 Streaming cancellation

When the buyer disconnects from an SSE stream, the gateway MUST cancel the upstream coordinator request within 500 ms.

The gateway MUST release concurrency reservation.

The gateway MUST append a cancellation usage or audit event and settle quota according to Section 17.7.

### 17.7 Quota refund and settlement matrix

The gateway MUST reserve quota before forwarding as defined in Section 7.2 and settle reservations using this matrix:

| Status | Completion tokens | Quota debited | Rationale |
|---|---:|---|---|
| 200 | as reported, subject to § 7.2 symmetric clamp | prompt + completion | Successful work performed; streaming `completion_tokens` symmetric-clamped within `2 < overshoot ≤ 20`: downward (#255) clamps to gateway observed (`token_source = "gateway_estimated"`); upward (#278) clamps to provider reported (`token_source = "provider_reported"`) |
| 503 | 0 | none | No provider was reached; request never forwarded |
| 500 `route_snapshot_failed` (pre-dispatch, marked no-prior-dispatch) | 0 | **none** | Coordinator failed to durably persist the SPEC-022 route snapshot before dispatching any provider; no provider was reached. Gateway refunds the reservation, writes a zero-token audit row, and passes the coordinator body through verbatim (item 18) — but **only** when the coordinator sets the POSITIVE `X-MacProvider-Settlement-No-Prior-Dispatch` marker AND the gateway saw no prior provider-billed retry. The coordinator stamps that marker centrally on **any** terminal response written while no provider has been **billably credited** in the request. "Credited" is ledger-exact, derived from two recorder signals rather than a request-log ordinal: `providerCredited` (set inside `recordRow` when a provider-bound billable row persists — `providerAssignedID != "" AND status != 503`; covers every attempt whose billing lands before the write, i.e. coordinator-internal failover attempts) and `dispatchedThisAttempt && terminalStatus != 503` (covers the current terminal attempt, whose own billing row is recorded AFTER its terminal write on the WS paths — a dispatched non-503 terminal WILL be billed, so it is left unmarked; a dispatched 503 terminal is not billed and stays marked). This supersedes the earlier `attemptN == 0` source, which over-counted non-billed 503 rows (over-charge) and incremented after the terminal WS write (under-charge). Requiring the positive marker (not the absence of a negative one) keeps a gateway-first deploy / coordinator rollback safe: an **unmarked** `route_snapshot_failed` settles on the prompt estimate per the 502 rows instead. Two cases are unmarked/settled so provider work credited in `observe` mode is not erased: (1) *coordinator-internal failover* — the marker is withheld on a `route_snapshot_failed` after an earlier credited provider (`providerCredited`); (2) *gateway retry* — the gateway retried an earlier **unmarked** response (a provider-dispatched `provider_*` 502, or a `no_provider` 503 from failover exhaustion after a billed attempt), setting `priorProviderDispatch`. A genuinely cold retried 502/503 is marked, so it does not poison a later refund. A settlement-finality header also disqualifies the refund. **Deploy the coordinator before the gateway; roll back in reverse.** **Carried limitation (documented):** on the coordinator's *write-before-bill* streaming / WS-tunneled terminal paths the marker is decided from the OUTWARD wire status, which can render a non-billable `503` (queue-full / relay-unavailable) as a `502 provider_error`. Such a response is left unmarked, so if the gateway retries it and later receives a `route_snapshot_failed`, it settles the estimate instead of refunding — the SAME behavior as pre-item-18 (where `route_snapshot_failed` was ALWAYS settled), i.e. this multi-attempt edge is pre-existing and NOT worsened by item 18. A fully ledger-exact marker on these paths requires carrying the canonical billing status (not the wire status) across every write-before-bill terminal site, or reordering terminal billing before the write; tracked as a follow-up. |
| Context cancelled (buyer disconnects mid-reservation) | n/a | none; reservation refunded before return | Gateway MUST exit silently without writing a 500 to the dead connection |
| Context cancelled (buyer disconnects at concurrency gate) | n/a | none; quota reservation refunded before return | Same as above |
| SPEC-001 null-usage error (`error_model_not_loaded`, `error_context_exceeded`, `error_queue_full`, `error_internal`) | 0 (NULL) | **none** | Provider was reached but performed no countable work; no buyer debit |
| 502 | 0 | prompt only | Provider was reached, processed prompt, then failed |
| 502 | >0 partial stream | prompt + actual completion | Provider performed partial work |
| 504 | 0 | prompt only | Provider was reached, processed prompt, then timed out |
| 504 | >0 partial stream | prompt + actual completion | Provider performed partial work |
| Client disconnect (v1.2.4+ provider) | provider-reported actual | prompt + actual completion, exact from `usage` field | Provider performed exactly this much work; report is normative per SPEC-001 v1.2.3 |
| Client disconnect (pre-v1.2.4 provider, usage absent) | byte-estimated | prompt + `ceil(bytes_emitted_so_far / 4)` completion, estimated with +/-5 tokens typical | Fallback when usage is not yet normatively guaranteed |

The gateway MUST debit only work the provider actually performed.

Under SPEC-022 enforce mode a verified request's completion debit is the coordinator finality's
completion, which SPEC-005 §6.1 clamps exactly as it clamps the provider credit, subject to the
SPEC-022 R-5.6 buyer-delivered bound.

SPEC-001 null-usage errors are distinguished from 502/504 with 0 completion (which DO debit prompt only) because the null-usage error states indicate the provider returned a structured "did not even start work" signal. SPEC-005 v0.3 § 6.9 mirrors this row with zero provider credit. H-005 reconciliation requires both sides to agree: buyer 0, provider 0.

The client-disconnect rows intentionally prefer provider-reported actuals and preserve deterministic estimation as a backward-compatibility fallback for pre-v1.2.4 providers.

#### 17.7.1 Buyer-visible terminal SSE error envelope contract (#232)

**Scope.** This clause applies to streaming fallback settlements whose `usage_events.outcome` is non-`"ok"` AND where the buyer connection remains writable at settle time (the harness-success stream surface — the buyer received an HTTP 2xx, the gateway is mid-stream, settlement happens before the response closes). The contract does NOT apply to client-disconnect rows in §17.7 where the buyer has already left the wire; those settle on the gateway side without a buyer-visible terminal frame by definition.

Streaming fallback settlements in scope MUST emit a buyer-visible OpenAI-style terminal SSE error envelope to the byte stream BEFORE the closing `data: [DONE]` frame (or before EOF for paths that cannot emit `[DONE]`):

```text
data: {"error": {"message": "...", "type": "...", "code": "<error-code>"}}
```

Constraints on the envelope:

1. The envelope MUST be a STANDALONE SSE data frame. No `choices` field. No `usage` field. Presence of either key — regardless of value shape (empty array, empty object, `null`, zero token counts) — disqualifies the frame as a terminal envelope. Additionally, top-level JSON keys and the immediate keys of the `error` object MUST be unique; duplicate `choices`, `usage`, `error`, or any immediate `error.code`/`error.type`/other `error.*` field MUST cause a spec-compliant parser to reject the frame. Duplicates deeper inside `error.*` values (e.g. inside `error.details` sub-objects, provider-metadata trees) are NOT normatively required to reject — they carry no smuggling risk against the corroboration trust gate. Trailing bytes after the object (anything other than JSON whitespace up to EOF) MUST cause rejection. (Tightened by #295: literal absence of `choices`/`usage` keys, byte-strict rejection of top-level/`error`-surface duplicates and trailing garbage — earlier "no usage field with non-zero token counts" wording allowed JSON smuggling shapes the buyer's SDK would still see as valid.)
2. `error.code` MUST be non-empty. The relationship between `error.code` and `usage_events.outcome` is normatively bound:
   - DEFAULT: `error.code` MUST equal the settled `usage_events.outcome` value. Examples of values where gateway writes both sides identically: `stream_truncated`, `stream_malformed`, `stream_output_exceeded`, `upstream_error`, `provider_timeout`.
   - PASS-THROUGH EXCLUSION: terminal envelopes the gateway FORWARDS verbatim without writing its own `usage_events` row (the SPEC-019 v0.2 pass-through allow-list, e.g. `response_byte_cap_exceeded`, `malformed_json_response`, `json_schema_validation_failed`, and the provider-emitted `provider_timeout` variant) have no settlement row to match — this mapping clause does not apply to them. Their shape/position rules still apply (per §17.7.1 clauses 1, 3, 4).
   - NAMED MAPPING EXCEPTIONS — each entry below is a named gateway divergence (gateway writes a `usage_events` row AND the buyer-visible `error.code` is different) that this clause permits explicitly:
     - `error.code = "provider_disconnected"` ↔ `usage_events.outcome = "stream_truncated"`. Reference: `writeProviderDisconnectedSSE` in `gateway/internal/router/chat_proxy.go`, which calls `writeSSEError(..., "server_error", "provider_disconnected")` for the SPEC-002 FR-B6 envelope while the gateway settles as `stream_truncated`.
     - (v0.9.54, #1570) `error.code = "upstream_provider_error"` ↔ `usage_events.outcome = "stream_malformed"` and `error.code = "provider_disconnected"` ↔ `usage_events.outcome = "stream_malformed"`. Reference: `coordinatorStreamTerminalError` in `gateway/internal/router/chat_proxy.go`. A coordinator post-commit terminal frame with code `provider_error` (normalized per §17 to `upstream_provider_error`) or `provider_disconnected` is emitted with that code, while the gateway settles the stream exactly as before, as `stream_malformed`.
     - (v0.9.67, SPEC-006-R024) `error.code = "request_timeout"` ↔ `usage_events.outcome = "provider_timeout"`. Reference: `settleIdleTimeout` in `gateway/internal/router/chat_proxy.go`. A plain stream cut by its stream ceiling tells the buyer the request ran out of time; it settles exactly as a gateway timeout always has (§17.7 504 rows: prompt plus the observed completion).
   - Any future divergence MUST be added to this list as a named mapping (with reference implementation citation) BEFORE the divergent code path ships. Unlisted divergences MUST be treated by the harness as uncorroborated overbill candidates.
3. The envelope MUST be the LAST data frame on the stream before `[DONE]` or EOF. Content frames MUST NOT follow the envelope. Additional data frames sent AFTER `[DONE]` are invisible to OpenAI-style clients; the harness MUST stop reading at the first `[DONE]` and MUST NOT count post-`[DONE]` content (envelope or otherwise) as part of buyer-side corroboration evidence. (#232 R3 SEC HIGH.)
4. Reference implementations: `writeSSEError`, `writeStructuredOutputTimeoutSSE`, `writeProviderDisconnectedSSE` in `gateway/internal/router/chat_proxy.go`.

This contract is what the harness reconciler relies on to corroborate the gateway's `usage_events.outcome` label when suppressing fallback pairs from the I1 overbill check (`GatewayOverbillVsHarnessTokens` / `GatewayOverbillVsCoordinatorTokens` / `AbsGatewayCoordinatorMismatchTokens`). Without this clause the gateway's outcome label is a trust gate: a buggy or attacker-controlled gateway could label a real overbill as `stream_truncated` to hide it from I1 (#229 R6 security HIGH → #232).

A fallback row whose buyer never saw the standalone terminal envelope MUST be flagged by the harness as an uncorroborated overbill. Future money-path code paths that intentionally settle as a fallback outcome without emitting the envelope (e.g. a future code path that closes the stream silently) MUST update this SPEC clause with a named exception and version bump — a silent broad escape clause is not permitted.

SPEC-019 structured-output terminal frames inherit this same standalone / last-data-frame / no-content-after rule when settling streaming fallback outcomes (see SPEC-019 for the structured-output specific code list).

### 17.8 Kill-switch failure mode

Kill-switch responses MUST be 503.

The error type MUST be:

```text
service_unavailable
```

The code MUST distinguish:

- `demo_paused`
- `beta_paused`

### 17.9 Wholesale partner shed

For every account, a coordinator §7.8 capacity shed (`429 no_provider_available`) MUST pass through as `429` with `retryable: true` and the gateway `Retry-After`. The gateway MUST settle it exactly like a coordinator `503 no_provider_available`: refund with a zero-token audit row when the no-prior-dispatch marker proves no provider ran, settle conservatively otherwise, and retry it under `retry_503.retry_no_provider_available`.

A coordinator `503 tool_grammar_provider_unavailable` (v0.9.64) is the same pre-dispatch shape: the gateway MUST refund it only when the no-prior-dispatch marker is present and no earlier gateway attempt of the request dispatched a provider, and MUST otherwise settle it through the finality-aware path as `upstream_provider_error`. It is passed through unchanged when refunded and is not retried.

For accounts in `auth.wholesale_account_ids` only:

- Coordinator `503 no_provider_available` MUST be rewritten at the gateway to `429` with `code: no_provider_available`, `retryable: true`, and `Retry-After`.
- Other coordinator 5xx codes are unchanged.
- HTTP 402 MUST NOT be returned on this chat path.
- The gateway MUST set `X-MacProvider-Internal-Wholesale: 1` on the service-token hop and MUST strip any client-supplied copy.

---

## 18. Acceptance criteria

### AC-1: service boundary

Verification:

1. Inspect repo tree after implementation.
2. Confirm gateway code lives under `gateway/`.
3. Confirm coordinator code remains under `coordinator/`.
4. Confirm gateway has its own build artifact.
5. Confirm gateway has its own systemd unit or deployment template.

Pass condition:

- Gateway is separate from coordinator and can be restarted independently.

### AC-2: coordinator local binding

Verification:

1. Start coordinator with SPEC-006 deployment config.
2. Run `ss -ltnp` or equivalent on Pearl VPS.
3. Confirm coordinator buyer port listens on `127.0.0.1:8443`.
4. Confirm public `/v1/*` traffic reaches gateway, not coordinator.

Pass condition:

- Coordinator buyer port is not publicly bound.

### AC-3: public endpoint allowlist

Verification:

1. Call every allowed endpoint at `api.malibu.tech`.
2. Call `/admin/foo`, `/poolz`, `/healthz`, and `/ws/provider`.
3. Inspect responses.

Pass condition:

- Allowed endpoints behave per spec.
- Disallowed endpoints do not expose coordinator internals.

### AC-4: GitHub OAuth signup

Verification:

1. Start signup from front door.
2. Complete GitHub OAuth.
3. Confirm account is created.
4. Confirm one active API key is issued.
5. Confirm full key is displayed once.
6. Refresh the console.

Pass condition:

- Full key is not redisplayed after issuance.

### AC-5: key hash storage

Verification:

1. Issue an API key.
2. Inspect SQLite database.
3. Search for full key string.
4. Confirm only hash/HMAC and prefix are stored.

Pass condition:

- Full key is absent from storage and logs.

### AC-6: OpenAI SDK compatibility

Verification:

1. Use OpenAI Python SDK with `base_url=https://api.malibu.tech/v1`.
2. Call `chat.completions.create` with a valid model.
3. Use OpenAI JavaScript SDK with the same base URL.
4. Call the same endpoint.

Pass condition:

- Both SDKs receive successful OpenAI-shaped responses.

### AC-7: streaming

Verification:

1. Send `stream: true`.
2. Confirm `Content-Type: text/event-stream`.
3. Confirm chunks arrive incrementally.
4. Confirm `[DONE]` is received.
5. Disconnect client mid-stream.
6. Confirm upstream coordinator request is canceled within 500 ms.

Pass condition:

- Streaming works and cancellation is timely.

### AC-8: quota enforcement

Verification:

1. Configure daily token quota to a small value.
2. Exhaust quota with authenticated requests.
3. Send one more request.
4. Inspect rate-limit headers.

Pass condition:

- Request returns 429 with `X-RateLimit-Reset`.

### AC-9: demo quota

Verification:

1. Send demo requests with valid `X-Demo-Token`.
2. Exhaust demo quota for one IP.
3. Send another demo request.
4. Send authenticated request from same IP.

Pass condition:

- Demo request returns 429.
- Authenticated request is evaluated against account quota, not demo quota.

### AC-10: concurrency cap

Verification:

1. Configure per-account concurrency cap to 2.
2. Start two long streaming requests.
3. Start a third request with same account key.

Pass condition:

- Third request returns 429.
- Concurrency slots release after the first two complete or cancel.

### AC-11: provider transparency

Verification:

1. Call `/v1/models`.
2. Call `/v1/status`.
3. Call chat completion.
4. Inspect headers and body.

Pass condition:

- No provider ID, hostname, IP, route ID, endpoint URL, RAM, CPU, or operator identity appears.

### AC-12: model aggregation

Verification:

1. Register three providers for one model.
2. Call `/v1/models`.

Pass condition:

- One model row appears with `provider_count: 3`.

### AC-13: status shape

Verification:

1. Register ready, draining, and unavailable providers.
2. Call `/v1/status`.

Pass condition:

- Response reports aggregate counts and model slot counts without provider identity.
- Coordinator reachable with zero ready providers returns `status: "idle"` and `degraded: false`.
- Coordinator unreachable returns `status: "down"`.

### AC-14: demo-only kill switch

Verification:

1. Set `kill_switch.demo_only=true`.
2. Send demo chat request.
3. Send authenticated chat request.

Pass condition:

- Demo returns 503.
- Authenticated request continues if capacity exists.

### AC-15: all-public-api kill switch

Verification:

1. Set `kill_switch.all_public_api=true`.
2. Send demo request.
3. Send authenticated chat request.
4. Send usage request.

Pass condition:

- Public API traffic returns 503 beta-paused response.

### AC-16: capacity Tier 1

Verification:

1. Inject capacity signal for projected monthly cost at 80% of configured budget.
2. Run monitoring job.
3. Attempt new signup.
4. Use existing key.

Pass condition:

- Signup closes.
- Existing key continues at current quota.

### AC-17: capacity Tier 2

Verification:

1. Keep Tier 1 active for simulated 7 days.
2. Keep one Tier 1 signal firing.
3. Run monitoring job.
4. Call `/v1/usage`.

Pass condition:

- Effective daily quota is reduced by 50%.
- Front door status can show capacity tightening.

### AC-18: capacity Tier 3

Verification:

1. Inject monthly cost above budget or two provider drops within 48 hours.
2. Run monitoring job.
3. Send authenticated chat request.

Pass condition:

- `kill_switch.all_public_api` is set true.
- Chat returns 503 beta-paused response.

### AC-19: feedback endpoint

Verification:

1. POST rating 4 with a request ID.
2. Repeat same POST.
3. POST invalid rating 5.
4. Inspect feedback storage.

Pass condition:

- Valid request stores one idempotent feedback event.
- Invalid rating returns 400.

### AC-20: dashboard rating widget

Verification:

1. Load the console.
2. Submit overall rating.
3. Refresh the console.
4. Call feedback summary as operator.

Pass condition:

- Rating appears as latest account rating and contributes to aggregation.

### AC-21: error envelopes

Verification:

1. Trigger each status: 400, 401, 403, 404, 429, 502, 503, 504.
2. Inspect body.

Pass condition:

- Every non-streaming error uses OpenAI-shaped error envelope.

### AC-22: append-only usage

Verification:

1. Send successful and failed requests.
2. Inspect storage operations or database rows.
3. Confirm usage events are inserted, not updated.

Pass condition:

- Usage event history is append-only.

### AC-23: sub-ms auth lookup

Verification:

1. Seed enough keys to approximate v1 expected load.
2. Run auth lookup benchmark against SQLite.
3. Capture p95.

Pass condition:

- p95 key validation is under 1 ms or launch is blocked until schema/indexes are fixed.

### AC-24: front-door migration

Verification:

1. Inspect deployed front-door network calls.
2. Confirm chat calls `api.malibu.tech/v1/chat/completions`.
3. Confirm no direct browser or Vercel call goes to `m1.malibu.tech` or `m4.malibu.tech` for the main demo.

Pass condition:

- Front door uses gateway for demo chat.

### AC-25: docs completeness

Verification:

1. Open front-door docs.
2. Check for all required docs items in Section 13.

Pass condition:

- Docs cover key issuance, models, chat, streaming, usage, errors, quota, caveats, and feedback.

### AC-26: OAuth callback URL allowlist

Precondition:

- Gateway config contains only `https://api.malibu.tech/auth/github/callback` in `auth.oauth.callback_allowlist`.

Branches:

- Branch A, matching callback:
  - Action: `GET /auth/github/callback?code=<valid-code>&state=<valid-state>&redirect_uri=https://api.malibu.tech/auth/github/callback`
  - Expected: HTTP 302 redirect response whose `Location` is the sign-in's return address with a `handoff` or `error` parameter; body MAY be empty and MUST NOT contain an OpenAI error envelope.
  - Verification: `curl -i -o /dev/null -w "%{http_code} %{redirect_url}\n" "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<valid-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | grep -Eq '^302 .*/console/auth/callback.html'`
- Branch B, mismatched callback:
  - Action: `GET /auth/github/callback?code=<valid-code>&state=<valid-state>&redirect_uri=https://evil.example/callback`
  - Expected: HTTP 400 with JSON `{"error":{"type":"invalid_request_error","code":"oauth_callback_not_allowed"}}`; no account or key is issued.
  - Verification: `curl -si "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<valid-state>&redirect_uri=https://evil.example/callback" | grep -q "HTTP/.* 400" && curl -s "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<valid-state>&redirect_uri=https://evil.example/callback" | jq -e '.error.type == "invalid_request_error" and .error.code == "oauth_callback_not_allowed"'`

Go verification: `go test ./gateway/... -run TestOAuthCallbackAllowlist`

### AC-27: token revocation latency

Precondition:

- One active `mp_*` API key exists and succeeds on `/v1/models`.

Action:

1. Revoke the key.
2. Poll `GET /v1/models` every 5 seconds starting at T+0 with the same key.

Expected outcome:

- The first revoked-key response MUST arrive by T+60s. A first 403 at T+65s fails this AC.
- Revoked-key response is HTTP 403 with JSON `{"error":{"type":"permission_error","code":"api_key_revoked"}}`.

Verification command:

```text
curl -i -H "Authorization: Bearer <revoked-key>" https://api.malibu.tech/v1/models
go test ./gateway/... -run TestKeyRevocationLatency
```

### AC-28: kill-switch persistence

Precondition:

- Gateway is running with `kill_switch.all_public_api=false`.

Action:

1. Toggle `kill_switch.all_public_api=true` through the operator path.
2. Restart the gateway.
3. Send an authenticated chat request.

Expected outcome:

- The restarted gateway reads the persisted kill-switch state.
- Chat returns HTTP 503 with OpenAI error envelope `type: "server_error"` and `code: "public_api_paused"`.

Verification command:

```text
curl -i -H "Authorization: Bearer <key>" https://api.malibu.tech/v1/chat/completions
go test ./gateway/... -run TestKillSwitchPersistsAcrossRestart
```

### AC-29: OAuth state CSRF defense

Precondition:

- A signup session has a stored OAuth `state` value generated by the gateway.

Branches:

- Branch A, forged or unbound state:
  - Action: `GET /auth/github/callback?code=<valid-code>&state=<forged-state>&redirect_uri=https://api.malibu.tech/auth/github/callback`
  - Expected: HTTP 400 with JSON `{"error":{"type":"invalid_request_error","code":"oauth_state_invalid"}}`; no account is created.
  - Verification: `curl -si "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<forged-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | grep -q "HTTP/.* 400" && curl -s "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<forged-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | jq -e '.error.type == "invalid_request_error" and .error.code == "oauth_state_invalid"'`
- Branch B, valid session-bound state:
  - Action: `GET /auth/github/callback?code=<valid-code>&state=<stored-state>&redirect_uri=https://api.malibu.tech/auth/github/callback`
  - Expected: HTTP 302 redirect response whose `Location` is the sign-in's return address with a `handoff` or `error` parameter; body MAY be empty and MUST NOT contain `oauth_state_invalid`.
  - Verification: `curl -i -o /dev/null -w "%{http_code} %{redirect_url}\n" "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<stored-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | grep -Eq '^302 .*/console/auth/callback.html'`

Go verification: `go test ./gateway/... -run TestOAuthStateCSRF`

### AC-30: OAuth scope minimization

Precondition:

- GitHub OAuth callback simulation can include granted scope metadata.

Branches:

- Branch A, allowed `read:user` scope:
  - Action: simulate a callback with granted scope exactly `read:user`.
  - Expected: HTTP 302 redirect response whose `Location` is the sign-in's return address with a `handoff` or `error` parameter; body MAY be empty and MUST NOT contain an OpenAI error envelope.
  - Verification: `curl -i -o /dev/null -w "%{http_code} %{redirect_url}\n" "https://api.malibu.tech/auth/github/callback?code=<valid-code>&state=<valid-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | grep -Eq '^302 .*/console/auth/callback.html'`
- Branch B, elevated repository, organization, gist, or write scope:
  - Action: simulate a callback whose granted scope includes an elevated scope.
  - Expected: HTTP 403 with JSON `{"error":{"type":"permission_error","code":"oauth_scope_forbidden"}}` and an audit event with `event_type: "oauth_scope_rejected"`.
  - Verification: `curl -si "https://api.malibu.tech/auth/github/callback?code=<elevated-scope-code>&state=<valid-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | grep -q "HTTP/.* 403" && curl -s "https://api.malibu.tech/auth/github/callback?code=<elevated-scope-code>&state=<valid-state>&redirect_uri=https://api.malibu.tech/auth/github/callback" | jq -e '.error.type == "permission_error" and .error.code == "oauth_scope_forbidden"'`

Go verification: `go test ./gateway/... -run TestOAuthScopeMinimization`

### AC-31: key rotation preserves history

Precondition:

- An account has usage events, quota state, and feedback history.

Action:

1. Regenerate the account's API key.
2. Query `/v1/usage` and feedback summary.
3. Use the old key and the new key.

Expected outcome:

- Usage, quota, and feedback history remain associated with the account.
- Old key returns HTTP 403 with JSON `{"error":{"type":"permission_error","code":"api_key_revoked"}}`.
- New key returns HTTP 200 from `/v1/usage` with `account_id`, `quota`, `keys`, `models`, and `rating` fields.

Verification command:

```text
curl -i -H "Authorization: Bearer <old-key>" https://api.malibu.tech/v1/usage
curl -i -H "Authorization: Bearer <new-key>" https://api.malibu.tech/v1/usage
go test ./gateway/... -run TestKeyRotationPreservesHistory
```

### AC-32: capacity tier de-escalation

Precondition:

- Tier 1 or Tier 2 is active because a deterministic capacity signal crossed threshold.

Action:

1. Move all triggering signals below hysteresis thresholds.
2. Advance fake time past the configured cooldown.
3. Run the monitoring job.

Expected outcome:

- Operator job response is HTTP 200 with JSON containing `previous_tier`, `new_tier`, and `signals_below_threshold: true`.
- An audit event records `event_type: "capacity_tier_deescalated"`, signal state, and elapsed time.

Verification command:

```text
curl -i -H "Authorization: Bearer <operator-key>" -X POST http://127.0.0.1:9443/admin/capacity-tier/evaluate
go test ./gateway/... -run TestCapacityTierDeescalation
```

### AC-33: feedback summary aggregation shape

Precondition:

- Feedback events exist across `request`, `session`, `account`, and `playground` scopes, including duplicate `request_id` ratings.

Action:

1. Call `/admin/feedback-summary?window=7d`.
2. Call `/admin/feedback-summary?window=14d`.

Expected outcome:

- Authorized responses return HTTP 200 and match the Section 11.5 schema.
- Duplicate request ratings count only the most recent event.
- Comment samples contain at most 20 recent non-empty comments.
- Missing or invalid operator auth returns HTTP 401 with JSON `{"error":{"type":"authentication_error","code":"invalid_operator_token"}}`.

Verification command:

```text
curl -i -H "Authorization: Bearer <operator-key>" "http://127.0.0.1:9443/admin/feedback-summary?window=7d"
go test ./gateway/... -run TestFeedbackSummaryAggregation
```

### AC-34: provider-pinning header strip

Precondition:

- Coordinator has at least two providers and honors `X-MacProvider-Provider` or `X-MacProvider-Session` if received directly.

Branches:

- Branch A, successful upstream:
  - Action: send a gateway chat request containing `X-MacProvider-Provider`, `X-MacProvider-Session`, and `X-MacProvider-Pref`, then capture the forwarded coordinator request.
  - Expected: forwarded request contains none of those headers; buyer response is HTTP 200 with OpenAI chat completion JSON or SSE body, and response headers contain no `X-MacProvider-Provider`, `X-MacProvider-Route`, or undocumented `X-MacProvider-*`.
  - Verification: `curl -si -H "Authorization: Bearer <key>" -H "X-MacProvider-Provider: pinned" -H "X-MacProvider-Session: pinned" -H "X-MacProvider-Pref: fast" https://api.malibu.tech/v1/chat/completions | tee /tmp/ac34-success.txt && grep -q "HTTP/.* 200" /tmp/ac34-success.txt && ! grep -Eiq '^X-MacProvider-(Provider|Route|Session|Pref):' /tmp/ac34-success.txt`
- Branch B, upstream failure:
  - Action: repeat the same request while the mock upstream returns provider failure.
  - Expected: HTTP 502 with OpenAI error envelope `{"error":{"type":"api_error","code":"upstream_provider_error"}}`; response body and headers contain no provider or route identifiers.
  - Verification: `curl -si -H "Authorization: Bearer <key>" -H "X-MacProvider-Provider: pinned" -H "X-MacProvider-Session: pinned" -H "X-MacProvider-Pref: fast" https://api.malibu.tech/v1/chat/completions | tee /tmp/ac34-error.txt && grep -q "HTTP/.* 502" /tmp/ac34-error.txt && ! grep -Eiq 'X-MacProvider-|provider_id|route_id' /tmp/ac34-error.txt && sed -n '/^{/,$p' /tmp/ac34-error.txt | jq -e '.error.type == "api_error" and .error.code == "upstream_provider_error"'`

Go verification: `go test ./gateway/... -run TestProviderPinningHeadersStripped`

### AC-35: demo token forgery rejected

Precondition:

- Gateway has `auth.demo.signing_secret` configured.

Action:

1. Obtain a valid token from `POST /auth/demo-session`.
2. Mutate the payload or signature.
3. Replay the valid token from a different IP or after expiry.

Expected outcome:

- Valid token returns HTTP 200 on allowed demo request or HTTP 201 from `POST /auth/demo-session` with JSON containing `demo_token` and `expires_at`.
- Forged, cross-IP, and expired tokens return HTTP 401 with JSON `{"error":{"type":"authentication_error","code":"invalid_demo_token"}}`.

Verification command:

```text
curl -i -X POST https://api.malibu.tech/auth/demo-session
go test ./gateway/... -run TestDemoTokenValidation
```

### AC-36: quota refund on 504 with zero completion tokens

Precondition:

- Account quota is small and coordinator can simulate provider timeout after prompt processing with zero completion tokens.

Action:

1. Send a request that reserves quota and receives 504 with zero completion tokens.
2. Query `/v1/usage`.

Expected outcome:

- Timeout response is HTTP 504 with OpenAI error envelope `type: "api_error"` and `code: "provider_timeout"`.
- `/v1/usage` returns HTTP 200 and shows prompt tokens debited, completion tokens unchanged, and reservation released.

Verification command:

```text
curl -i -H "Authorization: Bearer <key>" https://api.malibu.tech/v1/usage
go test ./gateway/... -run TestQuotaSettlement504ZeroCompletion
```

### AC-37: streaming quota reservation and settlement

Precondition:

- Gateway is running with the default 100,000-token daily quota.
- One v1.2.4+ provider and one pre-v1.2.4 provider are available in the pool, or both provider behaviors can be simulated deterministically.

Action:

1. Start a streaming request with `stream=true` and `max_tokens=200`.
2. Verify quota reservation before first upstream byte.
3. Complete the stream with provider-reported actual usage.

Branches:

- Branch A, v1.2.4+ provider actuals:
  - Action: route the same streaming call to the v1.2.4+ provider; buyer disconnects after receiving about 30 completion tokens, about 120 bytes.
  - Expected: buyer stream starts with HTTP 200 and `Content-Type: text/event-stream; charset=utf-8`; gateway sends `cancel_request`; provider `inference_response_end` has `status:"cancelled"` and `usage={prompt_tokens:N, completion_tokens:30, total_tokens:N+30}`; `/v1/usage` returns HTTP 200 with daily quota decremented by exactly `N+30`.
  - Verification: `curl -i -N -X POST -H "Authorization: Bearer <key>" -H "Content-Type: application/json" -d '{"model":"<model>","stream":true,"max_tokens":200,"messages":[{"role":"user","content":"count slowly"}]}' https://api.malibu.tech/v1/chat/completions & sleep 2 && kill %1; curl -s -H "Authorization: Bearer <key>" https://api.malibu.tech/v1/usage | jq -e '.daily_used == <expected_exact>'`
- Branch B, pre-v1.2.4 provider fallback estimation:
  - Action: route the same streaming call to the pre-v1.2.4 provider; buyer disconnects after about 120 bytes of SSE chunk content.
  - Expected: buyer stream starts with HTTP 200 and `Content-Type: text/event-stream; charset=utf-8`; gateway sends `cancel_request`; provider `inference_response_end` has `status:"cancelled"` and omits `usage`; gateway estimates `ceil(120/4) = 30` completion tokens; `/v1/usage` returns HTTP 200 with daily quota decremented by `N+30`, with +/-5 token tolerance acknowledged for real text.
  - Verification: `curl -i -N -X POST -H "Authorization: Bearer <key>" -H "Content-Type: application/json" -d '{"model":"<model>","stream":true,"max_tokens":200,"messages":[{"role":"user","content":"count slowly"}]}' https://api.malibu.tech/v1/chat/completions & sleep 2 && kill %1; curl -s -H "Authorization: Bearer <key>" https://api.malibu.tech/v1/usage | jq -e '.daily_used >= <expected_estimated_minus_5> and .daily_used <= <expected_estimated_plus_5>'`

Expected outcome:

- Concurrent requests cannot oversubscribe the daily quota during the stream.
- Successful stream returns HTTP 200 with `Content-Type: text/event-stream; charset=utf-8`, emits `data: {json}\n\n` chunks followed by `data: [DONE]`, and settles to provider-reported usage subject to the § 7.2 symmetric clamp (#255 downward + #278 upward). The symmetric clamp shares the same `2 < overshoot ≤ 20` pure-absolute window in both directions but settles in opposite directions: downward gaps (reported > observed, in window) clamp DOWN to observed with `token_source = "gateway_estimated"`; upward gaps (observed > reported, in window) clamp UP to reported with `token_source = "provider_reported"`.
- Branch A releases concurrency and records usage source as `provider_reported` in two cases: (i) NO clamp fires (overshoot ≤ 2 in either direction, or > 20 downward), or (ii) the #278 upward clamp fires in-window (gateway estimate was inflated; provider tokenizer wins).
- Branch B releases concurrency and records usage source as `gateway_estimated` in two cases: (i) the #255 downward clamp fires in-window (provider over-reported; gateway estimate wins), or (ii) upward case with `overshoot > 20` (likely stream truncation / zero-report fraud; gateway estimate wins).
- `/v1/usage` returns HTTP 200 with reservation released and daily token fields reflecting settlement.

Verification command:

```text
go test ./gateway/... -run TestStreamingQuotaReservationSettlement
```

### AC-NULL-USAGE-REFUND: null-usage errors refund full reservation

Precondition:

- Account quota is small and coordinator can simulate both a SPEC-001 null-usage error and a non-null 502/504 zero-completion failure.

Action:

1. Send a request that reserves quota and receives HTTP 502 backed by SPEC-001 `error_model_not_loaded` with NULL usage.
2. Query `/v1/usage`.
3. Send a separate 502 zero-completion fixture that is not a SPEC-001 null-usage error.
4. Query `/v1/usage` again.

Expected outcome:

- The SPEC-001 null-usage error releases the full reservation and debits 0 prompt and 0 completion tokens.
- The non-null 502 zero-completion fixture debits prompt only per § 17.7.

Verification command:

```text
go test ./gateway/... -run TestNullUsageErrorRefundsReservation
```

---

## 19. Audit categories

SPEC-006 inherits SPEC-002 audit discipline and adds gateway-specific categories.

Required audit categories:

- A: identity correctness.
- B: API key secrecy.
- C: quota arithmetic.
- D: concurrency reservation lifecycle.
- E: rate-limit header accuracy.
- F: kill-switch activation latency.
- G: OAuth flow correctness.
- H: demo-token abuse resistance.
- I: provider transparency and header scrubbing.
- J: OpenAI compatibility.
- K: streaming cancellation.
- L: append-only storage invariants.
- M: sub-ms auth lookup evidence.
- N: capacity-tier mechanical execution.
- O: feedback idempotency and aggregation.
- P: front-door contract correctness.
- Q: docs completeness.
- R: no payment/donation leakage.
- S: coordinator charter preservation.
- T: integration tests for real user-shaped web/API paths.
- U: SPEC-003 v0.7 shell-script integration category inheritance: shell-script paths that touch real OS resources such as tty, file descriptors, ports, filesystem layout, or JSON over loopback need integration tests that actually exercise them, not code review alone. This applies to gateway operational scripts for deployment, backup, and kill-switch toggling via shell.
- V: sticky affinity account isolation, lifecycle, and disclosure parity when `routing.sticky_enabled: true`.
- Y: expectation drift between roadmap and current enforcement.

Category Y means SPEC-006 documents future Tier 2 capabilities, including hardware attestation, encrypted provider execution, and model catalog enforcement, as roadmap targets. Audit cycles MUST verify that spec text, front-door copy, API docs, error messages, and external positioning material do NOT promise these capabilities as currently shipping.

The discipline is:

- Tier 1 properties are normative.
- Tier 2 properties are roadmap: out of scope, but discussable as future.
- Anything that conflates the two is a MAJOR finding.

Reference: 2026-05-29 independent security audit H-001. The language "Your prompts never touch AWS, GCP, or Azure" is technically true but invites buyers to infer providers cannot see prompts. Both Tier 1 and Tier 2 statements must hold simultaneously; either-or framing is the drift class to catch.

Audits MUST explicitly check configured and unconfigured branches for production gates.

This inherits the SPEC-002 v1.1.4 anti-pattern lesson: an always-non-nil gate can look tested while the configured branch is broken.

When `routing.sticky_enabled: true`, audits MUST verify sticky disclosure parity everywhere the § 1.6 disclosure appears: the signup flow, single-page docs, `/v1/models tier1_disclosure.sticky_affinity`, and any operator-distributed SDK README. Audits MUST also verify the default branch: with `routing.sticky_enabled: false`, no **sticky-affinity** key is derived or forwarded on `X-MacProvider-Internal-Conv`, no sticky-specific buyer-visible routing posture is implied, and v0.7 buyer-visible *routing* behavior is preserved. Auto-prefix `X-MacProvider-Internal-Conv-Cache` keys and `tier1_disclosure.prefix_cache` are the v0.9.28 exception and MUST be present on that default branch.

---

## 20. Operator questions

Most decisions are locked.

The following implementation details remain genuinely open:

1. Which email provider, if any, has the lowest practical free-tier operator cost for v1 magic links?
2. (Answered in v0.9.95: the console is the account UI.)
3. Should token estimation use a lightweight tokenizer package in Go or a deterministic byte/word heuristic until provider usage is reliable?
4. Should runtime kill-switch toggling use config file reload, SQLite runtime config, or an operator admin endpoint first?
5. What exact public copy should the beta-paused and signup-closed states use?

These questions do not block the normative architecture.

They MUST NOT reopen the locked decisions in Section 2.

---

## 22. Production launch gate checklist

Adapted from the 2026-05-29 independent security audit's "Production Gate Recommendations" section.

The operator MUST execute all 9 items before SPEC-006 v0.8 is deployed to production with public buyer access at `api.malibu.tech`. PG-9 is conditional and applies before, not after, flipping `routing.sticky_enabled: true` in production.

1. Provider tokens MUST be mandatory in production. [SPEC-002 v1.1.5 § 7.X PG-1]
2. Provider WebSocket endpoints MUST be shielded by proxy-level rate limits and connection caps. [SPEC-002 v1.1.5 § 7.X PG-2]
3. The public gateway MUST expose only buyer API endpoints; it MUST NOT expose coordinator internals. [SPEC-002 v1.1.4 § 7 nginx routing block]
4. Advertised provider concurrency MUST equal enforced runtime concurrency. [SPEC-001 v1.2.4]
5. Model identity MUST be either cryptographically verified or clearly labeled as provider-reported. [§ 5.3 above]
6. Buyer disconnect, provider disconnect, timeout, and cancellation MUST produce exactly one accounting outcome. [§ 7.2 + § 17 in v0.5; SPEC-001 v1.2.3 § 6.6 cancel-usage]
7. Tier 1 documentation MUST clearly state that provider-side prompts are plaintext to the provider runtime. [§ 1.6 above]
8. Default mode MUST NOT claim privacy, attestation, or hardware trust until the corresponding enforcement is live. The opt-in SPEC-049 privacy class is governed by its separate claims and limitations. [§ 1.6 above]
9. Sticky affinity disclosure parity MUST be complete before `routing.sticky_enabled` is set to `true` in production: the v0.8 § 1.6 and § 5.3.1 sticky disclosure language MUST appear in (a) the signup flow, (b) the single-page docs, (c) `/v1/models tier1_disclosure.sticky_affinity`, and (d) any SDK README the operator distributes. Operators who keep `routing.sticky_enabled: false` do NOT need to surface sticky-specific language. [§ 1.6 + § 5.3.1 above]

This checklist is the operator-side counterpart to SPEC-006 v0.8's spec-side disclosure language. Together they implement the audit's recommendation: keep Tier 1 narrow, explicit, and operationally hardened, while treating provider-private prompts, attestation, model integrity, sticky privacy disclosure, and marketplace-grade settlement as separate launch gates.


## SPEC-006-R023 — Trusted routing ownership identity

Every buyer inference hop (Chat Completions, translated Responses/Messages,
and relay-blind reservation/consume/dispatch) MUST derive account identity
from authenticated credentials and the gateway database. All GitHub identities
linked to that account MUST be read, without choosing only the first link.
The gateway MUST overwrite the internal routing identity header defined in
SPEC-002-R008; buyer-supplied copies MUST never cross the proxy boundary.
Successful no-link and lookup failure are distinct (`none` and `unavailable`).
Unavailable or malformed authoritative identity MUST never become a no-link
success. Wallet sessions use the persisted owning account; demo subjects have
no OAuth link. The coordinator rechecks its provider ownership before every
dispatch, including retries and resumed encrypted reservations.

These checks apply identically to streaming and non-streaming requests and
preserve supported tool-call and tool-result envelopes. Connected-app fixtures
prove only the covered API behavior; they do not establish installed-client
compatibility, additional model qualification, or private transport for
Responses/Messages.


## SPEC-006-R024 — Streaming request ceiling and explicit cut

The gateway MUST bound every streaming chat completion with the §17.5.1
ceiling. `timeouts.stream_ceiling_max_seconds` defaults to 3600 s; SPEC-002-R009
keeps the coordinator walls at or above it. When the ceiling cuts a stream
that is not structured output, the gateway MUST cancel the coordinator
request, MUST drop a partial SSE line the cut tore, MUST close an SSE event
whose blank-line separator had not arrived, and MUST write a standalone
terminal envelope as the last event, followed by
`data: [DONE]`:

```text
data: {"error":{"message":"Request reached the streaming time limit of <N> s and the response is incomplete; lower max_tokens or shorten the request","type":"api_error","code":"request_timeout","retryable":false}}
```

On `/v1/messages` the same code reaches the buyer as an Anthropic SSE
`event: error` (`type: api_error`, `code: request_timeout`,
`retryable: false`). Settlement MUST follow §17.7 for a gateway timeout with
partial output: `usage_events.outcome = "provider_timeout"`, prompt plus the
gateway-observed completion, under the §17.7.1 named mapping. No new money
outcome is introduced. The gateway MUST send the coordinator the absolute
ceiling as `X-MacProvider-Internal-Stream-Deadline-Unix-Ms` on authenticated
plain streams only, so the coordinator request log can label the cut
(SPEC-002-R009). The gateway MUST refuse a configuration whose
`quotas.reservation_max_age_hours` does not exceed the longest request bound
(the larger of the stream ceiling and the effective non-streaming wall) by at
least 60 s, so no quota reservation expires before its request settles.


## SPEC-006-R025 — Responses reasoning round trip

`POST /v1/responses` is a stateless facade over Chat Completions
(`store:false`). It MUST carry the model's reasoning in both directions.

Output. When the provider returns `message.reasoning_content` (streaming:
`delta.reasoning_content`, SPEC-018 §3.12), the response MUST contain one
`reasoning` output item per contiguous run of reasoning, placed before the
message, `function_call` and `custom_tool_call` items that follow it:

```json
{"id":"rs_<response suffix>","type":"reasoning","summary":[],
 "content":[{"type":"reasoning_text","text":"<reasoning>"}]}
```

`summary` is always present (Codex CLI requires it to parse the item); no
summary is generated. No `encrypted_content` is emitted. Streaming emits
`response.output_item.added`, `response.content_part.added`,
`response.reasoning_text.delta` per chunk, then `response.reasoning_text.done`,
`response.content_part.done` and `response.output_item.done`, and closes the
item before the first message or call item opens. Reasoning that arrives
after a message or call item opened is not returned (it would follow the
output it did not lead to). A stream that ends or fails during reasoning
closes the item before its terminal event (`response.completed`,
`response.incomplete` or `response.failed`). A stream whose upstream closes with
neither `[DONE]` nor a `finish_reason` MUST end in `response.failed` with
`error.code` `invalid_provider_response` and MUST NOT emit
`response.completed` (v0.9.79). Inline `<think>` text in
`content` remains stripped from the message and is not converted.
`usage.output_tokens_details.reasoning_tokens` MUST equal the provider's
`completion_tokens_details.reasoning_tokens` when it lies in
`[0, completion_tokens]`, else 0. Input, output and total token counts, the
usage row and settlement MUST be identical to the same response without
reasoning: reasoning tokens are already part of `completion_tokens`.

Input (`/v1/responses`). A `reasoning` input item MUST NOT be a 400. Its text is the
`reasoning_text`/`text` parts of `content`, or, when those are empty, the
`summary_text` parts of `summary`; other part types and `encrypted_content`
are ignored (`encrypted_content` is never decoded). Consecutive reasoning
items join with a newline. The text MUST be set as `reasoning_content` on the
next chat message built from the input when that message is an assistant
message (from `message`, `function_call` or `custom_tool_call`); if a user,
system or tool message comes first, it is dropped. It is never attached to a
non-assistant message. Coordinator validation and provider dispatch MUST
forward assistant `reasoning_content` unchanged, and the provider passes it to
the loaded template (SPEC-018 §3.12).

Input (`/v1/messages`). The text of an assistant message's `thinking` blocks
(joined with a newline) MUST be set as `reasoning_content` on the chat
assistant message built from that Anthropic message. `signature` is not
checked (this gateway emits an empty one, and Anthropic SDK clients echo
whatever they received); `redacted_thinking` `data` is opaque and dropped.

Input (`/v1/chat/completions`). Assistant `reasoning_content` MUST reach the
provider unchanged.

Security (all three surfaces). The reasoning text is the buyer's own conversation history. A
client can author any `reasoning` text, exactly as it can already author any
assistant message or `reasoning_content` on Chat Completions; it gains no
capability. It is plain text inside the existing request-body cap (§17.1) and
is counted by the prompt-token estimate like any other body string, so no
separate bound applies. The provider sees it as plaintext like the rest of the
prompt (Tier 1, §1.6).

Codex CLI 0.163 (`wire_api = "responses"`, custom provider) records items from
`response.output_item.done`, requires `summary`, and sends a reasoning item
back with its `reasoning_text` content and `encrypted_content: null`, so this
shape round-trips without an encrypted carrier.


## SPEC-006-R026 — Long-prefill streaming: keepalives and prompt-sized first token

Agent harnesses send first turns of 80k+ tokens; a provider that prefills at
a few hundred tokens per second needs minutes before its first token.

Keepalives. Every authenticated streaming response on `/v1/chat/completions`,
`/v1/responses` and `/v1/messages` (on both coordinator and routed paths) MUST
receive keepalives every 15 s from the moment the gateway commits streaming
headers until the stream's `[DONE]` or end: `: keepalive` SSE comment lines on
`/v1/chat/completions` and `/v1/responses`, and valid Anthropic SSE `event: ping`
(`data: {"type":"ping"}`) frames on `/v1/messages` (v0.9.111). Wholesale
accounts also receive one at once (their existing contract); for every other
buyer the first comes after one interval, so a stream that finishes sooner is
byte-identical to before. The Responses and Messages translators write the
keepalive between whole translated events, never inside one. Keepalives are not
content: they never re-arm the first-token or decode-idle deadlines.
A SPEC-049 privacy-class stream is the one exception (v0.9.187): on all three
endpoints its keepalive is a bare empty line, never a `: keepalive` comment or
an `event: ping` frame, because SPEC-049 §4.8 lets the gateway send a privacy
buyer only data lines and empty lines. It follows the same schedule, and a
blank line from upstream reaches that buyer as a bare empty line.

Decode progress (v0.9.72). Every streaming request to the coordinator MUST
carry `X-MacProvider-Decode-Progress: 1`. The coordinator then writes a
`: macprovider-decode-progress` comment line while the provider generates
output it holds back (SPEC-001-R015). The gateway MUST consume that line and
never forward it, so the buyer's bytes are unchanged. It is decode progress,
not content: it re-bases an armed decode-idle deadline as a content frame does,
but it never arms decode-idle, never disarms the first-token phase and never
counts toward billing estimates or TTFT. Bound: the provider and the
coordinator each send it at most once per second, and the stream ceiling still
applies from the first byte of the request.

Shared-prefill decode-idle (v0.9.72). A row on a shared provider can wait while
another row prefills the whole served context. The decode-idle deadline MUST
therefore be the larger of `streaming_idle_ms` and `ceil(served_context_tokens /
first_token_prefill_tokens_per_second)` seconds, the second term capped by
`timeouts.decode_idle_shared_prefill_max_ms` (default 60000). When the served
context is unknown the cap applies. Setting the cap to 0, or
`first_token_prefill_tokens_per_second` to 0, leaves `streaming_idle_ms`; the
cap does not change first-token scaling. With the defaults the allowance is
60 s for any served context of 6,000 tokens or more.

First-token deadline. The first-token phase (armed when streaming headers
commit) MUST be `first_token + ceil(estimated_prompt_tokens /
first_token_prefill_tokens_per_second)` seconds, never above
`stream_ceiling_max_seconds` (a `first_token` above the ceiling is clamped to
it), where `first_token` is the existing
`FirstTokenTimeout` and the estimate is the gateway's prompt estimate (body
bytes / 4 plus image allowances). `first_token_prefill_tokens_per_second`
defaults to 100 (DeepSeek-V4 prefills about 280 tok/s on a Studio, so this
covers a 2.8x slower provider); 0 disables scaling. Bound: the stream ceiling
still applies from the first byte of the request (since v0.9.98 it includes
the same prefill allowance, §17.5.1), and a buyer can extend its
own first-token wait only by sending a longer prompt, which the request-body
cap (§17.1) and its prompt billing already bound. Example: `first_token`
300 s and a 131k-token prompt give 1611 s.

## SPEC-006-R027 — Rollout buyer hold

A runtime rollout restores the pre-cutover databases when it fails. Rows a
real buyer wrote after the cutover must never be inside that window, so the
updater needs to keep real buyers out while it can still restore, and to drain
in-flight work under steady traffic.

The gateway MUST keep a buyer hold in process memory only. It MUST be off when
the process starts, unless the process environment sets
`MACPROVIDER_GATEWAY_START_BUYER_HOLD=1`. The Pearl updater sets that variable
in a runtime systemd drop-in for the gateway unit while a database restore is
still possible, so every gateway start in that window (a systemd restart
included) starts held. It removes the drop-in at the commit point, at rollback
before the previous binaries start, and in its reconcile.

`POST /admin/buyer-hold` MUST require the operator key, exactly like
`/admin/kill-switch`. Body: `{"active": true|false, "admit_api_key_sha256":
"<64 hex>"}`. The admitted hash is valid only with `"active": true` and is
cleared when the hold is turned off. Any other body is `400`
`invalid_buyer_hold`. `GET /admin/buyer-hold` with the operator key MUST report
`{"ok": true, "buyer_hold": {"active": bool, "canary_admitted": bool}}` and
change nothing; the updater uses it to prove the operator key before it stops
anything.

While the hold is on, every request except `/admin/*`, `/v1/status`, `/healthz`,
`/readyz` (v0.9.156), `/metrics` and the email unsubscribe link MUST be answered `503` with `Retry-After: 30` and the endpoint's
error envelope with `type: "server_error"`, `code: "public_api_paused"`,
`retryable: true`, unless its `Authorization: Bearer` token hashes (sha256) to
the admitted value. The check runs when a request arrives, so requests already
in flight, streams included, MUST run to completion.

`/healthz` MUST report the state as the boolean `buyer_hold`.

Bound: the hold has no timer. While the drop-in exists, a gateway restart
starts held again, so a rollout that dies leaves buyers held until one of
these happens:

- the updater's reconcile (the apply unit's `ExecStopPost`, or the
  `release_buyer_hold` step of `scripts/ops/station-runtime.sh`) finishes or
  rolls back the transaction and releases the hold;
- a gateway restart after the drop-in is gone;
- a reboot, which clears the runtime drop-in.

When the candidate keeps the live database schema, the updater releases the
hold as soon as the candidate starts and journals that the live databases are
kept. A later rollback then keeps row-level data the candidate wrote (ledger,
billing, reservation, request log). The previous binary reads it, because the
schema is unchanged.

## SPEC-006-R028 — Gateway serving telemetry quantities

The gateway's demand row (`demand_events`) records how a request was served,
as the gateway saw it. These are telemetry quantities. They are measured at a
different place, from a different start, over different deltas than the
coordinator's routing quantities, so they carry their own names.

Definitions. All times are the gateway's own clock.

- **Gateway request start** is the instant the gateway's chat handler starts
  for the request, the SPEC-019 v0.2 wall-clock zero point. Request-side
  surface conversion runs after it; response-side conversion runs after delta
  receipt and is excluded.
- An **upstream delta** is one `data:` frame of the coordinator's Chat
  Completions stream, read by the gateway before any surface conversion. Its
  receipt instant is when the gateway reads it. The gateway writes each frame
  to the buyer before it reads the next, so receipt instants include buyer
  write backpressure.
- The gateway keeps per-request `<think>` state for each choice's `content`,
  exactly as the Responses and Messages adapters do: text between `<think>`
  and `</think>` is reasoning, text outside it is answer. Some model families
  cannot split their thinking out of `content` (§5.3 `capabilities.reasoning`).
- A **reasoning delta** has `choices[].delta.reasoning_content` with
  non-whitespace text, or non-whitespace `content` text inside
  `<think>`…`</think>`. An empty think block (`<think>\n\n</think>`, as a
  model with thinking off emits) is not a reasoning delta.
- An **answer delta** has non-whitespace `choices[].delta.content` text
  outside `<think>`…`</think>`, a `refusal` or `text` with non-whitespace
  text, or a `choices[].delta.tool_calls[]` entry or `function_call` with a
  non-empty function name or arguments. A `tool_calls[]` entry that carries
  only an index is not. Text before a `</think>` with no opener is outside a
  think block and counts as answer, as in the adapters. One frame can be both
  a reasoning and an answer delta. Role-only frames, usage-only frames, SSE
  comments (decode-progress and keepalive included), terminal error envelopes
  and relay-blind opaque frames are neither.
- **Estimated answer tokens** are the bytes of the answer text (`content`
  outside `<think>`, `refusal`, `text`, each tool call's name once per
  choice and tool-call index, and tool-call arguments re-encoded as compact
  JSON with every number in its shortest spelling, or at their raw length when
  they are not one JSON value), divided by 4 and rounded up: the
  SPEC-002-R005 output estimate rule applied to answer text only.
  Whitespace-only visible text adds its bytes only once an answer delta has
  been seen. The estimate is bounded: choice indexes from 16 on share one
  think state, and past 64 distinct tool calls, or 1 MiB of held arguments,
  further tool-call bytes count at their raw length without being held. A
  stream past these bounds is estimated less exactly, never rejected.

The gateway MUST record, for a request whose coordinator response carries
`X-MacProvider-Streaming-Mode: incremental`:

- `gateway_first_reasoning_ms`: gateway request start to the receipt of the
  first reasoning delta. Absent when no reasoning delta arrived.
- `gateway_first_answer_ms`: gateway request start to the receipt of the
  first answer delta. Absent when no answer delta arrived.
- `gateway_output_rate`: estimated answer tokens minus 1, divided by the
  window from the receipt of the first answer delta to the receipt of the
  last answer delta, in tokens per second (stored in millitokens), clamped at
  2000 tokens per second, the coordinator's decode-rate ceiling. Absent when
  the estimate is below 8 or the window is under 50 ms.

`gateway_output_rate` is an estimate on the same basis for every model
family. No provider-reported token count enters it: completion token counts
differ between families (a Harmony model reports its final channel only,
SPEC-018 AC-60). It is the answer rate the gateway observed, buyer write
backpressure included. The provider-reported completion and reasoning token
counts stay on the same row as labels only.

Under any other streaming mode (`buffered_kill_switch`,
`buffered_provider_downgrade`, `buffered_tool_selection`, SPEC-018 AC-45), or
without the header, all three are absent: the first delta follows the whole
generation. A non-streamed request records none of the three for the same
reason. Relay-blind and privacy-class requests write no demand row. Absent means stored as SQL `NULL`, never `0`,
so an aggregate cannot mistake a missing sample for a fast one.

The three quantities are the same on Chat Completions, Responses and Messages,
because all three read the same upstream stream. A Messages request without
`thinking` still records `gateway_first_reasoning_ms` when the provider
reasoned, even though the buyer does not see that reasoning.

Labels. A row carries labels. A label describes a sample. It MUST NOT enter
any of the three quantities above, and it MUST NOT enter any routing input.

- `streaming_mode` is the validated `X-MacProvider-Streaming-Mode` value, or
  empty when absent or outside the SPEC-018 AC-45 vocabulary.
- `serving_engine` is the `engine` member of the coordinator's
  `X-MacProvider-Route-Trace`, taken only after the value passes the exact
  SPEC-002-R007 grammar check of SPEC-006-R020: `general_mlx`,
  `continuous_batching`, `native_mtp` or `unknown`. A missing or invalid trace
  stores `unknown`. It names the engine family of the first-selected
  provider. It does not describe a coordinator failover target, whether this
  request actually ran batched or with MTP, the active row count, or a shard
  group. It differs from the existing `engine_class` column, which records the
  runtime class the buyer selected with `X-MacProvider-Engine-Select`
  (SPEC-006-R016) and is empty when the buyer selected none.
- Provider-reported timing (the provider usage fields
  `macprovider_queue_ms`, `macprovider_first_token_ms`,
  `macprovider_first_answer_ms` and `macprovider_decode_ms`), when present in
  valid provider usage (streamed or not), is stored as a label only when each value is an
  integer from 0 to 3600000; any other value stores absent. A later usage
  frame without a field keeps the last value reported for it.
- `served_path` and `served_rows` come only from the coordinator's internal
  `X-MacProvider-Internal-Served-Path` (SPEC-002-R007), read from the response
  headers and, once the body has been read to its end, from the response
  trailers; a valid trailer value replaces a header value. A value that does
  not match the SPEC-002-R007 grammar byte for byte is ignored. `served_path`
  stores `serial`, `continuous_batching`, `native_mtp`, `shard_group` or
  `unknown`, and `served_rows` stores 1..256, or absent when `served_path` is
  `unknown`. With no valid value both are absent (SQL `NULL`). They describe
  the provider attempt that served the request, after any failover, where
  `serving_engine` describes the first selection. The value is the provider's
  own report, checked by the coordinator only for consistency with the
  provider's own profile; it is self-reported and unverified. Relay-blind and
  privacy-class requests write no demand row, and the gateway ignores the
  value on a relay-blind response, so they never carry it.
- Both columns are added idempotently to fresh and existing tables (a
  duplicate-column error on a concurrent add is tolerated), with no schema
  version change. A CHECK cannot be changed on an already migrated table, so
  the `served_path` vocabulary is enforced by the gateway at insert, not by
  the column: the column only bounds the length (`served_path IS NULL OR
  length(served_path) <= 32`), and the store maps a path outside the
  vocabulary to `unknown`. `served_rows` has the bound `served_rows IS NULL
  OR served_rows BETWEEN 1 AND 256`; the store stores a count outside it, or
  any count with `unknown`, as absent.
- The served-path value MUST NOT reach a buyer: it is in the
  `X-MacProvider-*` namespace the gateway removes from every buyer response,
  the gateway forwards no coordinator trailer, and a buyer-supplied
  `X-MacProvider-Internal-Served-Path` request header is stripped at ingress
  with every other `X-MacProvider-Internal-*` header. The row count says how
  many requests shared a provider, so it is never added to usage, the route
  trace, a receipt, the gateway's request log line or any buyer-facing
  endpoint.
- Known gaps. Both are absent until providers on a CLI that sends
  `served_path` are serving, on the HTTP-forwarding path, and when the
  coordinator wrote no value. A streamed request reads the trailer only when
  the gateway reads the stream to its end: on every surface (Chat
  Completions, Responses, Messages) it drains to the end after its terminal
  event only when the coordinator declared settlement-finality trailers and
  the attempt has a route snapshot, which it does for a gateway that
  negotiated them under its service bearer and an account context. Without that declaration, or when the drain stops at
  its 5 s or line-size bound, an incrementally streamed request stores
  absent. A profile change between dispatch and completion can turn a genuine
  report into `unknown`.

The stored `serving_engine` and `streaming_mode` vocabularies equal the
validators' vocabularies. The store maps any other value to `unknown` or
empty, so a value added to a validator alone never loses the row.

Aggregates. p50 and p95 of `gateway_first_reasoning_ms`,
`gateway_first_answer_ms` and `gateway_output_rate` MUST be available per
requested model and `serving_engine`, over successful rows in a time window.
Each is the nearest-rank value over the non-absent values: with `n` samples
in ascending order, the value at rank `(p × n + 99) / 100` in integer
arithmetic, with the sample count. p50 is null below 5 samples and p95 below
20. The `unknown_model_id` and `invalid_model_id` buckets are excluded,
because they pool different models. They are read with
`GET /admin/demand-latency?window=24h|7d|14d` (default `24h`), which requires
the operator key exactly like `/admin/feedback-summary` and reads through the
gateway's read-only database handle. The response names no provider id and no
buyer hash. No buyer-facing endpoint serves them.

The same read returns `served_path_cells`: the same three quantities per
requested model, `served_path` and `served_rows_band` (`1`, `2-4`, `5-8`,
`9-16`, `17+`, or `unknown` when `served_path` is `unknown`), with the same
percentile rule, small-sample nulls and window, over successful rows that
carry a `served_path`. The existing `cells` array keeps its key (`model`,
`serving_engine`) and its members, so a reader of it is unaffected. A band,
not the exact row count, is returned so a cell holds enough samples for a
percentile. `served_path_cells` are not qualification or campaign goal-metric
evidence; SPEC-048 R015 is.

Legacy fields. The demand-row `time_to_first_token_ms` and
`output_tps_millitokens` keep their pre-R028 values and are legacy: the first
ends at the first output delta (reasoning included) or falls back to the sum of
coordinator phase headers, and the second divides the provider-reported
completion count by the coordinator's first-byte-to-done header. New reports
MUST use the R028 quantities.

Non-normative note. These are not the SPEC-002-R005 quantities. Routing TTFT
starts at provider dispatch start, ends at the first delivered content or tool
call, and ignores reasoning. The routing decode rate uses the same output
estimate rule but the coordinator's own delivery clock and output. The R028
quantities live only in the gateway's demand rows and its operator read.
Nothing in the gateway sends them to the coordinator, so they never reach the
routing performance store.

## SPEC-006-R029 — Hosted swarm caps and per-seat latency

`POST /v1/swarm/completions` and `POST /v1/swarm/batch/completions` run a
buyer's agents as seats. Each seat is one Chat Completions request on the
buyer's account, metered and billed like any other.

**`provider`.** A non-empty `provider` field, at the top level or on an entry of
`agents`, is `400` `unsupported_parameter` with `param: "provider"`, before any
seat runs (§5.4.6 item 5). `null`, `{}` and `[]` are accepted. A repeated or
case-variant name is checked at every occurrence.

**Caps.** Both endpoints accept two optional integers, `max_total_tokens` and
`max_total_usd_micro`. The second is in millionths of a US dollar. `0` or
absence means no cap; a negative value is `400` `invalid_swarm_spec`, and a
value that is not an integer is `400` `invalid_request_body`. When both are
set, both apply.

A cap covers one call: one swarm completion, or one whole batch. Calls that
reuse a `swarm_id` each have their own cap. `GET /v1/swarms/available` lists the
caps the gateway enforces in `caps`. A client that relies on a cap MUST check it
there first, because a gateway from before v0.9.93 ignores `max_total_usd_micro`.

While a cap is set:

1. Seats run one at a time, across every task of a batch, so seats cannot pass
   the cap together.
2. Once any seat of the call ends without complete usage (a failed, cancelled,
   duplicate or unpriced seat included), no further seat starts.
3. A seat held back by a cap does not run and has no entry in `seats`. The
   response reports `budget_reached: true`, and `status` is `budget_exceeded`
   unless every seat that ran failed. `budget_reached` is also `true` when a cap
   is used up, or usage is incomplete, after the last seat. A call in which no
   seat ran reports complete totals of 0.
4. A council whose judges did not all run because of a cap is `FAIL`, whatever
   the others answered.

**Dollar cap.** The gateway prices each seat from the coordinator's
`/v1/rate-card`. It reads the card for the call's first seat and again after every
dispatched seat. Only seats the cap refused in between share one read, and a read
is never shared between calls or taken from the public feed cache. The
seat's row is the one for its model id, then for its normalized model key. The
`default` row MUST NOT be used. The price is unknown when there is no row, or
when a rate, `global_multiplier_ppm` or `usd_per_million_credits` is missing or
not positive. A seat with an unknown price MUST NOT be dispatched. It is
reported as failed with `http_status` `400` when the rate card has no usable
price for the model, and `503` when the rate card could not be read. Pool models
(§5.4.3) have no rate-card row, so they are not supported with a dollar cap.

The cost of a number of tokens is the list-price gross (SPEC-005 §11.7, with no
prompt-cache discount) rounded up to a whole credit, then converted to
micro-dollars and rounded up again, so it is never below the list-price gross at
the rates the gateway read. Money is computed in integers and exact fractions,
never floating point.

A seat's upper bound is the cost of its §7.2.1 prompt reservation at the prompt
rate, plus its output limit at the higher of the prompt and completion rates.
With a dollar cap, a seat without `max_tokens` is limited to 8,192 output tokens,
or to what is left of `max_total_tokens` when that is less.
The seat MUST NOT start when the upper bound is more than what is left of the
cap. After the seat, its cost at that same price is subtracted from the cap.

With a dollar cap set, a seat that ended with complete usage reports
`usd_micro`, and `usage` reports `complete_total_usd_micro` when every seat that
ran has a `usd_micro`. Otherwise each field is absent. They are estimates for
the cap. The billed amount is the wholesale statement (SPEC-005 §11.7), or for a
prepaid buyer the balance charge (SPEC-052-R004).

The cap holds at the prices the gateway read. Under enforce settlement it covers
one provider attempt per seat, while a balance charge adds up every payable
attempt. It counts a credit at the rate card's `usd_per_million_credits`.

**Per-seat latency.** Each seat in `GET /v1/swarms/{swarm_id}/usage` reports
`latency_ms`: the sum, over the seat's requests, of the gateway's wall time from
receiving the request to finishing it. Requests that overlapped are each counted
in full. It is `null` when any of the seat's requests has no recorded latency
(requests from before v0.9.93), or when the read was cut at its row limit. The
read returns only the authenticated account's rows; another account's swarm with
the same `swarm_id` MUST NOT affect it, and a `swarm_id` the account has not used
is `404` `swarm_not_found`.

## SPEC-006-R030 — Router Backend: router-only chat completions, dual-tier spillover, isolated routed billing, and privacy-preserving passthrough

When `router_backend.enabled: true`, the gateway exposes configured routed
catalog models for `POST /v1/chat/completions` and merges them into
`GET /v1/models`. Models configured with `allow_spillover: true` route to
Apple Silicon first when capacity is available and spill over to the routed
backend only on local capacity saturation with zero prior provider dispatch;
TEE pinning and routed `/v1/messages` / `/v1/responses` remain deferred to
later phases.

1. **Discovery (`GET /v1/models`) and status (`GET /v1/status`, `/healthz`).**
   Enabled router-only model entries are appended additively to `GET /v1/models`
   only for eligible callers (hidden from Demo, `WalletSession`, and wholesale
   callers) with `id`, `owned_by`, `max_output_tokens`, `context_length`,
   `max_context_tokens`, `capabilities` (including `vision: false`), and
   `routed: true` if absent from coordinator `/v1/models`. Each model's
   `max_output_tokens` defaults to `router_backend.models[].max_output_tokens`
   unless explicitly overridden by `limits.model_max_output_tokens`.
   `tier1_disclosure` adds `routed_backend` disclosure metadata
   (`plaintext_to_router: true`, `hardware_attestation: "none"`,
   `receipts: "none"`). `GET /v1/status` and `/healthz` remain coordinator-only
   in Phase A.
2. **Account eligibility & Phase A request gates (fail closed).** On
   `POST /v1/chat/completions` for a configured router-only model, the gateway
   MUST enforce fail-closed gates before any outbound router call:
   - Demo callers -> HTTP 403 `routed_model_demo_forbidden` (unauthenticated callers return HTTP 401)
   - `WalletSession` (`mps_`) callers -> HTTP 403 `routed_model_wallet_session_forbidden`
   - `/v1/messages`, `/v1/responses`, `/v1/swarm/*`, or hosted swarm seats -> HTTP 400 `routed_model_endpoint_unsupported`
   - `relay_blind` / SPEC-049 privacy-class callers -> HTTP 400 `privacy_mode_unsatisfied`
   - Trusted pool / engine selectors and `wholesale_postpaid` accounts -> HTTP 403 `routed_model_billing_unsupported` (unfunded accounts with neither a prepaid balance record nor an allowance grant -> HTTP 402 `insufficient_balance`)
   - Non-positive `max_tokens` or `max_completion_tokens` (`< 1`) -> HTTP 400 `max_tokens_exceeded`
   - Non-text multimodal `content` parts (such as `image_url`) -> HTTP 400 `unsupported_media`
   Only authenticated prepaid (`SPEC-052`) and active stake-allowance (`SPEC-050`)
   accounts MAY dispatch to a router-only model (governed by coordinator credit
   holds and gateway per-account concurrency limits `account_concurrency_exceeded`,
   not free-tier daily token quotas). Coordinator-first precedence refreshes `/poolz`
   on cold/expired cache and fails closed (`503 service_unavailable`) if
   coordinator status is unreachable.
3. **Isolated billing lifecycle & write-ahead journal.**
   - Before making the outbound router HTTP call, the gateway calls coordinator
     `POST /internal/routed-billing/admit` with `{request_id, account_id, model,
     funding, day, max_prompt_tokens_bound, max_output_tokens_bound}`. Duplicate
     `request_id` admissions return HTTP 409 `duplicate_request_id` without
     dispatching upstream; 404 or 5xx fails closed (`503 routed_billing_unavailable`),
     except that a transport error or `5xx` may be answered by the offline
     admit below.
     Before admission the gateway writes nothing for a direct routed request.
     It answers `409` `invalid_request_error` `duplicate_request_id` without
     calling admission when this gateway is already dispatching a routed
     request with the same account and request id (whatever admission's
     state), or when the account's `quota_reservations` already hold that id
     from a local-reservation path (one read, any status). A routed spillover
     keeps a zero-token `quota_reservations` claim for its id from before
     admission until admission commits, so a later WS-pool retry with the
     same id is refused.
     When an initial admit returns `402 insufficient_balance`, `429 allowance_exhausted`,
     or `402 key_budget_exceeded` with `max_output_tokens_bound > 1`, the gateway
     generates a fresh `hold_id` (`rh_` + 32 hex chars) and retries once with
     `clamp_output_tokens: true` under the same `request_id`: if admitted with
     `0 < max_output_tokens <= max_output_tokens_bound`, the gateway enforces
     that clamped output ceiling in the rebuilt upstream request
     (`max_completion_tokens`, `/v1/responses` `max_output_tokens` echo, reset
     between `models[]` fallback attempts, or `X-Malibu-Max-Tokens` on EHBP) and
     settlement bounds; invalid bounds retry zero-credit close by `hold_id`
     (with hold-scoped `EffectRoutedClose` journal fallback) and fail closed
     (`503 routed_billing_unavailable`), a coordinator `400 invalid_request_body`
     preserves the original refusal, and ambiguous transport/5xx retry failures
     best-effort cancel by the generated `hold_id` (`admit_retry_ambiguous`) at
     zero credits, journaling `EffectRoutedClose` under a hold-scoped key (gated
     by `max(grace, routedBillingTimeout+10s)` across periodic/startup/peer recovery)
     without sealing `EffectRoutedDispatch`.
   - **Offline admit (v0.9.150, `router_backend.offline_admit.enabled`,
     default `false`; classes, drain and outage dispatch v0.9.184).** The
     first admit of every routed or EHBP request carries a fresh
     gateway-generated `hold_id` (`rh_` + 32 lowercase hex), with the flag on
     or off (v0.9.184; before, only with it on), so a replay or a cancel can
     name it. When that first admit fails with a transport error or a `5xx`
     and the request is not admitted offline, the gateway journals a zero
     close of that `hold_id` (`EffectRoutedClose`, request id
     `<request_id>:hold:<hold_id>`, `settle_reason: admit_retry_ambiguous`,
     no tokens, `use_bound: false`), exactly as for an ambiguous clamped
     retry: recovery sends it after the ambiguous-close grace, so a hold the
     coordinator committed before the answer was lost is closed at zero
     instead of being reaped at its bound three hours later; `404` or `409`
     seal it. No cancel is journaled when the admit provably never reached
     the coordinator (a failed dial or a refused connection: no hold can
     exist), nor while the journal is at or above half its byte cap.
     Whether or not the cancel is written, that request id is never
     admitted offline by the process (an id-less retry that adopted it would
     otherwise be served under a new hold whose late admit finds the
     request settled by the cancel, or the first hold still open): the block
     is kept in memory for longer than the id-less dedupe window, whatever a
     journal scan finds, and a journaled cancel also carries it across a
     restart (the journal scan lists cancelled request ids, also those of
     clamp-retry cancels, with the offline records while their records are
     still in the journal).

     *Snapshots.* An admit answer is offline-eligible for one class:
     `prepaid` (no `offline_class`): `offline_eligible: true`, funding
     `prepaid`, neither `unlimited_applied`, `pass_applied`, nor
     `free_access_applied`, not a `-free` fleet SKU, positive rates and
     `prepaid_available_credits`, and, when `wholesale_applied`,
     `offline_admit_version >= 2` (the member rates in that answer are the
     ones stored); `unlimited`: `unlimited_applied` on the fast lane,
     `offline_admit_version >= 2` and `unlimited_offline_units > 0`; `pass`:
     `pass_applied`, bound `0`, `offline_admit_version >= 3`,
     `pass_offline_units > 0`, non-negative input/cached weight PPM, and
     `pass_max_concurrent_slots > 0` (active, un-paced, non-revoked,
     non-PAYG-fallback, not a free SKU); `free_access`: a free request
     answered with `free_access_applied`, bound `0`,
     `offline_admit_version >= 2` and both `free_access_remaining_requests`
     and `free_access_global_remaining` above `0`. The gateway stores, with
     the time: per account the class's numbers (`prepaid_available_credits`;
     `unlimited_offline_units`, `unlimited_input_weight_ppm` and the agents;
     `pass_offline_units`, `pass_input_weight_ppm`, `pass_cached_weight_ppm`,
     `pass_max_concurrent_slots`, `pass_rpm_limit` and `pass_tier`;
     `free_access_remaining_requests`), `offline_admit_version` and
     `late_admit_max_credits`; per (account, key) `key_remaining_credits`;
     per (account, key, model) the class and the answer's rates; process-wide
     `free_access_global_remaining` and, from a v2+ answer,
     `long_context_prefill_tiers`. An answer that is not eligible drops its
     class's account numbers and the (account, key, model) entry; a non-Pass
     live admit (eligible or ineligible, excluding free access) also scans
     all keys of the account and clears `pass` entries and the account's Pass
     snapshot when the model or normalized model matches; an eligible answer
     with `offline_admit_version < 3` also clears the account's Pass snapshot
     (rollback safety); and a legacy free answer that is not eligible also
     sets the process-wide free count to `0` until an eligible free answer
     reports it again. A definite `4xx` refusal drops the account, except
     `plan_slots_busy` and `plan_slow_lane_paced` (drop only the Unlimited
     class), `pass_slots_busy`, `pass_slow_lane_paced`,
     `pass_period_cap_reached`, and `pass_rolling_cap_reached` (drop only the
     Pass class), and `free_access_daily_limit` and
     `free_access_global_limit` (drop only the free class; the global limit
     also sets the free count to `0`); a dropped account keeps its seal
     totals. A refusal or an answer that is
     not eligible always applies; an eligible answer older (by send order)
     than one already applied is ignored, as is one whose snapshot (or key entry) was
     replaced in its flight, or that was sent while the account had open
     offline holds and no snapshot, is ignored. A coordinator before v2 sends
     none of the v2 fields, so only the v0.9.150 prepaid class (no wholesale)
     is ever admitted offline from its answers.

     *Admission.* When admit then fails with a transport error or a `5xx` (a
     `404`, any other `4xx`, or an unreadable `200` never triggers it), the
     gateway may admit the request locally in the class of its (account,
     key, model) entry. It refuses, with today's `503
     routed_billing_unavailable`, when: the request id was not generated by
     this gateway for this request (a client `X-Request-ID`, or any request
     carrying an `Idempotency-Key`); an offline admit record for the same
     account and request id is already known (open, sealed or quarantined,
     in this process's journal or an adopted peer's); the account, key or
     (account, key, model) has no snapshot, or it is older than
     `snapshot_max_age_seconds`; a free request has no `free_access` entry
     or a paid request names the free model; the request is a clamped
     retry, carries video input, is a spillover attempt or a non-final
     `models[]` candidate (the final candidate may be admitted offline), or
     follows an Unlimited slow-lane wait; the entry is of the `unlimited`
     class and the request is on EHBP (which cannot serve Unlimited); the
     request id's first admit was cancelled as ambiguous (above); the
     journal is unavailable or at
     or above half its byte cap; the account already has
     `max_open_holds_per_account` (default `500` since v0.9.184, was `50`;
     `[1, 10000]`) or the process `max_open_holds_total` (default `50000`
     since v0.9.184, was `5000`; `[1, 1000000]`) offline holds not yet
     sealed; or this process has not yet scanned its journal since start.
     Per class:
     - `prepaid` (plain or wholesale): the local bound is the gateway's
       worst-case estimate on the stored rates (full prompt and output
       bounds, no cache discount, ceiling rounding). The prompt rate is
       scaled by the largest `prompt_multiplier_ppm` of every stored
       long-context tier whose `min_prompt_tokens` is at or below the prompt
       bound (tiers need not grow), with the coordinator's half-even rate
       rounding; without stored tiers younger than
       `snapshot_max_age_seconds` (a coordinator before v2), a prompt bound
       at or above `max_prompt_tokens_bound` (default `128000`) is refused
       as before. A bound above `late_admit_max_credits` is refused
       (`over_hold_cap`: the coordinator would clamp the hold). The outage
       cap is `min(max_credits_per_account, balance_percent% of
       prepaid_available_credits)`, further limited by
       `key_remaining_credits` when present; the sum of the bounds of the
       account's prepaid offline holds not yet sealed, this one included,
       must stay within it, or the request is refused (never clamped).
     - `unlimited`: bound `0`; the request's worst-case fair-use units are
       `max_output_tokens + ceil(prompt_bound × unlimited_input_weight_ppm /
       1e6)`, and the sum over the account's Unlimited offline holds not yet
       sealed, this one included, must stay within `unlimited_offline_units`
       (the coordinator's fast-lane headroom at the last admit), else
       `over_fair_use`. It runs as a fast-lane Unlimited request (no slot is
       taken; agents from the snapshot).
     - `pass` (v3, `offline_admit_version >= 3`): bound `0`; worst-case fair-use
       units are `max_output_tokens + ceil(prompt_bound ×
       max(pass_input_weight_ppm, pass_cached_weight_ppm) / 1e6)`, and the sum
       over unsealed and sealed-since-snapshot Pass offline holds must stay
       within `pass_offline_units` (else `over_fair_use`). Requires
       `passEntitledFor` (without extending its TTL on offline admits) and a
       free local Pass slot under `pass_max_concurrent_slots` (tracked across
       both live online and offline Pass requests; else `pass_slots_busy`
       without writing a journal record). Refused on EHBP. Cleared on
       `pass_slots_busy`, `pass_slow_lane_paced`, `pass_period_cap_reached`,
       `pass_rolling_cap_reached`, `402`, revocation, or any non-Pass live
       admit (including PAYG fallback).
     - `free_access`: bound `0`; one request each; the account's free
       offline holds not yet sealed must stay below
       `free_access_remaining_requests` and the process's below
       `free_access_global_remaining`, else `free_limit`. It is served only
       on the free relay route, as online.
     The cap and the units are per gateway process: each blue/green colour
     keeps its own snapshots and exposure (so together they may serve up
     to one colour's share of free requests past the account or global
     cap; the coordinator records none past either, SPEC-005 §2.1d item 6), and rebuilds
     the exposure from
     its journal before it admits offline. Every recovery pass replaces the
     exposure it counts for the scanned journal with what the scan found, so
     a record sealed by anyone stops counting as exposure (a sealed or
     quarantined hold is charged instead to its account's, and key's,
     current snapshot until a fresh admit answer of its class replaces it,
     keeping the seals noted after that answer's request was sent, so a
     flapping coordinator never hands the same headroom out twice); the
     holds of an adopted peer
     journal that no pass has rescanned for an hour stop counting. On accept,
     the gateway writes an fsynced `EffectRoutedOfflineAdmit` record carrying
     the exact late-admit body (admit fields, `hold_id`,
     `offline_bound_credits`, `offline_admitted_at` and, for a zero-bound
     class, `offline_class`) and the class and units BEFORE dispatch; if
     that write fails the request is refused and nothing is dispatched. The
     request then runs as an admitted request of its class with the local
     bound (the output ceiling and EHBP `X-Malibu-Max-Tokens` are the
     requested bound), is never served by a seller offer, and its close is
     never sent inline: the gateway journals it as `EffectRoutedClose` and
     seals the dispatch record.

     *Outage dispatch (v0.9.184, only with the flag on).* A routed model
     keeps its routed dispatch when `/poolz` has no answer young enough to
     serve because the coordinator looks down (a failed dial, a refused
     connection or a timeout, or a `5xx`): the fleet cannot serve either.
     Any `/poolz` `4xx`, an unreadable answer, a TLS, certificate, DNS or
     proxy error, or a cancelled caller still fails closed, so a coordinator
     that is up (or misconfigured) never has its fleet bypassed at routed
     rates. A `/poolz` failure within 30 s of an admit the coordinator
     answered (any answer but a failed dial, a timeout or a `5xx`) also fails
     closed; with no admit traffic, a `/poolz` that fails while the
     coordinator is up routes requests at the model's configured routed
     rates only until the first of them has its admit answered, then not
     again for 30 s. The coordinator retry
     transport marks the coordinator down once one call has spent its whole
     retry budget on dial failures; while it is down a routed admit gets a
     single attempt (other calls keep the budget), and the first call that
     connects clears it, so the requests of a longer outage reach offline
     admit at once while a restart shorter than the budget is still ridden
     through.

     *Replay.* Recovery replays the record with `POST
     /internal/routed-billing/late-admit` and follows SPEC-005 §2.1d item 6:
     on `200` it sends the close (the journaled close, else a bound close
     `crash_recovery` from the dispatch record, else a zero close
     `offline_no_close_record` when no unsealed close or dispatch record
     remains, i.e. the request never reached dispatch or another build
     sealed its records); before a bound or zero close it re-checks that the
     request is not in flight; on `409 routed_request_open_hold` naming a hold
     it seals the offline record and its paired records without sending any
     close (counted as `open_hold_sealed_unclosed`, the named hold logged;
     that hold's owner, or the coordinator's stale-hold reaper at its bound,
     closes it); it seals without a close on `404 account_not_found`, `400
     invalid_request_body` / `invalid_request` (for a zero-bound class
     record — `unlimited`, `free_access`, or `pass` — these are retried
     toward quarantine instead: a coordinator before v2/v3 cannot parse
     `offline_class`), `409 routed_hold_conflict`,
     `routed_request_already_settled` and `late_admit_not_eligible`; it keeps
     the record and retries on `404 late_admit_disabled` or another `404`
     and on a transport error, `5xx` or `429` (not counted), and on `400
     routed_model_unpriced`, `400 invalid_video_input`, `401`, an open-hold
     answer without `hold_id`, or any other answer (counted; quarantined with
     its close at the journal retry limit). A close answered `404` (or another
     `4xx` other than `409`) is never sealed; it is retried and quarantined
     at the limit. A close answered `409` means the hold is already closed,
     and is sealed. The offline record, its close and its dispatch record
     seal together, the offline record last. A record of a request in flight
     in this process when the pass began (the in-flight set is read before
     the journal scan, so a request that finishes during the pass is
     replayed from a fresh scan), or younger than the routed grace window
     (`max(journal_recovery_grace_s, router_backend.timeout_s + 30 s)`),
     waits; a backlog therefore settles about that window after the last
     offline admit plus the replay time. Offline records replay after every
     other unsealed effect of a pass, on their own budget, so they never
     delay other recovery. Pacing (v0.9.184; was at most the pass limit,
     sequentially): up to `recovery_batch_limit` (default `2000`, `[0,
     100000]`, `0` = default) records per pass, `recovery_concurrency`
     (default `4`, `[0, 32]`) at a time, started at most
     `recovery_max_per_second` (default `50`, `[0, 1000]`) per second; the
     first replay of a pass runs alone as a probe; the pass stops starting
     replays at the first unavailable answer (transport, `5xx` or `429` on a
     late admit or a close) and when too little of its deadline is left for
     one to finish (`2 × routedBillingTimeout + 1 s`; with the 30 s recovery
     pass and the main recovery work first, a pass replays for at most about
     19 s, so at most about 950 records at the default rate); a replay (late admit and close) slower than 250 ms
     halves the rate (not
     below 5 per second) for the rest of the pass. While a pass both settled
     records and left some pending, the next pass starts 1 s after it ends
     (at most the recovery interval) instead of the interval; a pass whose
     probe found the coordinator still down does not, so the first pass
     after it returns may wait up to one interval. At the defaults a gateway
     drains about 45 records per second: 3,600 records (a 3-minute outage
     at 20 offline admits per second) settle about 80 s after the grace
     window (an adopted peer journal drains slower, about 15 records per
     second, on the 20 s peer sweep without drain mode), two short
     coordinator write transactions per record (at most
     about 100 per second per gateway, so per colour when both run), leaving
     the coordinator's single writer free for most of each second. The
     outage cap, not `max_open_holds_per_account`, usually bounds how many
     requests an account is admitted offline: at the default
     `max_credits_per_account` (1,000,000 credits) an account gets about 12
     offline requests of 8,192 output tokens on a model whose output costs
     10 credits a token (about 82,000 credits each), and hundreds on a cheap
     one. On a live
     or adopted-peer pass a record whose last replay was an uncounted retry
     (late admit disabled or missing, an unavailable answer on the late
     admit or the close, or a hold found still in flight just before a bound
     or zero close) sits out 1, 2, 4, ... up to 32 passes (this process's
     own startup pass replays it at once). Exposure is released only once
     the offline record's seal or quarantine is written. Journal space: an
     unsealed or quarantined offline record pins its segment against Prune
     (as any unsealed effect does), and offline admits stop at half the
     journal byte cap, so offline records stay within the journal sizing of
     v0.9.149. The request-id dedupe index covers the records still in the
     journal (its retention). Metrics (v0.9.184 adds the last four):
     `gateway_routed_offline_admits_total{outcome}` (`admitted`,
     `admitted_unlimited`, `admitted_free_access`, `refused_<reason>`),
     `gateway_routed_late_admit_replays_total{disposition}`,
     `gateway_routed_offline_exposure_credits`,
     `gateway_routed_offline_holds`,
     `gateway_routed_offline_overdraft_closes_total`,
     `gateway_routed_offline_overdraft_credits_total`,
     `gateway_routed_offline_class_units{class}`,
     `gateway_routed_offline_replay_pending`,
     `gateway_routed_offline_replay_rate_hz` and
     `gateway_routed_offline_replay_passes_stopped_total{reason}`.
     Rollback (mandatory drain): before rolling a gateway back to a build
     without offline admit, (1) set `router_backend.offline_admit.enabled:
     false` (no new offline admits; replay continues and the offline metrics
     stay printed while records remain), (2) keep the coordinator's
     `routed_billing.late_admit.enabled` on, (3) wait until
     `gateway_routed_offline_holds` reads `0` on every colour (a colour that
     never saw an offline hold prints no such series; treat a missing series
     as `0`; a client that stops reading with the write-stall deadline
     disabled can hold a request, and so this gauge, above `0` until TCP
     gives up), (4) remove the `router_backend.offline_admit` keys (an older
     build refuses to start with them: strict decode; a v0.9.150 build also
     refuses the `recovery_*` keys), then roll back. If the drain is
     skipped, the older build does not know `routed_offline_admit` records.
     It re-drives their journaled closes as plain closes, gets `404` from the
     coordinator (no such hold) and seals them, so a later roll-forward finds
     no close and closes those requests at zero: their usage is lost for
     good (each account at most its outage cap per process). Because it
     counts the offline records against its per-pass recovery limit and they
     sort oldest first, 100 or more of them stop it from re-driving any
     effect journaled after them, so those failed inline closes are reaped
     at their full bound. Rolling the coordinator back below SPEC-005
     v0.6.81 while zero-bound class records are unsealed leaves them retried
     toward quarantine (never sealed uncharged). Records also stay unsealed
     while the coordinator's late admit is off; operators should alert on
     `gateway_routed_late_admit_replays_total{disposition="disabled"}` and
     `{disposition="not_found"}`.
   - After `admit` returns `{hold_id, bound_credits}`, the gateway writes a
     durable `EffectRoutedDispatch` journal record (`hold_id`, `bound_credits`,
     `model`, `funding`) before initiating the upstream HTTP request (`0` retries;
     `DisallowRedirects`; HTTPS non-loopback `base_url`).
   - Journal size (v0.9.149, retention v0.9.186): segments of at most
     `settlement.journal_segment_max_bytes` (16 MiB); fully sealed,
     quarantine-free segments other than the active one are pruned once last
     written more than `settlement.journal_retention_hours` (1) and 5 minutes
     ago; seal and
     quarantine records in them for effects of kept segments are first
     written again to the active segment. Unsealed and quarantined effects,
     and the records that seal or quarantine a kept effect, are never lost. Past
     `settlement.journal_max_total_bytes` (512 MiB) the journal refuses records
     and routed requests fail closed (`503 routed_billing_unavailable`). The
     defaults keep the retained journal under half of the cap at 300,000
     routed requests an hour in the common case and 100,000 an hour in the
     worst case (arithmetic in the v0.9.186 change log). Recovery answers from
     an in-memory index of the journal, read from disk once at open and
     checked against the directory before every scan (v0.9.186).
   - Pre-response upstream transport/timeout/status errors and explicit upstream error payloads with zero relayed choice content settle at `0` credits; valid responses lacking usable `usage` or post-dispatch/mid-response client disconnects without usage settle at `bound_credits`; client disconnects do not trip the circuit breaker. For plaintext requests a backend `408`, or a connection that breaks before the request body is fully sent, fails over, with one more attempt at the same upstream when no later one is usable; it does not trip the circuit breaker either. All attempts for one model share its one hold, which is closed once, and no attempt starts after upstream content was relayed. Transient inline close failures retry up to 3 times before persisting a durable `EffectRoutedClose` journal record for measured recovery. Startup journal recovery bypasses grace for `EffectRoutedDispatch` before listening, while periodic recovery skips live in-flight holds and respects `max(grace, router_backend.timeout_s + 30s)`.
4. **Strict request/response allowlists and prefix-cache isolation.**
   - `validateChatRequestFieldNames` accepts `max_completion_tokens` (clamped
     identically to `max_tokens`) and `stream_options`.
   - Outbound `routerBody` is rebuilt from a strict allowlist (mapping `max_tokens`
     to `max_completion_tokens` clamped to model limit, or, when the client
     names no output limit on the plaintext lane, `min(router_backend.default_omitted_max_output_tokens,
     model limit)` for a model with a configured `max_output_tokens` (v0.9.191),
     sent as the admit's `max_output_tokens_bound` and, after a balance clamp,
     lowered to the hold's `max_output_tokens`, never above it; setting `store: false`,
     omitting `user`, emitting `stream_options: {"include_usage": true}` when
     streaming, and setting `prompt_cache_key` to a rotating per-credential HMAC
     domain tag). Only `Authorization`, `Content-Type`, and `Accept` headers are
     sent upstream.
   - With `router_backend.relay_request_gzip` (default `false`) a large body to
     a relay target is sent with `Content-Encoding: gzip`. Prompt bounds and
     settlement use the uncompressed body. Sealed (EHBP) bodies and other
     upstreams are never compressed, and a compressed body the relay rejects (`400`, `413`,
     `415`, `422`) MUST NOT be sent again uncompressed.
   - Upstream JSON responses, SSE chunks, and error envelopes are rebuilt from
     strict field allowlists with zero upstream headers copied. Upstream
     cached prompt tokens (extracted from `usage.prompt_tokens_details.cached_tokens`,
     `usage.input_tokens_details.cached_tokens`, `usage.prompt_cache_hit_tokens`,
     or `usage.cache_read_input_tokens`) MUST be bounded to `[0, prompt_tokens]`
     (ignoring negative values), preserved on `usage.prompt_tokens_details.cached_tokens`
     in the buyer response and SSE usage chunk, and forwarded as
     `cached_prompt_tokens` on `/internal/routed-billing/close` for
     prompt-cache-hit discount settlement.
5. **Concurrency and breaker isolation.** Outbound router calls pass through a
   dedicated global semaphore, per-model semaphore, and per-upstream circuit
   breaker keyed by resolved endpoint `base_url` (`router_backend.models[].base_url`
   and optional `router_backend.models[].api_key` `env:` override, defaulting to
   `router_backend.base_url` and `router_backend.api_key`), isolated from coordinator
   pools and from failures on unrelated upstream endpoints.
   Global (`router_backend.max_concurrency`, 64 in production) and per-model
   (`router_backend.per_model_concurrency`, 32 in production) slots are taken
   together. By
   default a request without both refuses at once (`429` `routed_backend_busy`).
   With `router_backend.slot_queue_max_wait_ms` and `slot_queue_max_depth`
   above 0 it waits FIFO for up to the max wait (oldest waiter whose model has
   room first; at most 2 places per account; bodies above 4 MiB never
   queue; disconnect or drain leaves the
   queue; spillover, non-final fallback candidates, demo and instant-signup
   subjects and the Unlimited pre-admit probe never wait), then refuses with
   the same `429` plus `Retry-After` (v0.9.138).
   Router calls use HTTP/1.1, so each request in flight has a TCP connection of
   its own, and these slots bound the connections in use (two per slot while a
   hedged pair runs).
6. **Apple Silicon-first → routed spillover (`allow_spillover: true`).**
   When a model is served by Apple Silicon providers (`coordinatorServesModel == true`)
   and is configured with `router_backend.models[].allow_spillover: true`, requests
   MUST dispatch to the Apple Silicon coordinator path first. Only when:
   - Gateway model-shared concurrency (`acquireModelSlot`) saturates with `errModelAtCapacity` (not `account_concurrency_exceeded`), OR
   - The coordinator returns HTTP `503` or `429` AND BOTH `!priorProviderDispatch` (no earlier retry attempt dispatched to a provider) AND `X-MacProvider-Settlement-No-Prior-Dispatch == "1"` hold,
   and the caller is eligible (authenticated non-wholesale API key on `/v1/chat/completions`, default `pool` privacy mode, no privacy-class or non-`standard` `X-Malibu-Trust` header, no Trusted Pool/engine/provider/session selector, no swarm affinity, no `X-Malibu-Spillover` opt-out header (duplicate or unrecognized values fail closed as opt-out), and the target routed model satisfies the request's `tools`/`tool_choice`, `response_format`, `reasoning_effort`, `vision`, and `prompt + max_tokens` context requirements), the gateway MAY attempt `tryRoutedSpilloverChat` (preserving `Idempotency-Key` via deterministic routed request-ID binding with single-dispatch dedupe, #37 P2b). Conversely, when a non-TEE `allow_spillover: true` routed attempt fails pre-stream with zero response bytes written and a confirmed zero-token `use_bound: false` hold close (or before any hold is opened), an eligible pool-mode request MAY fail over once to the WS provider pool (`fromRoutedFailover` prevents ping-pong loops), preserving `Idempotency-Key` under a single terminal settlement record (#37 P2b). A TEE-routed model (`ehbp_enabled: true` with an `ehbp_upstream_url`) is excluded: it MUST dispatch only to its configured TEE route on plain and EHBP requests, whatever the coordinator reports or the caller selects, and the coordinator MUST NOT match a `-tee` model id to a pool provider on any dispatch path (routing, relay-blind, privacy class). If routed admission or availability declines, spillover MUST fail back cleanly without mutating the HTTP response so the caller receives the original saturation response; once routed admission succeeds, the gateway MUST refund any local quota reservation and release any held local model slot before journaling `EffectRoutedDispatch` and dispatching upstream. The same `X-Malibu-Spillover` opt-out also governs primary dispatch: when an `allow_spillover: true` model has no online pool provider, an opted-out request (free-access, TEE-routed and `tee`/`zdr` trust-tier requests excepted) MUST stay on the pool path and receive `no_provider_available` rather than dispatch routed (v0.9.214).
7. **Private demand telemetry & stats.** Completed and failed routed requests
   record gateway `demand_events` with `served_path = "routed"` for the caller's
   `/v1/usage` breakdown, without storing raw prompts, outputs, or upstream host
   metadata.

## SPEC-006-R031 — Browserless instant signup

`POST /v1/signup/instant` lets a coding agent create a prepaid account (zero
daily free token quota) and its first API key without a browser. It is on by
default
(`features.instant_signup.enabled`). The operator closes it at runtime with the
kill switch field `instant_signup_off` (`POST /admin/kill-switch`, audited in
`kill_switch_toggled`). It is also closed when `auth.key_hash_secret` is unset.
Closed, it answers `503` `instant_signup_disabled`.

**Request.** `Content-Type: application/json` (anything else is `415`
`invalid_request_body`), at most 4 KiB, exactly one object with exactly two
fields: `email` and `agent`. `agent` is one of `claude-code`, `cursor`,
`codex`, `pi`, `opencode`, `hermes`, `other` (else `400` `invalid_agent`).
`email` is a bare ASCII address with no display name, a local part of at most
64 bytes and a DNS domain of at least two labels (else `400` `invalid_email`).
Disposable-inbox domains, their subdomains, and reserved or private-use names
are `400` `email_not_accepted`. Refused input spends no cap. The route answers
no CORS preflight, so a web page cannot call it with a visitor's address.

**Identity.** The address is stored lowercased. Its canonical form
(`storage.CanonicalEmail`) drops a `+tag` and, for Gmail, dots, and folds
`googlemail.com` into `gmail.com`. The account id has the prefix `acct_inst_`.
The identity is provider `instant_email` with the canonical form as its user
id. The email is unverified and carries no authority: no other sign-in method
is ever linked to this account by email.

**Caps.** A closed capacity tier is `503` `capacity_signup_closed`; the tier
is read again inside the account transaction. Otherwise, in that transaction,
the gateway checks in order: the
network-wide cap (`quotas.instant_signup_global_per_day`, default 1000); the
instant rail's per-IP cap (`quotas.signup_accounts_per_ip_per_day`, default 3,
surface `signup_instant`, an IPv6 client keyed by its /64; GitHub and wallet
signups have their own buckets and never count here); the per-subnet cap
(`quotas.instant_signup_per_subnet_per_day`, default 10, per IPv4 /24 or IPv6
/48); and the per-email cap (`quotas.instant_signup_per_email_per_day`,
default 3, keyed by an HMAC of the canonical form under `auth.key_hash_secret`,
never the address). A full cap is `429` `signup_rate_limited`. Slots are
written only when the account is created, so a refused attempt spends none and
a flood cannot use up the slots of other people behind a shared address. The
existence check runs only after these creation caps pass, so a full creation
cap answers `429` before any probe. An attempt for an email that already has
an account then spends that email's slot and
one per-IP probe slot (`instant_signup_probe`, limit
`quotas.signup_accounts_per_ip_per_day`); past the probe budget it answers
`429` instead of `409`, so a client learns at most that many existence answers
a day without spending creation slots. The same probes also count against
per-subnet (`instant_signup_probe_subnet`, limit
`quotas.instant_signup_per_subnet_per_day`) and network-wide
(`instant_signup_probe_global`, limit `quotas.instant_signup_global_per_day`)
probe buckets, so rotating addresses inside one subnet does not raise the
bound. A third party can use up an address's
per-email slots for 24 hours; that address can still sign in by GitHub or
wallet.

**Existing email.** When an identity of any provider carries an address whose
canonical form equals the request's canonical form, the gateway MUST NOT create
an account or mint a key. It answers `409` `email_sign_in_required` with a
message that points to the console's key page and names no account, key or
sign-in provider. The existence check reads the stored addresses in the
candidate domains and compares canonical forms; it and the inserts run in one
immediate SQLite transaction, so concurrent attempts for one address create at
most one account. A `409` necessarily reveals that an address has an account;
the caps bound how fast that can be probed.

**Success.** The account (`quota_class` `prepaid`, `concurrency_class`
`instant_signup`), identity, signup event and API key are written in one
transaction. The `201` response, sent `Cache-Control: no-store`, carries
`api_key` (shown once), `key_id`, `key_prefix`, `base_url` (the public base URL
plus `/v1`), `free_daily_tokens` (derived via `resolveQuotaAndBillingClass`,
`0` for `prepaid`), `console_url`, `next_steps` (which say the key is the
account's only credential: there is no password or email sign-in,
instant-signup accounts start with 0 free daily tokens so callers should add
prepaid balance through "Paste an API key" or sign in with GitHub — or Google
when `auth.google_oauth_enabled` is true — at the Console for free daily quota,
and how to manage or revoke the key), and `default_model` when
`features.instant_signup.default_model` is set. No paid credit or free daily
token quota is granted. The audit event
`api_key_minted_via_instant_signup` records the key id, key prefix and agent,
never the email.

**Quota class, backfill, and bounds until funded.** Quota enforcement is
DB-driven via `accounts.quota_class` (`isPrepaidOnlyQuota`, cached 60 s / 3 s on
error in `prepaidOnlyQuota`; bearer validation and chat/usage quota checks read
the live row). New accounts are written with `quota_class: "prepaid"`
(`CreateInstantSignupAccountReserved` defaults an empty `quota_class` to
`"prepaid"`), giving `billing_class: "prepaid"` and `daily_tokens_limit: 0`. A
one-shot `runtime_config`-gated startup backfill
(`migration.instant_signup_prepaid_quota.v1`, no schema version bump) updates
pre-existing accounts where `LOWER(quota_class) = 'default'`,
`substr(account_id, 1, 10) = 'acct_inst_'` or an `instant_email` identity
exists, and no non-`instant_email` identity exists; bare `acct_inst_*` rows
without non-`instant_email` identities are intentionally included, while
dual-identity rows and subsequent manual overrides survive restarts. Keep
`kill_switch.instant_signup_off = true` (or drain instant signups on older
colors) across blue/green overlap or temporary rollbacks to pre-v0.9.153
binaries, and sweep any `acct_inst_*` accounts created on an older binary after
the marker was written. Separately, the `acct_inst_` account-id prefix
(`isInstantSignupAccount`, surviving restarts and replicas while stored
`concurrency_class` is informational) keeps unfunded accounts under
`quotas.instant_signup_concurrency` (default 2) and
`quotas.instant_signup_request_rate_per_second` (default 2), each capped at the
account default, on every dispatch path that admits by account: Chat
Completions, Responses, Messages, EHBP, relay-blind and wallet sessions.
Synchronous balance probes for `acct_inst_` accounts are bounded to 2 of the 8
shared probe slots (`instantFundingProbeSem`); saturation fails closed locally
with `429 quota_exhausted` and bypasses shared model slot queuing so floods
cannot amplify coordinator/SQLite load or starve paying media buyers. Because
`quota_class` is `"prepaid"`, `isFreeAccountBounded` excludes `acct_inst_`
accounts from `free_account_concurrency` and `free_stream_max_seconds` unless
an operator overrides `quota_class` to `"default"`. The account is funded once a
coordinator balance answer (SPEC-052) reports spendable credit (`available` or
promo `credit_balance` above zero) or a credited deposit; lifetime paid credits
alone do not count. The gateway then records the shared `instant_funded`
allowance marker and the account runs under the account defaults. A deposit
credited in the background lifts the bounds at the account's next
`GET /v1/balance`. A deposit intent, an
unverified payment header or any other optimistic prepaid signal does not fund
it. A balance read reporting none, or an allowance-only request the coordinator
serves unfunded, clears the marker and the bounds return. When the coordinator
refuses an allowance-only request with `402`, the gateway reads the balance and
keeps the marker only while spendable credit remains. A failed marker
lookup counts as unfunded for 3 seconds. Replicas cache the answer for at most 60 seconds
(funded) or 15 seconds (unfunded). `GET /v1/usage` reports the limits in force.

## SPEC-006-R032 — Routed image generation

The gateway MUST serve `POST /v1/images/generations` and `POST /v1/images/edits` for each model in `router_backend.image_models`, and MUST NOT forward either route to provider Macs or the coordinator inference path.

1. **Auth and admission.** Both routes require an API key bearer. Before any body byte is read they apply the `SPEC-006-R030` routed-lane gates through the same owner as routed chat: only the `pool` privacy mode (a missing header), with no `X-MacProvider-Privacy-Class`, and not for a `privacy_required` account (`400` `privacy_mode_unsatisfied`); no hosted swarm (`400` `routed_model_endpoint_unsupported`); no trusted pool or engine selector and no wholesale account (`403` `routed_model_billing_unsupported`). After the request-rate admission below and before a job slot is taken, a key-only account with no evidence of money (an instant-signup account without a confirmed balance, or a prepaid account created without sign-in whose coordinator balance answer shows no money; the optimistic marker a payment attempt sets does not count) gets `402` `insufficient_balance`, since it could never pass the media admit. A declared `Content-Length` over the route's limit gets `413` `request_too_large`. Then the per-account request-rate admission chat uses applies, and at most `router_backend.image_max_concurrency` (default 4) image jobs per gateway instance run at once, of which one account may hold a quarter (at least 1, at most 4); excess jobs get `429` `routed_backend_busy`. The request body must arrive within 10 seconds (generations) or 20 seconds (edits); a generations body that does not gets `408` `request_body_timeout` (v0.9.201).
2. **Request.** Create takes a JSON object (`application/json`) or `multipart/form-data` edits with one to 4 `image` (or `image[]`) parts and an optional `mask`, the mask counting toward the 4, PNG, JPEG or WebP by content sniffing, up to 32 MiB in total. Fields: `model` (id or alias), `prompt` (required, valid UTF-8, at most 4000 bytes after trimming), `n` (default 1, at most the model's `max_images`, never above 16), `size` and `quality` (lowercased; each defaults to the first value the model lists, so the request is always priced on a configured token), `response_format` (`b64_json` only), and optional `output_format` (`png`, `jpeg`, `webp`), `background` (`auto`, `transparent`, `opaque`), `moderation` (`auto`, `low`), and, for generations, `style` (`vivid`, `natural`). PNG and JPEG uploads must decode as images; WebP uploads must be a well-formed RIFF/WEBP container. `user` is accepted and dropped. Any other field, invalid UTF-8 prompt bytes, or `output_compression`, gets `400` `invalid_request`. `response_format: "url"` gets `400` `image_url_delivery_unsupported`. An unknown model—or one with `allowed_accounts` omitting the caller's account—gets `404` `image_model_not_found`, and edits on a model without `edits: true` get `400` `image_edits_unsupported`. Before billing admission or upstream dispatch, a RAM-only legal safety preflight floor (blocking CSAM/minor sexualization, non-consensual sexual abuse, and severe illegal harm without logging or persisting prompts) returns `400` `content_policy_violation`. Invalid or policy-refused requests never reach billing or the upstream.
3. **Billing (SPEC-005 §2.1e).** The gateway mints the media request id itself (`img_` + UUID, returned as `X-Request-ID`), never taking the caller's. It admits a hold for `n` images of the resolved model, size and quality with funding `auto` and the caller's key before any upstream call. The admit runs detached from the buyer's connection and an identical admit is re-sent on a transient failure, which recovers a hold whose answer was lost. Admission refusals map to the buyer as `402` `insufficient_balance`, `crypto_funding_required`, or `key_budget_exceeded`, `429` `allowance_exhausted`, `400` `media_model_unpriced`, `403` `media_billing_unsupported`, and otherwise `503` `media_billing_unavailable`.
4. **Upstream.** The gateway rebuilds the upstream request from the validated fields (upstream model id, `response_format: "b64_json"`), sends only `Authorization`, `Content-Type` and `Accept`, follows no redirects, and bounds the job by the model's `timeout_s` (default 120 s, at most 600 s, far below the hold's `reap_after`). From the answer (at most 64 MiB) it keeps only `created`, and each `data[]` entry whose `b64_json` decodes to a valid PNG, JPEG or WebP image as above, with its `revised_prompt`. No upstream header, error text or other field reaches the buyer. An upstream `400` maps to `400` `image_request_rejected`, `429` to `429` `routed_backend_busy`, a timeout to `504` `image_upstream_timeout`, and anything else, including an answer with no valid image, to `502` `image_upstream_error`. A failed upstream call closes the hold as `failed`, a timeout as `timed_out`; both refund in full.
5. **Close and delivery.** An admitted generation always runs to completion, detached from the buyer's connection, and is charged for its delivered images even if the buyer has disconnected (operator decision; a disconnect is not a refundable cancel). When it completes, the gateway re-sends the identical `succeeded` close, with the number of valid images capped at `n`, for up to 30 seconds. It counts only a charge for this hold with `outcome = succeeded` and `1 <= billed_units <= delivered`. If none arrives, it sends a `failed` close: a confirmed refund ends the job uncharged. If that answers `media_hold_settled`, the gateway re-sends the identical succeeded close once: the stored succeeded line item means the charge landed, and `media_hold_settled` again means the hold was refunded. The gateway MUST write images only after a confirmed succeeded charge, exactly `billed_units` of them, with `Cache-Control: no-store`, a 2-minute write deadline, and its job slot already released. A refunded job delivers nothing and answers `503` `media_billing_unavailable`. If the outcome cannot be confirmed either way, nothing is delivered and the answer is `502` `media_charge_unconfirmed` (permanent: the caller must check `GET /v1/media/charges` for the `X-Request-ID` before retrying). No compensation is automatic for a charge whose confirmation was lost. On SIGTERM the gateway admits no new image job (`503` `routed_backend_busy`) and, 10 seconds before its drain bound (or half of it, if shorter), aborts any upstream call still running; those jobs close `failed` and answer with an error. Every media job is journaled (MalibuAI/malibu-core#125). Before the admit is sent, the gateway fsyncs an `EffectMediaAdmit` record carrying the whole admit request; if that write fails, the job is refused with `503` `media_billing_unavailable` and nothing is admitted. The job is sealed once its outcome is confirmed: a matching charge, a confirmed refund, `media_hold_settled`, or a definite admit refusal. A decided refund close that was never confirmed is journaled as an `EffectMediaClose` and re-sent identically. Journal recovery never re-drives a job still running in its own process. For an unsealed image admit record it re-sends the identical admit: an open hold (including one whose admit answer was lost, or a completed job whose charge was never confirmed and whose images were therefore not delivered) is closed `failed`; `media_hold_settled` (the hold is already closed, charged or refunded) or a definite refusal seals the record. If the original admit never reached the coordinator, the re-sent admit creates the hold and recovery refunds it at once: no money moves, but the buyer's `/v1/media/charges` shows a `failed` line item for that request id, and the hold briefly counts against the available balance. Coordinator answers that say nothing about the hold (no answer, `5xx`, `401`, `404`, `405`) are retried on the next pass; other unexpected refusals are retried a bounded number of times and then quarantined for an operator, the hold then being refunded by the coordinator's 6-hour stale-hold reaper, which remains the backstop. A stopped blue/green peer's records are recovered the same way under its journal lock. Only synchronous image jobs are abandoned on recovery. Video jobs follow `SPEC-006-R033` item 6; any other async media kind MUST define its own recovery before its records are re-driven. A final admit refusal is answered again for up to 30 seconds without a journal write or an admit, so refused requests cannot fill the journal. The cached answer applies only to the same model, size and quality and the same account (`insufficient_balance`, `crypto_funding_required`, `allowance_exhausted`, `media_billing_unsupported`, `media_model_unpriced`) or key (`key_budget_exceeded`); a balance, allowance or budget refusal applies only to a request of at least as many images. A top-up or budget change can therefore take up to 30 seconds to take effect for image requests. An account gets at most 4 admits per minute that end without a hold (refused or unanswered, each having written to the journal); past that, `429` `rate_limited` until the minute ends. New media jobs may write to the journal only while it is below three quarters of `settlement.journal_max_total_bytes`; past that they are refused with `503` `media_billing_unavailable`, so media can never fill the journal that chat and routed settlement depend on.
6. **Line items.** `GET /v1/media/charges?limit=&before_charge_id=` returns the caller's own media line items, always for the bearer's account, whatever `account_id` the caller sends. It is newest first, with `limit` in `[1, 200]`, `has_more` and `next_before_charge_id`. Each item is an allowlisted view: `charge_id`, `request_id`, `model`, `kind`, `size`, `quality`, `funding`, `held_units`, `billed_units`, `unit_credits`, `gross_credits`, `refunded_credits`, `outcome`, `charged_at`. Hold ids, account ids, and the provider/operator split are never returned.
7. **Retention.** The gateway stores no prompt, input image, mask or output for an image job; they exist only in memory for the length of the request. Prompts and images are plaintext to the gateway and the configured image upstream, as on the routed chat lane (`SPEC-006-R030`).
8. **Configuration.** `router_backend.image_models[]` entries take `id` (lowercase, trimmed, matching a coordinator `billing.media_rate_card` key), `upstream_id`, optional `aliases`, `owned_by`, and `allowed_accounts` (at most 64 trimmed non-empty account IDs; empty allows all accounts), optional `base_url` and `api_key` (both or neither; https unless loopback; they default to `router_backend.base_url` and `api_key`; `api_key` may be an `env:NAME` reference, resolved at startup, and an unset or empty variable fails startup), `sizes` and `qualities` (lowercase tokens, first is the default), `max_images` (`[1, 16]`), `edits`, and `timeout_s` (`[0, 600]`). Ids and aliases must be unique. `router_backend.image_max_concurrency` (`[0, 64]`, 0 means 4) caps image jobs per gateway instance; it bounds jobs reading input or waiting on the upstream (about 32 MiB of edit input plus a 64 MiB upstream answer each). A job releases its slot before writing its images, so up to one more answer per buyer still being written (at most 2 minutes) is held outside the cap. A router backend may serve media (image or video) models only.
9. **Discovery.** When `router_backend.enabled` is true, `GET /v1/models` lists each image model (excluding models with `allowed_accounts` whose list does not include the authenticated bearer account ID—public, demo, wallet-session, wholesale, and non-allowlisted callers never see restricted models or trigger pricing refreshes/404 hints for them) with `id`, `object: "model"`, `created`, `owned_by` (default `macprovider`), `available: true`, `routed: true`, `modality: "image"`, `output_modalities: ["image"]`, `aliases`, and `capabilities` `{image_generation: true, edits, sizes, qualities, max_images}`. It never lists `upstream_id`, `base_url`, `api_key`, `timeout_s`, or `allowed_accounts`. An entry whose id is already listed (a chat or catalog model, after public-id publication) is omitted, and aliases already claimed by another listed model are dropped. Media entries carry no chat fields (`max_output_tokens`, `context_length`, `supported_parameters`, `capabilities.tool_choice`). Public model id publication never renames a media entry. Media entries count as routed models in `tier1_disclosure`, so listing them can lower the reported pool-wide verification and attestation states. Media model ids and aliases must not start with `malibu/` or be `default`. `available` is always true on media entries: media routes have no circuit breaker, and an unhealthy upstream answers per request (`image_upstream_error`, `video_upstream_error`). **Prices (v0.9.124).** The coordinator serves `GET /v1/media-rate-card` (`Cache-Control: public, max-age=60` unauthenticated omitting `restricted` entries and `crypto_only`; `Cache-Control: no-store`, `Vary: Authorization` with all entries when authenticated with `gatewayServiceToken`): `{object: "media_rate_card", currency: "usd", usd_per_million_credits, digest, models}`. The buyer host's `GET /v1/media-rate-card` omits `allowed_accounts`-restricted models. `digest` is the `billing.media_rate_card` digest every media hold records. It identifies the whole table, even in a document that carries only some of its rows. `models` maps each table key to `{kind, images: [{size, quality, credits_per_image, usd_per_image}]}` or `{kind, videos: [{resolution, max_duration_seconds, credits_per_second, usd_per_second}]}`, with USD rounded to whole micro-dollars. It is the table media holds are priced from (SPEC-005 §2.1e), and it is deliberately not part of the signed `/v1/rate-card`. It answers `503` `media_rate_card_unavailable` (`retryable: false`) when there is no billing store or `usd_per_million_credits` is not in `(0, 1e6]`. The gateway keeps one parsed copy of that document. It validates each model entry: a lowercase, trimmed key, `kind` image or video with at least one row of that kind only, no duplicate rows, credits in `[1, 2^40]`. An entry that fails is left out and logged, so that model is listed without `pricing`, and the rest of the table still applies. A body that is not JSON, or an envelope with the wrong `object` or `currency`, no `models` or a rate outside `(0, 1e6]`, is rejected whole. It re-reads the copy at most every 60 s, one fetch at a time, independent of any caller's request. Every re-read runs in the background, bounded by 3 s. While a stale copy is still usable, a request answers from it at once. With no usable copy, a request waits up to 1 s for the re-read in flight, then answers without prices. A body over 1 MiB fails the fetch. A `404`, a `503` or an invalid document drops the copy at once. Any other failure keeps the last good copy only until it is 300 s old. After any failed fetch the gateway waits 60 s before the next one. A published price therefore trails a coordinator price change by at most 300 s at the gateway, plus at most 60 s in a client cache that honours `max-age`. The buyer host's `GET /v1/media-rate-card` (rate-limited per IP like the public stats feeds) serves the same document shape, USD figures included, but only with the rows of the public media models this gateway routes. A wall clock that steps backwards counts as an expired copy. It answers `503` `media_rate_card_unavailable` with `Cache-Control: no-store` when the gateway has no copy. `GET /v1/models` adds `pricing` to each image entry with at least one priced advertised size and quality. `pricing` holds `currency: "usd"`, `unit: "image"` and `per_image_usd`, the lowest price over the advertised combinations, which is a "from" price and not a unit price for every request. It also holds `per_image_usd_by_size: {size: {quality: usd}}`, the exact price per image for each advertised and priced combination. `per_image_usd_by_quality: {quality: usd}` is added only when every advertised size and quality is priced and each quality costs the same at every size. Without a copy, entries are listed without `pricing`. Clients must treat `pricing` as optional and estimate from the exact tables.

## SPEC-006-R033 — Asynchronous video generation

The gateway MUST serve `POST /v1/videos`, `GET /v1/videos`, `GET /v1/videos/{id}`, `GET /v1/videos/{id}/content`, `POST /v1/videos/{id}/cancel` and `DELETE /v1/videos/{id}` for the models in `router_backend.video_models`. These routes call only the operator's configured video upstreams, which speak the OpenAI videos API (create, poll by id, content, delete), and never provider Macs or the coordinator inference path.

1. **Auth and admission.** Every route requires an API key bearer and passes the per-account request-rate admission. Create also applies, before the body is read, the `SPEC-006-R030` routed-lane gates, the drain refusal and the funding gate of `SPEC-006-R032` item 1. The body is at most 64 KiB, must arrive within 10 seconds and, as JSON, must be exactly one object. Open jobs whose close is not yet decided are capped per account by `router_backend.video_max_active_per_account` (default 2, at most 16) and in total by `router_backend.video_max_active` (default 32, at most 256), counted across every gateway sharing `gateway.db`; over a cap, create answers `429` `routed_backend_busy` before any admit. The caps are checked again atomically with the job row insert; a create that loses that race is refunded. An account may also create at most `router_backend.video_max_creates_per_hour` jobs (default 30, at most 1000) in a rolling hour, and none while it has 3 or more cancels in the last hour (`429` `rate_limited`). A create refused by the upstream or by the insert race counts toward the refused-admit budget of `SPEC-006-R032` item 5.
2. **Request.** Create takes a JSON object or `multipart/form-data` text fields: `model` (id or alias), `prompt` (required, valid UTF-8, at most 32000 bytes after trimming), `seconds` (a string or an integer; one of the model's `seconds`, the first by default) and `size` (lowercased; one of the model's `sizes`, the first by default). `user` is accepted and ignored. Unknown fields, invalid UTF-8 prompt bytes, and file parts other than `input_reference` and `end_reference` answer `400`; an unknown model—or one with `allowed_accounts` omitting the caller's account—answers `404` `video_model_not_found`. Prompts violating the RAM-only legal safety floor answer `400` `content_policy_violation` before start-frame memory is retained or billing is admitted.
2a. **Start frame (v0.9.125).** A multipart create may carry one file part `input_reference`. The gateway reads multipart parts straight into memory, never through a disk-spilling form parser. Every create body starts with the plain 64 KiB limit and 10 s read deadline, which also bound the part headers, so nothing a request sends before a frame reservation can grow past them. A body past its limit answers `413` `request_too_large`. The frame part must follow the `model` field (`400` otherwise). Before any memory is reserved, the model must have start frames enabled, the key must be allowed to use it, and the account must pass the refusal budget, open-job and hourly limits. Each refusal answers as it would for the create itself. A model without `input_reference: true`, or a gateway whose `public.base_url` is not https, answers `400` (`input_reference is not supported for this model`). A gateway with no such model also refuses a declared length over 64 KiB. Only after a reservation succeeds may the body grow by 10 MiB plus 64 KiB, read within 30 s. The frame must be at most 10 MiB (`413` otherwise) and a PNG, JPEG or WebP image by content sniffing (`400` otherwise), whose width and height, read from its header, are each at most `router_backend.video_input_reference_max_dimension` (default 4096; 0 or 256 to 8192; `400` `input_reference must be at most NxN pixels` otherwise, v0.9.206). So that every decoder sees the size checked, the container is walked (headers only) and an ambiguous frame is refused as invalid (`400` `input_reference must be a valid PNG, JPEG or WebP image`). A JPEG must have exactly one baseline, extended or progressive SOF before its first SOS, with non-zero dimensions; every segment before and between scans must be a known one whose length matches its contents exactly (DQT the sum of its 65- or 129-byte tables, DHT the sum of 17 plus its symbol counts, DRI 4, SOF 8 plus 3 per component, SOS 6 plus 2 per component; APPn and COM are skipped by length); a scan header holds no 0xFF byte, names 1 to 4 distinct components of the SOF with table selectors up to 3, and has spectral and approximation values valid for the frame type; up to 64 stray bytes before a marker are skipped as decoders skip them; no SOF may follow before the EOI; DHT symbol values may not be 0xFF. Only the validated image is stored and served: everything after a JPEG's EOI or a PNG's IEND and its CRC (a second picture, a gain map, a video, any trailer) is cut off before the frame is stored, so the served bytes and `Content-Length` end there, and a decoder that reads on past the first image finds nothing more. A PNG must start with IHDR, reach IEND, and carry no second IHDR. A WebP must be simple lossy (a shown keyframe, version up to 3) or lossless (version 0) holding only its image chunk, or extended (`VP8X`) with exactly one image chunk whose size equals the canvas; its RIFF size must equal the file size, and every chunk must be complete, pad byte included. An animated image (a PNG with `acTL` or `fcTL`, a WebP with the animation flag or an `ANIM`/`ANMF` chunk) is refused with `400` `input_reference must be a still PNG, JPEG or WebP image`. It is read into 256 KiB chunks and kept as those chunks, never copied. Every frame reserved or held counts against `router_backend.video_input_reference_max_total_bytes` (default 64 MiB, at most 128 MiB). A frame being read reserves 10 MiB plus one chunk; a validated frame holds the capacity of its chunks. An account holds at most 2 frames at a time, or 4 on a create whose model takes end frames (a start and an end frame for each of two jobs), and reserves or holds at most two reservations' worth (2 × (10 MiB plus one chunk)) at a time, so further frames fit only once earlier ones have shrunk to their stored size. Either limit answers `429` `routed_backend_busy` before the frame is read. Once a frame is stored, the rest of the body is back to a 64 KiB allowance. A request that reserved a frame and then failed counts toward the account's refusal budget. Serving a frame has a 30 s write deadline. The frame is reserved before admission and released on every path except a successful upstream create and job write, so a refused, unfunded or failed create holds no memory once it has answered. It is bound to the job when the job row is written, before the upstream create, so a cancel during the create drops it. The upstream receives the frame as the https URL `<public.base_url>/v1/videos/input-reference/<token>`, where the token is 256 random bits, base64url. Depending on the model's `input_reference_mode`, the URL goes in the multipart text field `input_reference` (`form_url`, the default) or in a JSON create as `metadata.content: [{type: "image_url", image_url: {url}, role: "first_frame"}]` (`metadata_content`). That unauthenticated `GET`/`HEAD` route serves the frame only as its sniffed type, with `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`, `Content-Security-Policy: sandbox` and `Referrer-Policy: no-referrer`. A HEAD counts as a fetch. The frame is dropped after 10 fetches, when the job's close is decided, 15 minutes after upload, or when the upstream create fails, whichever comes first. Every miss is the same `404`. The URL is never returned to the buyer. The gateway map is keyed by the token's SHA-256, and the token path is redacted from gateway logs (the TEE front proxy discards access logs). The route is exempt from the buyer hold, so an admitted job can finish while a hold drains, but not from the all-public kill switch. A gateway restart drops held frames, and an upstream fetch after it gets `404`. Operators should restart when `gateway_video_input_reference_frames` is 0. An older gateway refuses to start with the new `input_reference` keys in its config, so remove them before rolling back. `/metrics` reports `gateway_video_input_reference_bytes` and `gateway_video_input_reference_frames`. A start frame does not change the hold or the charge (item 3). Enable it only on models whose upstream bills image-to-video at the text-to-video price, or reprice the rate card first. **End frame (v0.9.235).** A model with `end_reference: true` (config validation requires `input_reference: true` with it) also takes one file part `end_reference`, alone or with `input_reference`, in either order. It is checked, reserved, read, stored, served, bound and dropped exactly as the start frame above, with its own reservation; the per-key and per-account gates run once per create, before the first frame. The two frames are read one after the other, never at once. A model without `end_reference: true` answers `400` (`end_reference is not supported for this model`) before any memory is reserved. When some model the account may use takes end frames, a multipart create may declare up to 20 MiB plus 64 KiB. The upstream receives the end frame as the text field `end_reference` (`form_url`) or as the `metadata.content` item `{type: "image_url", image_url: {url}, role: "last_frame"}` after any `first_frame` item (`metadata_content`). Whether a frame combination is served (for example an end frame alone) is the upstream's decision: an upstream `400` with code `video_end_frame_not_supported` answers `400` `end_reference_not_supported`, `video_end_frame_rejected` or `video_frame_rejected` answers `400` `video_frame_rejected`, and `video_end_frame_host_not_allowed` answers `503` `video_end_frame_unavailable` (retryable). The hold is refunded in each case. The item 13 rules refuse an end frame exactly as they refuse a start frame (`503` `video_start_frame_unavailable`). An end frame does not change the hold or the charge.
2b. **Input video clip (v0.9.238).** A model with `video_input: true` is a video-to-video model: every create to it must carry one multipart file part `input_video`, the clip it edits, and a create without one answers `400` `input_video is required for this model` before any billing. Config validation refuses `video_input` together with `input_reference` or `end_reference`, and on a model whose base is not a listed relay base (`router_backend.video_relay_base_urls`), because the relay measures the clip again before it submits. Residual risk: the charge is the gateway's measurement and is not reconciled against what the video service decodes; the probe's rules were checked against ffmpeg 8.1.1 only, not other demuxers; a stream-copy remux to MKV or TS drops a clip's edit and decodes its pre-roll too, up to the edit's length plus 10.5 s; and how the relay measures is outside this repository. A model without it, or a gateway whose `public.base_url` is not https, answers `400` (`input_video is not supported for this model`) before any memory is reserved. The clip part must follow the `model` field, is never combined with `input_reference` or `end_reference`, and must be sent once. The per-key and per-account gates of item 2a run before it is reserved. Clips are kept in their own memory store, never the frame store: every clip reserved or held counts against `router_backend.video_input_max_total_bytes` (default 192 MiB, at most 512 MiB, at least `video_input_max_bytes` plus 256 KiB). A clip being read reserves the smaller of `router_backend.video_input_max_bytes` (default and maximum 50 MiB, at least 1 MiB) and the request's declared `Content-Length`, plus one byte, rounded up to whole 256 KiB chunks; a stored clip holds the capacity of its chunks. An account reserves or holds at most one clip; a full store or a second clip answers `429` `routed_backend_busy` before the clip is read, and an account that is cooling down (below) answers `429` `rate_limited`. At the defaults, three full-size clips fit at once. Only after a reservation succeeds may the body grow by the clip cap plus 64 KiB. The upload must deliver 256 KiB within every 10 s and finish within its rate floor: the larger of 20 s and its size at 1 MiB/s, plus 10 s, where the size is the declared `Content-Length` when smaller than the cap plus 64 KiB, else that bound (60 s for an undeclared body at the default cap); otherwise it answers `408` `request_timeout`, with a message that states the progress floor, the size and the time allowed. A clip read that breaks off (too slow, aborted or cut short) releases the reservation and bars the account from clips for 10 minutes. A clip that was read but does not become a job because the buyer's request was refused (by any check below, a later field error, the key or per-account limits, a refused admit, or an upstream `400` for the create) bars it for 4 times the time the reservation was held, at least 1 minute and at most 10. A fault on the gateway's side (video store, journal or billing unavailable, the store-wide job limit) or an upstream `429` (answered `429`) or any other upstream failure (answered `502`) does not. While barred, the account's next clip answers `429` `rate_limited` (`input_video uploads from this account are paused after a recent input_video request was refused or its upload broke off; retry in N s`). So one account cannot keep clip memory reserved with uploads that never become jobs. The edge proxy (`gateway/dist/nginx-api.malibu.tech.conf`) allows 52 MiB request bodies on `/v1/videos` only; other paths keep 26 MiB. A clip past the cap answers `413` `request_too_large`, and an empty one `400`. The clip's container is read without decoding any media. An MP4 or MOV needs an `ftyp` box first, exactly one `moov`, a non-empty `mdat`, boxes covering the file exactly and at most 64 top-level boxes, each an `ftyp`, `moov`, `mdat`, `free`, `skip`, `wide` or a single `uuid` box whose type is the XMP UUID `BE7ACFCB-97A9-42E8-9C71-999491E3AFAC` (exiftool and Adobe write one; ffmpeg skips it whatever it holds) (demuxers apply a top-level `trak`, `udta`, `hoov`, `cmov` or fragment box to the movie), and no `free`, `skip` or `wide` whose payload opens with a movie box; every track needs one `mdhd` and a sample table whose `stts` covers exactly the samples its `stsz` or `stz2` sizes, one `stsc` and one `stco` or `co64` whose chunks hold exactly those samples (ffmpeg reads a PCM track, one `stts` entry of delta 1, by chunk), and at most one `ctts` and one `edts`. Demuxers apply a timing box found by type wherever it sits inside `moov` to the current track (an `elst` in `udta`, `tref`, `sinf`, `wave` or a sample entry's extensions stretches the clip), so `moov`'s payload is scanned byte by byte: an `mvhd`, `trak`, `tkhd`, `edts`, `elst`, `mdia`, `mdhd`, `minf`, `stbl`, `stts`, `ctts`, `stsz`, `stz2`, `stsc`, `stco`, `co64` or `moov` type whose size field is 0, 1 or at least 8, other than in the canonical chain `moov` > {`mvhd`, `trak` > {`tkhd`, `edts` > `elst`, `mdia` > {`mdhd`, `minf` > `stbl` > {`stts`, `ctts`, `stsz`|`stz2`, `stsc`, `stco`|`co64`}}}}, is refused, and so is a compressed (`cmov`, `hoov`) or reference (`rmra`) movie or a fragment box (`moof`, `traf`, `trun`, `tfdt`, `tfhd`, `trex`, `mehd`, `sidx`, `mfra`, or `mvex` below `moov`'s direct children) anywhere in `moov`. The scan skips only text ffmpeg reads as strings, at most 1,024 ranges: QuickTime `udta` strings (types starting with 0xA9, after their length and language) and `XMP_` packets in `moov` > `udta` and `moov` > `trak` > `udta`, and iTunes and Keys (`mdta`) `ilst` values in a `meta` in `moov`, a `trak` or their `udta` when the item type is not one ffmpeg parses as a box (it parses an item of type `meta` as boxes) and not `covr`, the value is a single `data` box with plain 32-bit headers that exactly fills the item, and its type is UTF-8 (1) or UTF-16 (2); only the text after the 16-byte `data` header is skipped. Everything else is scanned, including item types, other values, handler names and track names, so such metadata holding a box name (a track name "traffic cam", or a value of another type) is refused: `400` `input_video's metadata (a title, tag or track name) contains an MP4 box name the gateway cannot tell from a hidden box; remove the metadata or re-export the clip` when the name lies in a `udta` or `meta` box. A probe stops after 5 s of work and answers `400` `input_video is not a valid MP4 or MOV file`. A file refused by the layout rules answers `400` `input_video has MP4 boxes outside the standard layout (an extra or hidden track, fragment or compressed header); re-export the clip as a standard MP4`. Its stated duration is the largest of the `mvhd`, `tkhd` and `mdhd` durations (version 0 or 1, `moov` before or after `mdat`; a zero timescale is invalid). A fragmented file (a top-level `moof` or `mfra`, or `mvex` directly in `moov`) answers `400` `fragmented MP4 is not supported; re-export input_video as a standard MP4`. Because headers are the uploader's, the media's own timing is checked against them, and may not run past the stated duration by more than 0.5 s (`400` `input_video's media runs longer than the duration it states; re-export the clip`): for an MP4 track with an edit list, its edit (plus an empty lead-in), and its samples from the edit's `media_time` on (their `stts` sum plus largest `ctts` offset) may not outlast the edit by more than 0.5 s, because a remux that drops the edit plays them; otherwise the sum of its `stts` sample durations plus its largest positive and its largest negative `ctts` composition offset (read as signed in either version, since a negative offset shows a sample before 0). An edit list other than an optional empty edit (`media_time` -1) followed by one edit at media rate 1 answers `400` `input_video has an edit list the gateway cannot measure; re-export the clip without edits`: it can replay or stretch the media past its checked length. A single edit is the track's length, so a stream-copy trim is billed by its edit, not by the pre-roll samples it keeps; that pre-roll (the edit's `media_time`) may run at most 10 s past the edit's own length (plus 0.5 s), about one GOP of a stream-copy cut, else `400` `input_video hides more than 10 s of media before its edit; trim it by re-encoding, or use a clip with less hidden lead-in`. A clip is video only. Every track needs exactly one handler (`mdia` > `hdlr`; none or two is malformed): `vide`, or `tmcd` (QuickTime timecode, a data stream ffmpeg does not decode). A sound track answers `400` `input_video must not contain an audio track; remove the audio (e.g. ffmpeg -i in.mp4 -an -c:v copy out.mp4, or out.mov for ProRes) and upload again`; any other track (subtitles, text, captions, metadata and hint tracks, including the `mebx` metadata tracks iPhone recordings carry, which `-an` drops) answers `400` `input_video must contain only video; remove subtitle, text and data tracks (e.g. ffmpeg -i in.mp4 -map 0:v -c copy out.mp4) and upload again`. Each track has exactly one sample description; a video track's must be a known video codec (`avc1`, `avc3`, `hvc1`, `hev1`, Dolby Vision, `mp4v`, `vp08`, `vp09`, `av01`, JPEG or PNG, ProRes, H.263) and a timecode track's `tmcd`, so no sample description is a sound one; a video entry's `esds` must name a visual codec (objectTypeIndication MPEG-4 Part 2, H.264, MPEG-2, MPEG-1 or Motion JPEG, stream type visual), since ffmpeg takes the codec from it; anything else answers `400` `input_video uses a video format the gateway does not accept; re-encode it as H.264, HEVC, AV1, VP9 or ProRes`. At least one track must be video (`400` `input_video has no video track; upload an MP4 or MOV with a video track`); this is checked first, so an audio-only file gets it, and with a video track a non-audio track's message outranks the audio one (its `-map 0:v` drops both). ffmpeg types a track from every `hdlr` it finds in the `trak` (the last wins), so an `hdlr` anywhere in `moov` is a layout refusal except `mdia` > `hdlr`, a QuickTime data handler in `minf` (component `dhlr`, subtype `alis`, `url ` or `rsrc`) and the `hdlr` opening a `meta` box with subtype `mdir`, `mdta` or `ID32`. These rules are pinned to the ffmpeg 8.1.x mov demuxer, which applies many boxes by type wherever they sit in `moov`: every box type it uses to set a stream's codec type, codec id, codec configuration, sample rate or channel layout, to add streams or stream groups, or to set timing is a layout refusal outside its checked place. `wfex` (ffmpeg reads the track as PCM audio), `iacb` (it writes IAMF audio parameters into the last stream), the other sound configurations (`wave`, `frma`, `enda`, `chan`, `chnl`, `srat`, `dac3`, `dec3`, `ddts`, `dfLa`, `dOps`, `dmlp`, `alac`, `pcmC`, `SA3D`), the other codec configurations ffmpeg reads by type, `mdat` inside `moov`, `iloc` and `iinf` (which add streams) and `chap` have no place at all; `ilst` is allowed only in a `meta` in `moov`, a `trak` or their `udta` (the `meta` in ISO or QuickTime layout), and in a `trak` it may hold no picture item (`covr`, or a value of type 13, 14 or 27), because ffmpeg adds the picture stream there and the trak's later boxes apply to it; an iTunes cover item at movie level is not scanned (it adds only a still picture stream); `avcC`, `hvcC`, `av1C`, `glbl`, `lhvC`, `esds` and `colr` are allowed only as children of the video sample entry, and `dref` only in `minf` > `dinf`. A video sample entry may carry only these children, none nested: `avcC`, `hvcC`, `av1C`, `vpcC`, `esds`, `glbl`, `lhvC`, `d263`, `btrt`, `pasp`, `colr`, `clap`, `fiel`, `gama`, `chrm`, `ccst`, `mdcv`, `clli`, `CoLL`, `SmDm`, `amve`, `dvcC`, `dvvC`, `dvwC`, `st3d`, `sv3d`, `vexu`, `hfov` and the `uuid` ffmpeg's ipod muxer writes, then at most a zero terminator shorter than 8 bytes; any other child (a `sinf`, `schi` or `wave`, a sound extension, an unknown box) answers the video-format message. An audio track is refused outright rather than measured, because AAC and other codecs take their rate and frame length partly from the bitstream. A WebM (EBML magic) answers `400` `input_video must be an MP4 or MOV file; re-export WebM as MP4`, and anything else that is not an MP4 or MOV `400` `input_video must be an MP4 or MOV file`; a file with no stated duration `400` `input_video must state its duration; ...`; a malformed or trailing-data file `400` `input_video is not a valid MP4 or MOV file`. The billed length is the stated duration truncated to milliseconds and rounded up to whole seconds (5.0004 s bills 5, 5.2 s bills 6); it must be one of the model's `seconds` (`400` `input_video must be N to M seconds long for this model ...`). A client `seconds` field must equal it or be omitted (`400` `seconds must be omitted or match the input video's length (N)`), so a client never lowers the hold. The stored clip is served on the item 2a route (`/v1/videos/input-reference/<token>`, a 256-bit token) as `video/mp4` or `video/quicktime` from its container, with the same headers and a write deadline of 30 s plus one second per MiB. It is dropped after 10 fetches, 15 minutes after upload, on a failed create or when the job's close is decided. It is kept after a successful create because the upstream may fetch it again when the queued job starts. This assumes the upstream's fetches fall within the TTL: the relay fetches during the create (the quote, then the queue submit), and the video service normally downloads the clip when the job is queued. A job that first fetches it more than 15 minutes after upload gets `404`, fails and is refunded. The URL is never returned to the buyer. A request that reserved a clip and then failed counts toward the account's refusal budget, and the clip is released on every path except a successful upstream create and job write. The upstream receives the multipart text fields `model`, `prompt`, `seconds` (the billed value), `size` and `input_video=<url>`, and a create that carries a clip may take up to 75 s (a quote of the real clip, then the submit). An upstream `400` for a create that carried a clip with code `video_input_duration_mismatch` answers `400` `video_input_duration_mismatch`, `video_input_rejected` answers `400` `video_input_rejected`, `video_variant_not_offered` answers `400` `video_input_not_offered`, and `video_input_host_not_allowed` answers `503` `video_input_unavailable` (retryable); each is refunded. A model with `video_input: true` must list every whole second between its shortest and longest `seconds`. `/metrics` reports `gateway_video_input_clip_bytes` and `gateway_video_input_clips`. Discovery (item 12) adds `capabilities.video_input`, true exactly when the model has `video_input: true`, the gateway has an https `public.base_url`, and clips to the model are not refused under item 13; then `capabilities.video_input_limits` is `{formats: ["mp4", "mov"], max_bytes, min_seconds, max_seconds}` (the clip cap and the model's shortest and longest `seconds`); a clip must be video only, with no audio track. Item 13's three cases refuse a clip for a `video_input` model with `503` `video_input_unavailable` before any clip memory, billing or upstream call. Configuration (item 10): `video_models[]` entries take optional `video_input` (default false), and `video_relay_routes[]` entries take `video_input` (not with `input_reference` or `end_reference`). The hold (item 3) is sized from the billed `seconds`, and a clip does not otherwise change the hold or the charge.
3. **Billing (SPEC-005 §2.1e item 11).** The gateway mints the media request id (`vid_` + UUID, returned as `X-Request-ID`) and admits a hold of kind `video` for `seconds` units at `size` (the rate card resolution), with no quality, funding `auto` and the caller's key. The refusal cache, the refused-admit budget, the journal share and the journal admit record of `SPEC-006-R032` items 3 and 5 apply unchanged. The job runs only on an active hold for exactly `seconds` units. Its deadline is the model's `timeout_s` (default 1800 seconds, at most 14400), and never later than 90 minutes before the hold's `reap_after`.
4. **Job row and upstream create.** After the hold, the gateway writes the job's row to `gateway.db` (`video_jobs`): ids, hold, model, size, seconds, the upstream base URL the job is created at, status, the decided close, progress, an error code, timestamps and a lease. It stores no prompt and no video bytes. Then it sends the upstream create, rebuilt from the validated fields (`multipart/form-data`: upstream model id, prompt, seconds, size), with only `Authorization`, `Content-Type` and `Accept`, no redirects and a 30-second bound. From the answer it keeps only the upstream job id (a validated token, unique per upstream base) and whether the job is queued or in progress. A failed create is refunded, whether or not the upstream made a job, because the buyer never receives its id: an upstream `400` answers `400` `video_request_rejected`, except the end-frame codes of item 2a (`400` `end_reference_not_supported`, `400` `video_frame_rejected`, `503` `video_end_frame_unavailable`; only the upstream's error code is read), a `429` answers `429` `routed_backend_busy`, anything else `502` `video_upstream_error`. A job cancelled while its create is in flight answers `200` with the cancelled object, and its upstream job is deleted. A successful create answers `200` with the video object. A job is always polled, downloaded and deleted at the upstream base it was created at, with the key of any configured video model at that base, so renaming or removing its model does not strand it.
5. **Lifecycle.** The video object has `id` (`video_` + 32 hex digits), `object: "video"`, `model`, `status` (`queued`, `in_progress`, `completed`, `failed` or `cancelled`), `progress`, `created_at`, `completed_at`, `expires_at`, `seconds` (a string), `size` and `error` (`{code, message}` or null). Error messages are fixed gateway text (`video_generation_failed`, `video_request_rejected`, `video_timed_out`, `video_upstream_error`, `video_upstream_lost`, `video_billing_failed`, and for a refused end frame `end_reference_not_supported`, `video_frame_rejected` and `video_end_frame_unavailable`); upstream error text is never relayed. A poller in every gateway that has a video model leases due open rows for 90 seconds (another gateway takes a row only after its lease lapses), checking first without the write lock whether any row is due, and advances up to 4 at once, starting none after half the lease. It polls the upstream every 5 seconds for a job's first 2 minutes, then every 15 seconds, and polls before applying the deadline. It decides the job's close once: `succeeded` for all requested seconds when the upstream reports `completed` with content that does not expire within 15 minutes (`failed`, `video_upstream_lost`, otherwise); `failed` when the upstream reports any other non-running status, or does not know the job (`404`/`410`) on 3 polls in a row; `timed_out`, with a best-effort upstream delete, past the deadline; and `failed` for a row still without an upstream id 2 minutes after creation. Polling needs a configured video model at the job's upstream base; without one the job is left unleased for a gateway that has one and refunded 30 minutes past its deadline, while decided closes and deadlines are handled by every gateway, with or without video models. The decision is written to the row before the close is sent and never changes; the close is re-sent every 15 seconds until the coordinator confirms it. A job turns `completed` only on a confirmed `succeeded` charge for its own hold that bills between 1 and `seconds` units; an answer for another hold or outcome is re-sent, never trusted. A `succeeded` close answered `media_hold_settled`, `media_hold_not_found` or `media_hold_conflict` ends the job `failed` (`video_billing_failed`) and nothing is delivered. A refund close answered `media_hold_settled` re-sends the identical `succeeded` close: a stored charge for this hold ends the job `completed` (and it is never deleted upstream); anything else ends it refunded. A charge still unconfirmed 15 minutes before the content expires is replaced by a `failed` close: a confirmed refund ends the job `failed` (`video_upstream_lost`); `media_hold_settled` means the charge landed, which the identical `succeeded` close then confirms. A decided refund shows as `failed` or `cancelled` at once; a decided charge shows `in_progress` until it is confirmed.
6. **Recovery.** The row is inserted with `synchronous=FULL` (as durable as the journal; `gateway.db` otherwise commits with `synchronous=NORMAL`), and the job's journal admit record is sealed once it exists: from then on the row is the job's durable record. Journal recovery seals a video admit record whose row exists and leaves the job to the poller; it refunds a record with no row like an abandoned image job (the process stopped between the admit and the row, and the row is written before the upstream create, so no upstream job was ever started). A restart, drain or crash leaves open rows to whichever gateway next takes their lease. A later row update lost to a power failure returns the job to an earlier state, from which it is advanced again (item 5 keeps a charge that already landed).
7. **Cancel and delete.** `POST /v1/videos/{id}/cancel` on an open job decides `cancelled` (a full refund) and only then sends a best-effort upstream delete, so a job that completed in the meantime is never deleted after it was charged. Repeated cancels return the object; a failed or cancelled job returns its object. A cancel that finds the hold already charged (item 5) returns the `completed` object. A completed job, or one whose charge is already decided, answers `409` `video_already_completed` (no buyer cancel after completion, SPEC-005 §2.1e item 9). `DELETE /v1/videos/{id}` answers `{id, object: "video.deleted", deleted: true}`: on an open job it cancels as above (`409` `video_not_ready` while a charge is decided but unconfirmed); on a completed job it deletes the upstream content (best effort) and ends the download window, with no billing change; on a failed or cancelled job it changes nothing. The job's metadata stays readable until it is pruned.
8. **Download.** `GET /v1/videos/{id}/content` serves only a `completed` job (`409` `video_not_ready` otherwise) before its `expires_at` (`410` `video_expired` after, or once deleted, without an upstream call). The gateway streams the upstream's content for the optional `variant` (`video`, `thumbnail` or `spritesheet`; anything else `400`), passes one `bytes=` `Range`, and relays only the status (`200` or `206`), an allowlisted `Content-Type`, `Content-Length`, a validated `Content-Range` and `Accept-Ranges`; an upstream `404` or `410` answers `410` `video_expired`, and an upstream base with no configured credentials answers `502` `video_upstream_error`. When the upstream answers with a redirect to the file, the download alone follows it: at most 3 hops, each to an `https` URL without userinfo; `Authorization` is sent only to the configured upstream's host and port, other hops keep `Range` but never `Authorization` or `Referer` and may use only port 443; and any destination other than that host and port is dialed only after it resolves to public addresses (no loopback, private, link-local, CGNAT or other reserved ranges), using the checked address, from a connection pool separate from the configured upstream's. Content downloads ignore proxy environment variables. A refused hop answers `502` `video_upstream_error`. Every other upstream video call follows no redirect. When the upstream reports a completed job with no `expires_at` and the model sets `content_ttl_s`, the job's `expires_at` is the upstream's `completed_at` plus `content_ttl_s` (the time completion was observed, if the upstream reports no `completed_at` or one in the future), a fixed anchor so a re-poll yields the same expiry; with neither, the job has no `expires_at` and an upstream `404` or `410` on download answers `410` `video_expired`.  It stores and buffers no content. Each gateway streams at most 16 downloads at once (2 per account), at most 4 GiB and 30 minutes per response, with a 60-second write deadline re-armed per chunk and an average of at least 64 KiB/s after the first minute; a stream cut short is aborted so the client sees an incomplete transfer, and `Range` resumes it. Downloads are authenticated by the caller's API key rather than signed object-storage URLs (operator decision for #66: no gateway blob storage and no object-store dependency).
9. **Read and list.** `GET /v1/videos/{id}` returns the caller's own job; an unknown id and another account's job both answer `404` `video_not_found`. `GET /v1/videos?limit=&after=&order=desc` lists the caller's jobs newest first (`limit` in `[1, 100]`, default 20; `after` a video id of the caller's; only `desc` order) as `{object: "list", data, has_more, first_id, last_id}`. Jobs whose create failed are not listed (the buyer never received their id). Terminal rows are kept for 30 days after their last change, then pruned in bounded batches.
10. **Configuration.** `router_backend.video_models[]` entries take `id` (lowercase, matching a coordinator `billing.media_rate_card` video key), `upstream_id`, optional `aliases`, `owned_by`, and `allowed_accounts` (at most 64 trimmed non-empty account IDs; empty allows all accounts), optional `base_url` and `api_key` (both or neither; https unless loopback; they default to `router_backend.base_url` and `api_key`; `api_key` may be an `env:NAME` reference, resolved at startup, and an unset or empty variable fails startup), `sizes` (lowercase tokens, first is the default), `seconds` (distinct durations in `[1, 3600]`, first is the default), `timeout_s` and optional `content_ttl_s` (0, the default, or 28800 to 2592000 seconds: when the upstream reports a completed job with no `expires_at`, the job's `expires_at` is the upstream's `completed_at`, or the time completion was observed if it reports none or a future one, plus `content_ttl_s`; item 8), optional `input_reference` (default false), `input_reference_mode` (`form_url`, the default, or `metadata_content`; item 2a) and `end_reference` (default false; requires `input_reference`; item 2a), and optional `buyer_ref` (default false; item 13). Model ids and aliases are unique across image and video models. All video models at one upstream base (compared with scheme and host lowercased, default port and trailing slash dropped) use the same `api_key`. An operator MUST NOT point a base at a different upstream account while jobs created there are open or their content is unexpired: jobs keep their base, not their key.
11. **Operations and rollback.** `/metrics` reports `gateway_video_jobs_open`, `gateway_video_jobs_close_pending`, `gateway_video_jobs_oldest_close_pending_seconds` and `gateway_video_jobs_overdue_seconds`. `video_jobs` is an unversioned additive table: an older binary ignores it (video admit records are sealed once their row exists, so it sees at most those of creates cut short), and the coordinator's 6-hour stale-hold reaper refunds any hold that no gateway closes. Restoring `gateway.db` from a snapshot can return a job to an earlier state; its close is then decided again; the coordinator's idempotent close and the `media_hold_settled` check of item 5 keep the charge or refund that already landed. Rows created after the snapshot are lost with it; their admit records are sealed, so their holds are left to the reaper (refunded unless already charged), and an operator restoring `gateway.db` checks open video holds first.
12. **Discovery.** `GET /v1/models` lists each video model under the rules of `SPEC-006-R032` item 9, with `modality: "video"`, `output_modalities: ["video"]` and `capabilities` `{video_generation: true, sizes, seconds, input_reference, end_reference}`. `input_reference` is true exactly when the model has `input_reference: true`, the gateway has an https `public.base_url` (item 2a), and start frames to the model are not refused under item 13. `end_reference` is true exactly when `input_reference` is true and the model has `end_reference: true`. A priced video entry adds `pricing` (item 9): `{currency: "usd", unit: "second", per_second_usd` (the lowest per-second rate over the advertised sizes and durations, a "from" rate), `usd_by_resolution_seconds: {size: {seconds: usd}}` (the exact job price for each advertised size and duration, resolved with the coordinator's duration tiers: the tier with the smallest `max_duration_seconds` that covers the duration prices the whole job), and `per_second_usd_by_resolution: {size: usd}` only for sizes whose advertised durations share one rate`}`.
13. **Relay buyer reference (v0.9.206).** A video model is a relay target exactly when its effective base URL, normalized as in item 10 (scheme and host lowercased, default port and trailing slash dropped, path kept), equals one of the relay bases. Scheme, host and path prefix must all match; the host alone never makes a target. The relay bases are `router_backend.video_relay_base_urls` (https URLs, or http on a loopback host, with no userinfo, query or fragment, each listed once after normalization; a bad or repeated entry fails startup). When that list is unset, the comma-separated `MALIBU_RELAY_BASE_URLS` environment value is used. On the upstream create (`POST {base}/v1/videos`, multipart and JSON alike) to a relay target, the gateway MUST send `X-Malibu-Buyer-Ref: hex(HMAC-SHA256(key = secret, message = "malibu-relay-buyer-ref:v1:" + account_id))`. The value is lowercase, exactly 64 hex characters. `account_id` is the UTF-8 bytes of the caller's account id (the value stored on the job), and the secret is used as raw bytes. The secret comes from `router_backend.video_buyer_ref_secret`, or `MALIBU_RELAY_BUYER_REF_SECRET` when that field is unset. Each config field, when set, wins over its environment value. The field may be an `env:NAME` reference: an unset variable fails startup, and a variable set to empty counts as no secret. The secret is never logged or sent. It is usable only if it is at least 32 bytes, has no leading or trailing whitespace, and is not one repeated byte; otherwise it counts as missing and the gateway logs a warning with its length only. The secret's non-secret fingerprint is the first 8 hex digits of SHA-256 over `"fingerprint:" + secret`. Gateways that serve the same accounts MUST use the same secret and the same relay bases. For the TEE gateways, whose logs are discarded, `scripts/ops/gateway-roll.sh` is the check (`check_env_file.py --same-relay-ref`): it compares the secrets by digest and the normalized relay bases, fails if they differ or if only some files set the secret, and prints only the fingerprint. `--mode deploy-prod` and `--mode deploy-standby` require `--peer-env` (the other gateway CVM's env file) whenever the env being deployed sets either value, and compare before anything is deployed; every mode given two or more env files (`--standby-env`, `--prod-env`, `--former-primary-standby-env`, `--peer-env`) compares them. The TEE preflight is stricter than the gateway on purpose: the secret must be 64 hex characters (`openssl rand -hex 32`) or at least 43 base64url characters, and every relay base must be https, while the gateway also accepts http on a loopback host. Every env file the roll script reads, `--peer-env` included, must stay within a strict syntax read the same way by the deploy tooling and the checker: `KEY=VALUE` lines (optionally `export`), comments and blank lines, with no `KEY: VALUE` lines, control characters (U+FEFF included), backticks, multi-line quoted values, backslashes in quoted values or repeated keys; values lose one pair of surrounding quotes. Each file is also read with a port of the deploy tooling's env reader (dotenv v16 `parse()`, as the phala CLI uses it) and refused when the two readings differ in any key or value; the secret digest, the fingerprint and the "is a relay value set" test use the deploy tooling's reading. A secret that breaks the TEE rule never gets a fingerprint. `--peer-env` may not be the deployed file itself. Outside the TEE, when the secret is usable and at least one model is a relay target, the gateway also logs `relay buyer reference active` at startup with the number of relay models and the fingerprint. Rotating the secret gives every account a new reference, which resets the relay's per-account state. The header is never sent on a poll, content fetch or delete, never to another base, and not when the account id is empty. Fail closed: a start or end frame (item 2a) is refused with `503` `video_start_frame_unavailable` (the code and message name start frames for both, since end frames need start frames enabled), before any frame memory, billing or upstream call, in three cases. The first is a model whose base is a relay target while the secret is missing. The second is a model whose base path contains `/_relay/` (case-insensitive) but is not a listed relay base. The third is a relay target when the caller's account id is empty. The gateway logs once at startup the ids of the models whose start frames are enabled but refused, never the secret or a base URL. Text-to-video creates are unaffected, and are sent without the header when the secret is missing. A model with `buyer_ref: true` fails config validation unless its base is a listed relay base and the secret is usable. In the TEE deployment both values come only from the environment: the models fragment may not set them (`deploy/tee/README.md`).

## SPEC-006-R036 — Signed RAM-only dynamic gateway runtime policy plane (#186)

Phase 1 decouples operational gateway tuning knobs from the measured Phala TEE `compose_hash` without weakening enclave integrity or privacy guarantees:

1. **Coordinator feed & reload.** `gateway_policy.{path, signature_path, poll_interval_s, signing_public_keys}` configures a signed `macprovider.gateway-policy.v1` JSON document (`schemas/gateway-policy-v1.schema.json`) and sidecar signature (`{key_id, signature_base64}`). `poll_interval_s` is optional (`0` = default `20s`, else `[5, 300]`). The coordinator verifies the payload at startup, reloads it on `SIGHUP` and on the background poll interval (serialized with monotonic version/SHA CAS and feed-parity checks against `autotune-candidates.json`, signed `rate-card.json`, `rewards.rate_card`, and static `billing.routed_rate_card`), persists a new `billing_config_snapshots` row whenever the effective routed rate card digest changes, and keeps only the active verified `GatewayPolicySnapshot` in RAM. `GET /internal/gateway-policy` (mTLS + service bearer auth) returns `200` `{policy_base64, key_id, signature_base64}` when loaded or `404` `gateway_policy_not_configured` when unset.
2. **Gateway verification & anti-rollback.** When `runtime_policy.enabled` is true (`poll_interval_s` in `[5, 300]`, non-empty `signing_public_keys`), transport alone never grants trust: the gateway verifies canonical `policy_base64`, `key_id` membership in the measured keyring, canonical Ed25519 signature over `"macprovider.gateway-policy.v1\n"` concatenated with the raw policy JSON bytes, strict JSON decoding (`DisallowUnknownFields()` plus EOF check), `schema_version == "macprovider.gateway-policy.v1"`, RFC3339 `generated_at` (max 5 min future skew) and optional `expires_at`, strictly monotonic `version` (rejecting rollbacks and same-version SHA-256 conflicts), negative-value rejection, hard enclave safety clamps (recording sorted `clamped_fields`), and cross-field timeout/reservation invariants (including `quotas.reservation_max_age_hours*3600 >= longestRequestSeconds + 60` and `auth.key_hash_secret` presence when `routing.sticky_enabled` is true).
3. **RAM-only state & cold-start resilience.** Active runtime policies live solely in an in-memory `atomic.Pointer[RuntimePolicy]` and are never persisted to `gateway.db`. On cold start, if the coordinator returns `404` `gateway_policy_not_configured` or is unreachable, the gateway runs cleanly on measured compose defaults (`source: "compose_default"`, `version: 0`); once a verified policy (`version > 0`) is loaded, subsequent fetch or verification failures fail closed and keep the active RAM snapshot.
4. **Hot-reload surface & structural exclusions.**
   - **Phase 1 mutable knobs (with compose defaults inherited when omitted):** `limits.*` (`max_tokens_per_request`, `demo_max_tokens_per_request`, `max_feedback_comment_bytes`, `max_feedback_body_bytes`, `feedback_requests_per_ip_per_hour`, `request_body_bytes`, `model_max_output_tokens`, `model_shared_concurrency`), `quotas.*` (daily token caps, per-rail concurrency/rate/signup caps, `reservation_max_age_hours`, `idless_dedupe_window_seconds`), `capacity.*`, `retry_503.*`, `routing.sticky_*`, `timeouts.*` (phase deadlines and coordinator call context timeouts; `timeouts.coordinator_header_timeout_seconds`, `timeouts.coordinator_connect_seconds`, and the policy poller's own `fetchCoordinatorGatewayPolicy` call stay boot-measured so bad runtime timeouts cannot violate transport header bounds or strand polling), and `auth.wholesale_account_ids`. A policy entry that omits `long_prompt_tokens` or `long_prompt_max_in_flight` keeps the measured value for that model, and an explicit `0` in either turns the long-prompt limit off. A policy `long_prompt_max_in_flight` above the entry's `max_in_flight` is rejected; a measured one above it is lowered to it and reported in `clamped_fields`. Updating `limits.model_shared_concurrency` atomically rebalances FIFO model-slot waiters when capacities rise, exemptions are added, or model rules are removed.
   - **Dynamic model catalog, rate card & Relay routes (v0.9.193):** `public_model_ids` (non-chaining, no `malibu/` or pool keys, no collision with compiled/native models or sealed routes), `demand_model_ids`, `routed_rate_card` (all three credit fields explicit, non-negative `int64`, `cache <= prompt`, canonical keys, no collision with native feeds or conflicting static `billing.routed_rate_card`; static/native rows always win on overlap), and `relay_routes` (non-secret standard text model descriptors strictly allowlisted under `/_relay/{mlx,gpt,claude,gemini,or,text}`, requiring a positive `routed_rate_card` row, hydrated in memory from `router_backend.relay_base_url` / unique static `/_relay/*` origin and origin-bound Relay bearer key; sealed TEE collisions fail closed atomically before committing `runtimePolicy`, while static non-sealed routes take dual-run precedence and unfiltered dynamic descriptors persist across snapshot reloads). Overlay-only models in API key `allowed_models` persist as immutable canonical keys so policy updates cannot brick or re-scope existing keys.
   - **Structurally excluded (measured-only / rejected on decode):** ZDR/EHBP route injection (`ehbp_upstream_url`, `ehbp_enabled`, `ehbp_inbound_token`), inline credentials (`api_key`), arbitrary `base_url`/`upstreams` inside `relay_routes`, `/_relay/tee` in unsealed dynamic `relay_routes`, logging, CORS/OAuth allowlists, `proxy.trusted_cidrs`, `features`, `router_backend`, `settlement`, `notifications`, `storage`, `kill_switch`, `auth.key_hash_secret`, `auth.demo`, `quotas.wallet_free_tier.*` RPC/on-chain settings, `quotas.reaper_interval_hours`, `quotas.stale_settlement_hold_grace_hours`, `timeouts.coordinator_header_timeout_seconds`, and `timeouts.coordinator_connect_seconds`.
5. **Operator observability.** Operator-bearer endpoints `GET /admin/policy` and `POST /admin/policy/reload` inspect status (including `relay_routes_count` when non-zero) and trigger immediate sync (`200` on valid update, `422` `invalid_request` on verification/validation error, `502` `coordinator_unavailable` on upstream fetch failure). `/healthz` adds `policy_version` and `policy_sha256` when enabled or active; `/metrics` exports `macprovider_gateway_policy_{version, applied_timestamp_seconds, reloads_total, fetch_errors_total, verify_errors_total, clamped_fields_total}`.

## SPEC-006-R037 — Reasoning-effort model suffix aliases (#251)

The gateway supports opt-in effort-suffixed model IDs (`<base_model>-<effort>`) across buyer chat, Responses, Anthropic Messages, and model discovery endpoints for clients and IDE integrations that select reasoning depth exclusively via the model string:

1. **Suffix grammar & exact-match precedence.** Recognized suffixes are `-none`, `-minimal`, `-low`, `-medium`, `-high`, `-xhigh`, and `-max` (case-insensitive on lookup, canonical lowercase on emission). Exact matches against configured routed model IDs/aliases or coordinator catalog IDs/aliases ALWAYS take precedence over suffix parsing.
2. **Fail-closed capability resolution.** Suffix stripping applies only when the stripped base model supports reasoning and explicitly supports the parsed effort (`ModelSupportsReasoningEffortAlias` for routed models; cached coordinator `/v1/models` `capabilities.reasoning` and `supported_reasoning_efforts` for fleet models). Non-reasoning models and unsupported effort suffixes are left unstripped and fail closed (`model_not_found`). Under `X-Malibu-Trust: tee` or `zdr`, the mapped trust-tier sibling must also support the resolved alias effort.
3. **Explicit parameter conflict detection.** When an alias effort is active and the caller also provides `reasoning_effort` (Chat Completions), `reasoning.effort` (Responses), or `thinking`/`output_config.effort` (Messages), an equal value succeeds while a differing value returns `400` `invalid_request`. Explicit empty-string values are also rejected pre-dispatch (`400` `invalid_request` for Chat `reasoning_effort`, or the endpoint's native validation code `unsupported_parameter` / `unsupported_content_shape` on Responses/Messages). On `/v1/messages`, `thinking: {"type": "adaptive"}` preserves `thinking` block emission and lets the alias suffix effort win over any `output_config.effort` without conflict (including Claude Code's fixed adaptive + `output_config.effort: "high"` request, v0.9.223); a differing explicit `output_config.effort` with `thinking.type: "enabled"` still returns `400` `invalid_request`.
4. **Canonical downstream identity.** Once resolved, candidate routing rewrite sends the canonical base `model` plus normalized `reasoning_effort` (for `models[]` fallbacks too) so coordinator admission, billing/settled usage, per-key `AllowedModels`, `model_max_output_tokens`, shared model concurrency limits, hosted swarm dollar-cap estimation, and `adapters`/`tools` checks always evaluate against the base model ID.
5. **Model discovery.** Default `GET /v1/models` responses keep `data[]` length bounded and add `capabilities.reasoning_aliases` (`{effort: "<id>-<effort>"}`, excluding exact collisions) on reasoning models; `GET /v1/models?include_reasoning_aliases=true` appends synthetic alias entries (`id`, `alias_of`, `default_reasoning_effort`) per-response without mutating the cached default discovery payload.

## SPEC-006-R038 — `X-Malibu-*` wire branding aliases (#40)

Buyers MAY use the `X-Malibu-*` spelling of the buyer-facing headers. The
legacy `X-MacProvider-*` spelling stays supported and authoritative.

1. **Request aliases.** `X-Malibu-Pool-Select`, `X-Malibu-Privacy-Mode`,
   `X-Malibu-Engine-Select`, `X-Malibu-Retry`, `X-Malibu-Conversation`,
   `X-Malibu-Session-Signature` and `X-Malibu-Session-Timestamp` alias the
   matching `X-MacProvider-*` header. On the buyer routes that read them
   (`/v1/*` and `/auth/wallet-sessions*`), before the route handler runs,
   the gateway folds an alias into its legacy header (byte-for-byte; every
   reader trims) and removes the alias, so
   every existing check (privacy mode, pool and engine selection, sticky
   conversation, retry hint, wallet-session signature) validates one
   spelling. Wallet-session semantic headers stay canonicalized under the
   legacy names.
2. **Fail closed.** An alias sent more than once, or sent with its legacy
   header when the two are not one identical value each (compared
   case-sensitively after trimming spaces), is refused with `400` `invalid_request_error`
   `conflicting_header_alias` (permanent; the Anthropic error envelope on
   `/v1/messages` and `/v1/messages/count_tokens` when the Anthropic
   Messages facade is enabled). The gateway never picks one spelling over the other.
3. **Response mirrors.** Every buyer response that carries
   `X-MacProvider-Privacy-Mode`, `X-MacProvider-Privacy-Mode-Disclosure`,
   `X-MacProvider-Route-Trace` or `X-MacProvider-Engine`, after the gateway's
   validation of that header, also carries the same value as
   `X-Malibu-Privacy-Mode`, `X-Malibu-Privacy-Mode-Disclosure`,
   `X-Malibu-Route-Trace` or `X-Malibu-Engine`. The same holds for every
   other legacy header a buyer response can carry (v0.9.142,
   `MalibuAI/malibu-core#338`), in gateway responses and in the local
   privacy proxy: `X-MacProvider-Streaming-Mode`,
   `-Model-Disclosure`, `-Pool-Manifest-Core-Digest`, `-Privacy-Class`,
   `-Privacy-Assurance`, `-Response-Encryption`, `-Requested-Privacy-Mode`,
   `-Effective-Privacy-Outcome`, `-Request-Encryption-Scope`,
   `-Relay-Blind-Retry-Action`, `-Dedupe` and `-Gateway-FirstByte-Unix-Ms`,
   each mirrored as `X-Malibu-` plus the same suffix. Every value of a
   repeated legacy header is copied, in order. `X-MacProvider-Receipt` has
   no mirror: SPEC-015 AC-15 sizes edge header buffers for one receipt of up
   to 4096 bytes, and a second copy could overflow them on a billed reply.
   The receipt is the coordinator's signed claim, which buyers verify
   themselves (SPEC-015); the gateway checks only its format. The mirror is set at the
   buyer boundary on every write path (status line, body write, stream
   flush). An `X-Malibu-*` mirror without its legacy header, or one an
   upstream supplied, is removed.
4. **Internal namespace.** A buyer-supplied `X-Malibu-Internal-*`,
   `X-Malibu-Prepaid-*` or `X-Malibu-Traffic-Class` header is stripped at
   ingress like the `X-MacProvider-Internal-*` headers and is never a source
   of routing, usage or account metadata. An upstream response copy of any
   of these names is dropped before the buyer response.
5. **CORS.** Browser responses allow the request aliases and expose the
   `X-Malibu-Privacy-Mode`, `X-Malibu-Privacy-Mode-Disclosure`,
   `X-Malibu-Route-Trace` and `X-Malibu-Engine` mirrors. The other mirrors
   are not exposed, like their legacy headers.
6. **Model ownership.** `GET /v1/models` entries report `owned_by: malibu`.
   The gateway normalizes a coordinator `macprovider` value to `malibu`, and
   routed, media and discovered models default to `malibu` when no owner is
   configured. An explicit `owned_by: macprovider` (any case, trimmed) in
   static routed or media model config, or from a discovery source, also
   reports `malibu`; any other configured owner is reported as written.
7. **Wallet-session single values.** Wallet-session signed routes require
   exactly one `X-MacProvider-Session-Timestamp` and one
   `X-MacProvider-Session-Signature` value; otherwise `401`
   `wallet_session_signature_stale` or `wallet_session_signature_invalid`.

## SPEC-006-R041 — Routed voice

Each `router_backend.audio_models` entry has one `kind` and one or more `upstreams`. The gateway calls them directly. An option that belongs to another kind, an id or alias used by any other routed media model, a speech model without `voices` and `formats`, or a realtime model without `voices` MUST fail config load. `path` on an upstream replaces the default request path of the kind.

1. **Gates.** The voice routes apply the checks of `SPEC-006-R032` item 1 in the same order, before the body is read: bearer key, a visible model of the route's kind, the trust tier and routed-lane gates, drain, funding, and the per-account and per-instance job caps. The key's model allowlist applies to the resolved id. A model of another kind answers `404` `audio_model_not_found`.
2. **Billing.** The gateway mints the media request id (`tts_`, `stt_` or `rt_` prefix, returned as `X-Request-ID`; the billing records of a realtime session add a segment suffix, `rt_<id>_0`, `rt_<id>_1`, ...) and follows SPEC-005 §2.1e item 12. The refusal cache, the refused-admit budget, the journal admit record and journal recovery of `SPEC-006-R032` items 3 and 5 apply unchanged. Recovery refunds a voice hold whose job is gone. Admission refusals use the `SPEC-006-R032` codes. The next segment of an open realtime session is outside the refusal cache and budget, so other refused requests of the account cannot end the session.
3. **Upstream order.** Upstreams are tried in order. The next one is tried only after a connection failure, a `429` or another status except `200`, `400` and `422`, so never after output reached the buyer. On the two POST routes a `400` or `422` answers `400` `audio_request_rejected`; a realtime connection has no caller content to reject, so there every refusal tries the next upstream. Upstream error bodies, headers, model ids and provider names MUST NOT reach the buyer.
4. **Speech.** `POST /v1/audio/speech` takes strict JSON: `model`, `input`, `voice`, `response_format`, `instructions`, `speed`, `stream_format` (only `audio`) and `user` (ignored). `input` is at most the model's `max_characters` code points. A field the model does not support answers `400`; it is never dropped silently. The audio is streamed as it arrives. Characters of `instructions` count as input. When the audio ends early, the gateway cuts the connection, so an incomplete file cannot look complete. The gateway reads up to 4 MiB ahead of the buyer, and the model's `timeout_s` runs only while the upstream is the one being waited for. The job is refunded when the upstream failed on its own, when `timeout_s` ran out, or when the gateway shut down or was fenced. It is charged when the buyer left or read too slowly to finish, or when the upstream failed right after it had to wait 10 seconds or more for the buyer. After three jobs of an account ran out of time with audio already sent, within an hour, the route answers `429` `rate_limited`. Delivery ends after the time it takes to play the input at 4 characters a second and the requested `speed`, at least 15 and at most 45 minutes. `max_characters` is at most 10,000.
5. **Transcription.** `POST /v1/audio/transcriptions` takes multipart with one `file` of at most 25 MiB in WAV, MP3, FLAC, OGG, WebM, M4A or AAC (checked from its bytes, not its name), `model`, and optionally `language`, `prompt`, `temperature`, `response_format` (`json`, `text`, `verbose_json`) and `timestamp_granularities[]`; every other field may be sent once. The caller's file name is not forwarded. The answer is allowlisted and carries `usage: {type: "duration", seconds}`, the billed length. It is delivered only after the confirmed charge. The billed length is the one the upstream reports (`duration` or `usage.seconds`). An upstream that reports none cannot serve the model: the job is refunded. `request_verbose_json` asks the upstream for `verbose_json` whatever the caller asked for. The gateway's own count of WAV, MP3 and AAC audio only sizes the hold and refuses a file above the model's `max_audio_s`; other files are held for one second per 32 bytes, at most `max_audio_s`. A WAV header with two format chunks or an inconsistent sample layout answers `400`. When the upstream reports over a second more audio than was held, the transcript MUST NOT be delivered: the job is refunded and answers `400` `audio_request_rejected`, and after three of these within an hour the account gets `429` `rate_limited` on this route.
6. **Realtime connection.** `GET /v1/realtime?model=<id>` upgrades to a WebSocket. A request without a valid upgrade answers `426` `websocket_required`. The key is sent only as `Authorization: Bearer`; browser subprotocol credentials are not accepted. The first segment is held, and the upstream connected, before the upgrade is answered, so refusals arrive as normal HTTP errors.
7. **Realtime events.** Events use the OpenAI Realtime GA shapes. Caller events and their fields are allowlisted, parsed, and rebuilt before they are forwarded, so a duplicated or differently cased key cannot bypass a check. Only `function` tools are accepted; stored prompts, tracing, and image URLs that are not `data:` URLs are refused, and so is `conversation.item.retrieve`. A caller `model` inside a session is dropped. Input transcription uses the configured model and is refused when none is configured. A refused event answers a non-fatal `error` event with `unsupported_option`, `unsupported_event` or `invalid_request` and is not forwarded. One response runs at a time: a `response.create` during another answers `conversation_already_has_active_response`. Text is capped at 32 KiB a field, 64 KiB an event and 512 KiB a session (`usage_limit_exceeded`, non-fatal); text refused by the legal safety check counts. That check covers every text field and each string of tool definitions and metadata; names and ids are limited to 128 letters, digits and `_.:-`. Server events are allowlisted by type and field, `session.model` is the public id, the transcription model and the session `instructions` are left out, upstream error messages are replaced, and an upstream error code that is not about the caller's event becomes `provider_error`.
8. **Realtime end.** The gateway sends an `error` event with the code and then a close frame with the code as its reason: `1000` `idle_timeout` (5 minutes without a message), `max_session_duration` (the model's `max_session_s`, default 1800, at most 3600) and `provider_closed`; `1008` `budget_exhausted` (balance, funding, key budget or allowance does not cover the next segment; another refusal carries its own code), `access_revoked` (the key, its model allowlist and trust tier, the account, the lane gates and the public kill switch are checked again for every segment), `rate_limited` (above 512 KiB/s sustained, where every event and control frame counts 1 KiB more than its size), `usage_limit_exceeded` (more tokens than `max_tokens_per_minute` allows for the time held so far) and `client_frame_rejected` (not a JSON text event, or above 1 MiB); `1011` `provider_unavailable` (also when the upstream sends no event within 10 seconds), `provider_event_too_large` (an upstream event above 4 MiB) and `media_billing_unavailable`; `1012` `server_restart`. The connection is closed within 2 seconds of the end, whatever the caller does. A shutdown or a replication fence ends open sessions; a shutdown waits, bounded, for their holds to close.
9. **Privacy.** Input text, audio, transcripts and event payloads MUST NOT be logged or stored. The gateway keeps only the media line item and session metadata (id, account, model, end reason, seconds).
10. **Discovery.** `GET /v1/models` lists each voice model under the visibility rules of `SPEC-006-R032` item 9, with `modality` `speech`, `transcription` or `realtime` and matching `input_modalities`, `output_modalities` and `capabilities`. A priced model carries `pricing` with `unit: "character"` and `per_million_characters_usd`, or `unit: "second"` with `per_second_usd` and `per_minute_usd`. Clients that build a chat model list MUST skip these modalities.

## SPEC-006-R042 — Operator key scopes

The gateway's operator routes are authorized by an `Authorization: Bearer` key. Each key is compared in constant time, and a key that is not configured never authorizes. Where this or another spec says that a gateway route takes "the operator bearer" or "the operator key", the key class of this section applies.

1. **Keys.** The `admin` config block holds `operator_key`, `replication_key` and `read_key`. `coordinator.operator_key` is the credential the gateway presents to the coordinator's operator listener; it is not a key of this block.
2. **Route classes.**
   - **Read.** `GET` or `HEAD` on `/admin/signup-metrics`, `/admin/signups/summary`, `/admin/notifications/stats` and `/admin/metrics`, and the internal series of `/metrics` for a caller that is not on loopback: `read_key` or `operator_key`. These routes return counts and aggregates only.
   - **Replication status.** `GET` or `HEAD` on `/admin/replication/status`, on a primary or a standby: any of the three keys.
   - **Replication control.** `/admin/replication/fence`, `/admin/replication/unfence` and `/admin/replication/demote-reset` on a primary, and `/admin/replication/promote` on a standby: `replication_key` only.
   - **General.** Every other `/admin/*` route (`/admin/seller/*` and `/admin/explorer/*` included), any other method on a read or status route, the operator arm of `/admin/tickets*` and the operator branch of `GET /v1/receipts/{id}`: `operator_key` only.
   A key of another class answers `401` `invalid_operator_token`, like a wrong key.
3. **Transition flag.** `admin.accept_legacy_operator_key` defaults to `true` in this release. While it is `true`, `coordinator.operator_key` is accepted on every route class. With `false`, it is accepted on no gateway route, and `operator_key` and `replication_key` MUST be set. The default changes to `false` only in a release in which every shipped gateway config carries the `admin` block.
4. **Startup validation.** A configured `admin` key MUST hold at least 32 bytes. The three keys MUST differ from each other and from `coordinator.operator_key`, `coordinator.service_token`, `support.agent_token`, `support.approver_token` and the wallet session secrets (`auth.wallet_sessions.wallet_fingerprint_secret` and `bearer_hash_keys`). An `env:` reference that resolves to nothing is an error. A config that breaks one of these rules MUST fail load with a message that names the field and never the value.
5. **Counters.** `/metrics` (internal readers) and `/admin/metrics` export, without any log line: `gateway_admin_auth_failures_total{class}` (requests refused for a missing or wrong bearer), `gateway_admin_legacy_key_accepted_total{class}` (requests authorized only by `coordinator.operator_key`) and the gauge `gateway_admin_legacy_key_enabled`. `class` is `admin`, `replication`, `read` or `tickets`. A refusal on the replication status route counts as `read`. A buyer route with an optional operator branch counts no failure.
6. **Edge.** In the TEE production deployment (`deploy/tee/docker-compose.prod.yaml`) the public TLS origin forwards to the gateway, under `/admin`, only `/admin/tickets`, `/admin/tickets/*` and `GET` on `/admin/replication/status`, `/admin/signup-metrics`, `/admin/signups/summary` and `/admin/seller/analytics`. Forwarding does not change a route's key class: `/admin/seller/analytics` stays a general-class route. Every other `/admin/*` path answers `404` there. The instance origin (`:8080`) forwards `/healthz` and `/admin/*` and answers `404` for every other path. `scripts/check_tee_compose.py` enforces both lists. The standby deployment forwards `/healthz`, `/admin/replication/status` and `/admin/replication/promote` only, as before.

## SPEC-006-R043 — Gated keys

A gated key is limited, by code constants in the measured gateway and tee-router, to sealed chat with a fixed list of tee-router models. No database row, runtime policy, kill switch or env value can widen what it may do.

1. **Format.** A gated key is `mp_gatedkey1` (the key prefix `mp_` and the 9-character marker `gatedkey1`) followed by 32 random bytes in unpadded base64url. The stored 12-character `key_hash_prefix` holds the whole marker. Every other key the gateway mints is drawn again while its random part would start with the marker, so no ordinary key carries it. The key validator, the support redaction patterns and the SDK key pattern accept it.
2. **Minting.** Device sign-in (`SPEC-006-R040`) mints a gated key whenever the stored client name is `malibu-iphone`. `POST /v1/auth/apple/exchange`, `POST /v1/auth/email/verify` and `POST /auth/handoff/exchange` mint one when the request body's optional `client_name` is `malibu-iphone` (compared without case or surrounding space), and the App Attest guest route mints only gated keys (`SPEC-006-R046`). The name is chosen by the caller; choosing it only adds the limits below. No other route mints a gated key.
3. **Pre-ship check.** Before the first release with gated keys is deployed, `scripts/ops/gated_key_marker_check.py`, run against a read-only copy of every gateway database, MUST find no active key whose stored prefix starts with the marker; otherwise another marker is chosen.
4. **Route allowlist.** A request that carries a gated key in any header or in the query string is refused with `403` `gated_key_forbidden` before any handler, unless it is exactly one of: `POST /v1/chat/completions`; `GET /v1/models`; `GET /v1/balance`; `GET /v1/plans/me`; `POST /auth/api-keys/{key_id}/revoke`; `GET /v1/app/free-quota`; `POST /v1/auth/appattest/link`; `GET /v1/ehbp/upstream-evidence/sha256:<64 lowercase hex>`. The check is a plain substring match on the gated prefix in every header value and in the raw and decoded query, by design: the gateway reads keys from several headers and cannot tell a credential from other text, so any request that carries the prefix anywhere (also in a `Referer`, a cookie or a user agent) is treated as gated, which only narrows it. An ordinary request that happens to carry the prefix is refused and can be sent without it. A table test covers every route the gateway router registers (the standby and replication listeners serve operator routes only and refuse a buyer key).
5. **Chat.** A gated chat request MUST authenticate with the gated key as its bearer and MUST be sealed (EHBP, `chat_completions` family). Its model MUST be on the code-constant gated model list (`deepseek-v4.1-flash-1214-uncensored-tee`); any other model, plaintext or relay-blind is refused before billing with `403` `gated_key_forbidden`; an EHBP family header other than `chat_completions` gets the usual `400` `invalid_ehbp_family` first.
6. **Listed models.** For every key, a listed model, named directly, through a models-configuration alias or through a reasoning alias, is served only through a route whose upstream is exactly the measured tee-router listener (`http://127.0.0.1:18443`, a code constant). With no such route the request gets `503` `tee_route_unavailable` (the code of every TEE model without an attested route) before billing, whatever the models configuration or the sealed-only setting says; a plaintext request for it with any other key gets `400` `ehbp_required` (a gated key gets `403`, item 5).
7. **Account routes.** A gated key is never rotated (`POST /auth/api-keys` answers `403`), cannot look up or approve a device code, and revokes only itself.
8. **Hop markers.** The gateway sends `X-Malibu-Gated-Key: 1` to tee-router for every gated request and for no other. tee-router treats any non-empty value as gated; the header only adds limits. tee-router answers every gated request with `X-Malibu-Gated-Applied` set to a code-constant value, which changes whenever the limits it applies change, and never copies that header from upstream; a gated response without it closes the hold at zero, counts against the route's breaker and gets `503` `safety_check_unavailable`, and its body is never relayed. tee-router refuses, with `400` `gated_parameter_unsupported` and before any upstream call, a gated request that is not sealed chat completions, that carries a top-level field outside `model`, `messages`, `stream`, `stream_options`, `max_tokens`, `max_completion_tokens`, `temperature`, `top_p`, `stop`, `seed`, `frequency_penalty`, `presence_penalty`, `reasoning_effort`, `n` and `logprobs` (matched exactly, so case variants are refused), that asks for `n` other than 1 or for `logprobs`, or whose messages are not plain-text `content` (with optional `name`) from the `system`, `developer`, `user` or `assistant` role.
9. **Refusals passed on.** For a gated request the gateway answers tee-router's own plaintext refusals with the same status and code in its usual error envelope (`retryable`, and `Retry-After` for the retryable one): `400` with `content_policy_violation`, `context_too_long`, `unsupported_language` or `gated_parameter_unsupported`, and `503` `safety_check_unavailable` (retryable). tee-router emits these codes once its gated checks need them; the gateway already passes them on. The hold of a `400` closes at zero with the reason any upstream `400` uses (`upstream_rejected`). A `503` `safety_check_unavailable` closes at zero like any upstream error and is not counted against the routed backend's breaker. Upstream error bodies are sealed, so their codes cannot be read or imitated at the gateway. For any other key these bodies are scrubbed as before.
10. **Telemetry.** Demand telemetry (demand events, funnel and public model statistics) is suppressed for every gated request, allowed or refused.
11. **Concurrency.** At most 2 gated chat requests per account run at once (an in-memory limit per gateway); more get `429` `gated_key_concurrency_limit` with `Retry-After: 1`.

## SPEC-006-R046 — App Attest guest chat and the free lane

Behind `features.app_attest_guest` (default off; every new setting below is off or inert while it is off). The block is enabled only with `unfunded_accounts: true`, a non-empty `app_ids` list (`<team prefix>.<bundle id>`, comma-separated; deployments set it as an `env:` reference) and a `model` on the gated model list, or the gateway does not start.

1. **Challenge.** `POST /v1/auth/appattest/challenge` (no auth) returns `{challenge, expires_at}`: 32 bytes, unpadded base64url, made of 16 random bytes, an 8-byte expiry five minutes ahead and 8 bytes of an HMAC under a subkey of `auth.key_hash_secret`. Nothing is stored until the challenge is used; a used challenge is recorded until its expiry and refused again with `400` `appattest_challenge_invalid`.
2. **Mint.** `POST /v1/auth/appattest/guest` takes `{key_id, challenge, attestation}` for a new App Attest key or `{key_id, challenge, assertion}` for a known one (bodies over 32 KiB get `413`). The client data hash is `SHA-256("malibu-appattest-v1|guest|" || challenge)`. The challenge is checked and spent first; then the attestation (CBOR `apple-appattest`, chain to the pinned Apple App Attest root, nonce, key id, `rpIdHash` of a listed App ID, counter 0, production AAGUID unless `allow_development`) or the assertion (ECDSA P-256 over the nonce, a listed App ID, a counter strictly above the stored one, kept by compare-and-set). An attestation for a key id already stored is refused. One write transaction then creates or reuses the device's guest account (concurrency class `app_guest`, no identity), revokes the device's previous guest key and stores a new gated key, answering `{api_key, key_id, key_prefix, expires_at, quota}`. Limits: per address, per /24 (IPv4) or /48 (IPv6) and gateway-wide per-minute limits on both routes, new devices per address and per day, and mints per device per day (`429` `appattest_rate_limited`). Errors: `503` `appattest_disabled`, `401` `appattest_invalid`, `401` `appattest_unknown_key` (a key the server does not know; the app makes a new one), `403` `appattest_device_blocked`.
3. **Guest keys.** A guest key is a gated key (`SPEC-006-R043`) valid `guest_key_ttl_minutes` (default 24 hours) from its mint; after that, or once superseded, sealed chat answers `401` `app_guest_key_expired`. `GET /v1/balance` and `GET /v1/plans/me` answer `403` `app_guest_no_account`, and the link route refuses guest keys the same way. A guest key is served only by the free lane, never by the coordinator.
4. **Free lane.** Sealed chat on the configured model, paid by Malibu, with no billing hold or journal record for guest keys. Each request reserves one message, keyed by a random token the gateway makes for that admission, against the device's daily count (`per_device_daily_messages`, default 10, `429` `app_free_device_limit`), the global daily count (`global_daily_messages`, default 2,000) and, for a device first seen that day, a share of the global count (`new_device_share_percent`, default 25), both `429` `app_free_global_limit`. A message is given back when the request was never written to tee-router, and after the write only for a Malibu-side failure that gave the caller no answer: a transport error, a tee-router `5xx` (including `safety_check_unavailable`), `429`, `401`, `402`, `403`, a missing gated acknowledgement, a `422` key mismatch, any other `4xx` than those below (tee-router refuses those before the model runs), or a `200` cut off before its first content frame (the gateway reads only the plaintext frame lengths of the sealed answer, never its content; the evidence frame that opens an attested stream, as told by tee-router's response `Content-Type`, is not content). A written message stays counted for an answer that delivered any frame of content (even if then cut off), a gated `400` pass-through refusal of the request, a `413` `upstream_response_too_large`, a client disconnect after the write, and the `free_max_seconds` limit. Give-backs are capped at `max_give_backs_per_device` per device per day and restore the device, global and new-device counts; a written request that was given back is still in the daily cost row. The output is capped at `free_max_output_tokens` (default 16,384), the sealed body at `free_max_request_bytes` (default 64 KiB, `413` `app_free_request_too_large`), and the time at `free_max_seconds` (default 300). At most `free_max_in_flight` free requests run per gateway and one per device (`429` `app_free_busy`). With the block off guest keys get `503` `app_free_unavailable`. A daily aggregate (messages, requests, tokens) is the only usage record.
5. **Link.** `POST /v1/auth/appattest/link`, with a gated account key and a proof whose client data uses the purpose `link`, links the device to that account key and revokes the device's guest key. The link names one account key and ends when that key is revoked.
6. **Unfunded accounts.** For a linked account key on gated sealed chat with the configured model, the free lane serves the request instead when the coordinator admit is refused with `402` `insufficient_balance` and no offline admit applies; when the clamped retry after `insufficient_balance` allows fewer output tokens than the free cap (the free message is reserved first and the clamped hold is then cancelled; if the free lane refuses, the clamped paid answer is served); when the admit applies Unlimited, which sealed chat does not offer (the hold is closed at zero); and when the coordinator cannot be reached and no offline admit applies. The request uses the device's daily count. `key_budget_exceeded`, `allowance_exhausted` and `plan_*` refusals never move a request to the free lane.
7. **Quota and admin.** `GET /v1/app/free-quota` (guest key or the linked account key) returns `{limit, used, remaining, resets_at, global_exhausted}`; `404` `app_free_not_linked` for any other key. `GET /admin/app-attest/summary` (read scope) returns the effective limits and eight days of aggregates; `POST /admin/app-attest/block` (`{key_id}`, operator scope) blocks a device; `GET`/`POST /admin/app-attest/override` (operator scope) stores an override that can only turn the block off or lower a shared limit, never raise one above the deployed value.
8. **Retention.** Devices idle 30 days are deleted with their guest key revoked (blocked devices are kept); daily counts are kept 8 days; used challenges until their expiry.
9. **Handover.** The five answer-path free-lane store calls (`AppAttestOverride`, `AppGuestDeviceForAccount`, `AppLinkedDeviceForKey`, `ReserveAppFreeMessage`, `SettleAppFreeMessage`) are in `handoff.Answers` (with `SettleAppFreeMessage` in `settleCalls` so it uses `SettleWait` because free-lane requests write no settlement journal), and the six App Attest / free-lane error sentinels (`ErrAppAttestReplay`, `ErrAppAttestBlocked`, `ErrAppAttestLimit`, `ErrAppFreeDeviceLimit`, `ErrAppFreeGlobalLimit`, `ErrAppFreeDuplicate`) are in the `handoff` wire sentinel set, updating `handoff.Contract`. Auth, quota, admin, and pruner calls (`ConsumeAppAttestChallenge`, `LookupAppAttestDevice`, `MintAppAttestGuest`, `LinkAppAttestDevice`, `AppFreeUsageFor`, `BlockAppAttestDevice`, `AppFreeSummary`, `SetAppAttestOverride`, `PruneAppAttest`) stay local because they do not run on `answerRequest` paths. `ReserveAppFreeMessage` deduplicates retries via its random admission token (`ErrAppFreeDuplicate`) and `SettleAppFreeMessage` is idempotent on replay (with bounded retry on transient `DeadlineExceeded` / SQLite lock errors). `features.app_attest_guest.enabled` remains `false` until the updated contract is deployed on both gateways; during the upgrade switch from an older `handoff.Contract`, the former primary holds/forwards new requests and drains running answers before switching.

## SPEC-006-R044 — Layer 2 Cross-Model Auto-Routing

Gated behind `router_backend.auto_routing_enabled` (default `false`) and `router_backend.auto_routing_timeout_ms` (default `1500`, `[0, 10000]`).

1. **Selectors & bounds.** Accepts presets (`auto`, `malibu/auto`, `malibu/auto-tee`, `malibu/auto-coding`, `malibu/auto-reasoning`, `malibu/auto-uncensored`) and metric prefixes (`aa:`, `singularity:`, `coding:`, `reasoning:`, `uncensored:`). Refuses TEE/privacy (`400 privacy_mode_unsatisfied`), Demo/WalletSession/lane refusals, multi-model `models[]`, and duplicate/case-variant/empty/BiDi `conversation_id` (`400 invalid_request`). Bounds all 8 resolve fields pre-marshal (`model <= 128` B, `conversation_id <= 256` B, scalars `<= 256` B, `allowed_models <= 512` slugs, zero-AST `data:` compaction within `1 MiB`).
2. **Resolution & pinning.** Runs eligibility/trust on unfiltered `rawTargets` first (preserving `rawTargets[0]` anchor), filters strict `/_relay/` legs on Relay origin, promotes `+zdr` to ZDR (`modifiers.zdr == true`), resolves via `/_relay/auto/v1/resolve` (`outbound.NewTransport()`), re-verifies the surviving leg before pinning `<origin>/_relay/auto/v1/chat/completions`, checks `unlimitedTargetsFor` on `autoMatched` under `UnlimitedApplied`, blocks WS/spillover/sellers, and excludes synthetic `/_relay/auto` from breakers/affinity/TTFT/stats.
3. **Billing & headers.** Admits/closes holds on the exact concrete model; allows one pre-byte failover on `auto_no_available_offers` (not `auto_routing_disabled`/`auto_routing_shadow_only`), clamped to 1 attempt under `Idempotency-Key` or client `X-Request-ID`. Strips inbound `X-Malibu-Auto-*`, exposes `X-Malibu-Auto-Reason`/`X-Malibu-Auto-Model` in CORS and stamps on 2xx/`earlySSEHold.commit()`, classifies all `auto_*` codes, and caches `/v1/models` presets (`30s` SWR, `(origin, sha256(apiKey))`).
