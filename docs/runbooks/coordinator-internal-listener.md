# Coordinator internal listener and gateway payout token

This runbook moves the gateway-facing `/internal/*` routes of the coordinator
to their own loopback listener, and gives the seller-ledger and account payout
routes their own gateway credential. Hosts, site names and secret values stay
in the private operator checklist, never here.

## 1. What changes

| Setting | Where | Default | Meaning |
|---|---|---|---|
| `listen.internal_port` | coordinator | `0` (off); `8445` in `coordinator/dist/coordinator.yaml` | Third listener that serves the gateway `/internal/*` routes and nothing else. |
| `listen.internal_bind_address` | coordinator | `127.0.0.1` | Must be a loopback IP address (`127.0.0.1` or `::1`), not a name. |
| `listen.internal_routes_on_public_ports` | coordinator | `true` | Also serve those routes on the buyer and provider listeners (rollout). `false` needs `internal_port`. |
| `auth.gateway_payout_token` | coordinator | unset | When set, the gateway credential every `/internal/seller-ledger/*` route (summary, payouts including submit, fail and confirm, withdraw, wallet bind, convert credits, config, accounts, freeze) and every `/internal/payout-account/*` route accepts. Passes the operator-key strength check (at least 32 bytes, not repetitive), distinct from every other coordinator credential. |
| `auth.gateway_payout_rollout` | coordinator | `false` | Rollout only: also accept `auth.gateway_service_token` on those routes. Needs `auth.gateway_payout_token`. |
| `coordinator.payout_token` | gateway | unset | The credential the gateway sends on those routes. Must equal the coordinator's `auth.gateway_payout_token`. Unset (or an empty env value) sends `service_token`, as before. At least 32 bytes, not repetitive, distinct from the gateway's other credentials. |
| `COORDINATOR_PAYOUT_TOKEN` | TEE compose (prod, standby, staging) | `${COORDINATOR_PAYOUT_TOKEN:-}` | Optional encrypted env value behind `coordinator.payout_token`. The name must be in every env file; an empty value means unset. |

The deploy gates (`coordinator/dist/check-deploy-config.sh` and the
co-located deploy's credential proofs) take both payout tokens as 64 hex
characters, the form `openssl rand -hex 32` gives.

Routes served by the internal listener: every gateway `/internal/*` route the
buyer and provider listeners serve today (routed billing, media billing,
seller ledger, account payout, affiliate, prepaid, plans, promos, activity,
FLOP, stake allowance, sticky purge, routing metadata, gateway policy, EHBP
keys, settlement finality and receipts, creator trust pools). The listener
has no route table of its own: a request goes through the buyer handler
chain, and the base of that chain hands any `/internal/*` path no buyer
wrapper took to the provider mux. A new route therefore needs no change to
the listener. The MDM webhooks under `/internal/mdm/` are not gateway routes:
they stay on the provider listener, where the local MDM server calls them.

Everything else (provider WebSocket, `/admin/*`, `/poolz`, `/v1/*`) stays
where it is, and the internal listener answers `404` for it. The gateway's own
config does not change for the listener move: the gateway link (the mTLS
proxy in front of the coordinator that the gateway reaches through
`COORDINATOR_BUYER_URL` and `COORDINATOR_OPERATOR_URL`) routes `/internal/` to
the new port.

The public coordinator site must never forward to the internal port. Its
explicit `location /internal/ { return 404; }` stays, and
`TestPublicNginxSitesNeverProxyInternalPort` fails if a site or snippet in
`coordinator/dist/` references the port. With
`internal_routes_on_public_ports: false` the public listeners refuse any path
whose decoded or escaped form is under `/internal/`, so an encoded path that
nginx normalises to another location still cannot reach these routes.

### Metrics for the rollout

Both are on the provider listener's `/admin/metrics` (operator key) and, when
stats are on, its `/metrics`:

- `coordinator_gateway_internal_requests_total{listener}`: gateway
  `/internal/*` requests by the listener they arrived on (`internal`,
  `buyer`, `provider`). Step 6 waits until `buyer` and `provider` stop
  growing.
- `coordinator_gateway_payout_routes_requests_total{route,credential}`:
  seller-ledger and payout-account requests a gateway credential opened, by
  route (`seller_ledger`, `payout_account`) and credential (`payout_token`,
  `general_token`). Step 5 waits until `general_token` stops growing while
  `payout_token` grows.

Counters restart from zero when the coordinator restarts: read them as
`increase(...[1h])`, or note any restart inside the window.

## 2. Why this design

- **Separate listener.** The money routes were reachable on the same ports
  as the public provider and buyer surfaces; only the public site's
  `/internal/` 404 kept them off the internet. On their own loopback port, a
  later mistake in the public site (a wider `location`, a regex
  `proxy_pass`) cannot expose them, and only the gateway link has a path to
  them. A loopback TCP port was chosen over a unix socket because the gateway
  link is an nginx `proxy_pass` that already speaks TCP to the coordinator,
  and the coordinator's other listeners are TCP; no new socket permissions or
  systemd changes are needed.
- **Separate payout credential.** The general gateway token is sent on every
  request (admit, close, routing) and lives in more places. Seller
  withdrawals, seller wallet binds and account payout wallet binds now need a
  second token, so a leak of the general token alone can no longer bind a
  wallet or start a withdrawal for an arbitrary account. It does not close
  every route to money; see "Not done here".
- **Rollout flags instead of a flag day.** `internal_routes_on_public_ports`
  and `gateway_payout_rollout` let each side move on its
  own, so the gateway-to-coordinator link never breaks.

### Not done here (follow-ups)

- **Seller attribution.** Done in a later change: see section 6. Until
  `routed_billing.require_seller_binding` is on, a holder of the general
  token can still close a hold that has no recorded seller naming a seller
  of their choice.
- **Signed per-request account context.** A context signed by the gateway
  does not help when the gateway itself is compromised (it holds the signing
  key); against a leak of a token alone, the separate payout token and the
  mTLS-only path already apply. A context signed from the buyer's own session
  would help, and is a larger change across the gateway, the console and the
  coordinator.
- **Co-located gateways.** A gateway that calls the coordinator ports
  directly (for example `coordinator.buyer_url: http://127.0.0.1:8443`) uses
  one base URL for both `/internal/*` and other paths, so it cannot point at
  the internal port as it is. Before step 6, either put a small loopback
  proxy in front of it (an nginx server on another loopback port that sends
  `/internal/` to `127.0.0.1:8445` and everything else to the buyer or
  provider port, with the gateway's URLs pointing at that proxy), or retire
  it. Until then keep `internal_routes_on_public_ports: true`;
  `check-deploy-config.sh` refuses `false` while the gateway config points at
  a coordinator port on any local address. A gateway `coordinator.internal_url`
  setting would remove the need for the proxy.
- **Defaults.** Both protections ship off by default for the rollout. Once
  step 6 is done everywhere, flip the defaults (`internal_routes_on_public_ports:
  false` in the dist config, and the payout token required when the seller
  marketplace is on) and remove the two rollout flags.
- **Rotation without the general token.** The rollout flag accepts the
  general gateway token, not an older payout token, so a rotation briefly
  reopens the payout routes to the general token (see section 5). Accepting
  a previous payout token for a short window would close that gap.
- **Monitoring.** Add an authenticated probe of the internal listener (for
  example `/internal/routing` with the general token expecting `200`) to the
  coordinator monitor.

## 3. Deploy order

Each step is safe to stop after. Do not start a step before the previous one
is verified. Steps 1 and 2 are independent of steps 3 to 5.

**Rollback runs in reverse order only.** Once step 2 is done the gateway link
sends every `/internal/` call to the internal port, so a coordinator that does
not listen there (a release older than this change, or `internal_port: 0`)
cuts every gateway admit, close, balance and payout call. Once step 4 is done
the gateways send the payout token, so a coordinator that does not accept it
(a release older than this change, or no `auth.gateway_payout_token`) refuses
every seller-ledger and payout-account call, and a gateway with the seller
marketplace on will not start. That includes recovering an unrelated bad
deploy by going back to an older coordinator release. Once step 5 is done the
coordinator refuses the general token on those routes, so a gateway that
stops sending the payout token (a blanked value, or a gateway release older
than this change) fails the same way.

| To undo | First undo | Then |
|---|---|---|
| Step 6 | nothing | set `internal_routes_on_public_ports: true`, restart |
| Step 5 | nothing | set the rollout flag `true`, restart |
| Step 4 | step 5 | blank `COORDINATOR_PAYOUT_TOKEN` (keep the name), roll the gateways |
| Gateway to a release older than this change | step 5 | roll that gateway back; for a TEE gateway also remove `COORDINATOR_PAYOUT_TOKEN` from its env file, or its compose check fails |
| Step 3 | step 5, step 4 | remove both auth keys, restart |
| Step 2 | step 6 | restore the previous link site, reload |
| Step 1 with `internal_port: 0` | step 6, step 2 | set `internal_port: 0`, restart |
| Coordinator to a release older than this change | step 6, step 2, step 5, step 4, step 3 | previous release |

### Step 0: keep TEE rolls working

Right after this change merges, add the line `COORDINATOR_PAYOUT_TOKEN=` (empty
value) to the encrypted env file of every TEE gateway (prod, standby,
staging). The compose files reference the name, so `check_env_file.py` and
`verify_app_compose.py` refuse any later roll, even an unrelated one, until
the name is there. An empty value changes nothing at runtime.

Commands below run on the coordinator host. Keep tokens out of the command
line and shell history: write each `Authorization` header to a file with
mode `0600` (for example `/run/user/<uid>/gw-auth` holding
`Authorization: Bearer <token>`) and pass it with `-H @file`.

### Step 1: coordinator with the internal listener (no behaviour change)

1. Check the port is free: `ss -ltn 'sport = :8445'` lists nothing. A bind
   failure stops the whole coordinator.
2. Deploy the coordinator release that contains this change. The dist config
   sets `internal_port: 8445` and keeps
   `internal_routes_on_public_ports: true`, so every route stays where it was
   and is also served on the new port. A deploy that keeps the installed
   config (preserve-live mode) does not pick up the dist value: set
   `listen.internal_port: 8445` in the overlay.
3. Verify:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' -H @/run/user/<uid>/gw-auth http://127.0.0.1:8445/internal/routing
   ```

   Expect `200`. `http://127.0.0.1:8445/healthz` must answer `404` (the
   internal listener serves `/internal/*` only).
4. The startup log has `event=gateway_internal_listener` with the rollout
   warning.

Rollback (only before step 2): redeploy the previous release, or set
`internal_port: 0` in the overlay and restart.

### Step 2: route the gateway link to the internal listener

1. In the gateway link site (every server block the gateway uses for the
   buyer and operator URLs), add a `location /internal/` that proxies to
   `127.0.0.1:8445` with the same TLS client check, headers and timeouts as
   the existing `/internal/` traffic. Any exact `location =
   /internal/...` rules in that site (for example a temporary admission hold)
   must point at `127.0.0.1:8445` as well. If the link routes on a path
   prefix rather than bare `/internal/`, apply the same rule to that prefix;
   the private checklist records the link's layout.
2. `nginx -t`, then reload.
3. Verify: gateway admissions and closes succeed (buyer requests complete), a
   seller earnings summary and an account payout summary load through the
   gateway, and `coordinator_gateway_internal_requests_total{listener="internal"}`
   grows while the `buyer` and `provider` series stop growing for the TEE
   gateways' traffic.

Rollback (only before step 6): restore the previous site file, `nginx -t`,
reload.

### Step 3: coordinator accepts the payout token (rollout mode)

1. Mint the token: `openssl rand -hex 32`. Store it in the operator secret
   store, never in a repo.
2. Coordinator env file: `GATEWAY_PAYOUT_TOKEN=<value>`. Overlay:

   ```yaml
   auth:
     gateway_payout_token: env:GATEWAY_PAYOUT_TOKEN
     gateway_payout_rollout: true
   ```

3. Run `coordinator/dist/check-deploy-config.sh` (it warns about the rollout
   flag), then restart the coordinator.
4. Verify: the payout routes still work through the gateway (it still sends
   the general token, and
   `coordinator_gateway_payout_routes_requests_total{credential="general_token"}`
   grows), and a call
   with the payout token answers:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' -X POST -H @/run/user/<uid>/payout-auth -d '{"seller_account_id":"probe"}' http://127.0.0.1:8445/internal/seller-ledger/summary
   ```

   Before step 1 use `127.0.0.1:8444` instead of `127.0.0.1:8445`.

   Expect `200`.

Rollback (only before step 4, or after undoing it): remove both overlay keys
and restart.

### Step 4: gateways send the payout token

1. Every gateway that reaches this coordinator must run a release that
   contains this change first (older gateways ignore the value and keep
   sending the general token). List them: prod, standby (which can become
   primary by itself), staging if it shares this coordinator, and any
   co-located gateway.
2. TEE gateways: set `COORDINATOR_PAYOUT_TOKEN=<same value>` in the encrypted
   env file of each. Run `python3 deploy/tee/check_env_file.py <compose>
   <env-file>` and roll each gateway by the normal roll procedure (standby
   first). Co-located gateway: add `payout_token: env:COORDINATOR_PAYOUT_TOKEN`
   to its config and the value to its env file, then restart it; the deploy
   gate proves the pairing from both env files.
3. With the seller marketplace on, the gateway checks the seller ledger at
   startup: a token the coordinator does not accept stops the start, so a bad
   pairing shows up at the roll, not later.
4. Verify through each gateway: seller earnings summary, seller payouts list,
   account payout summary.

Rollback (only before step 5, or after undoing it): blank
`COORDINATOR_PAYOUT_TOKEN` (keep the name) and roll again; the coordinator
still accepts the general token.

### Step 5: coordinator requires the payout token

1. Gate, all three:
   - `coordinator_gateway_payout_routes_requests_total{credential="general_token"}`
     has not grown for at least one hour of normal traffic, for both
     `route` labels;
   - `coordinator_gateway_payout_routes_requests_total{credential="payout_token"}`
     has grown in the same hour (so the quiet general-token series means
     migrated, not idle);
   - every gateway from step 4, the standby included, answered a seller
     earnings summary through itself, or its startup log shows the seller
     ledger check passing after the roll with the payout token. A running
     standby does not re-run that check, so probe it directly.
2. Remove `gateway_payout_rollout` from the overlay (or
   set it `false`). Run `check-deploy-config.sh`; restart the coordinator.
3. Verify: the general token is refused on the payout routes and still
   accepted elsewhere:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' -X POST -H @/run/user/<uid>/gw-auth -d '{"seller_account_id":"probe"}' http://127.0.0.1:8445/internal/seller-ledger/summary
   ```

   Before step 1 use `127.0.0.1:8444` instead of `127.0.0.1:8445`.

   Expect `401`. Seller and account payout pages still work through every
   gateway.

Rollback: set the flag back to `true` and restart.

### Step 6: drop the internal routes from the public ports

1. Gate: `coordinator_gateway_internal_requests_total` for `buyer` and
   `provider` has not grown for at least one hour of normal traffic, and no
   gateway calls the coordinator ports directly (see "Co-located gateways").
2. Overlay: `listen.internal_routes_on_public_ports: false`. Run
   `check-deploy-config.sh` (it refuses this while the gateway config points
   at a coordinator port on a loopback address or `localhost`); restart.
   The check cannot tell that a host name, LAN address or `env:` value
   points at this machine: for such a gateway, the metric gate in item 1 is
   the only signal.
3. Verify: `http://127.0.0.1:8444/internal/routing` and
   `http://127.0.0.1:8443/internal/prepaid/balance` answer `404` with any
   token; `http://127.0.0.1:8445/internal/routing` answers `200` with the
   general token; gateway traffic is normal. The MDM webhooks still answer on
   the provider port.

Rollback: set it back to `true` and restart.

## 4. Secrets

| Name | Where | Value |
|---|---|---|
| `GATEWAY_PAYOUT_TOKEN` | coordinator env file | `openssl rand -hex 32` |
| `COORDINATOR_PAYOUT_TOKEN` | gateway encrypted env (TEE) or env file | the same value |

## 5. Rotation

The rollout flag accepts the general gateway token, not an older payout
token, so there is no window where two payout tokens are valid. Either
repeat steps 3 to 5 with the new value (the payout routes accept the general
token between steps 3 and 5), or change both sides back to back and accept a
short refusal on the payout routes while the gateways roll.

## 6. Seller recorded on the routed hold

### What changes

Before this change the general gateway token chose who was paid for a
seller-served routed request: `close` named the offer, the seller account and
the payout address in its body. A holder of that token alone could close holds
against buyers' balances and credit a seller account of their choice, which
could then withdraw through the normal seller flow.

Now the seller is recorded on the hold before the close, by a call that takes
the payout credential, and the close can only pay that seller:

| Piece | Where | Behaviour |
|---|---|---|
| `POST /internal/seller-ledger/hold-seller` `{hold_id, supplier_offer_id, seller_account_id, seller_payout_address?}` | coordinator | A seller-ledger route, so it takes `auth.gateway_payout_token` (and the general token only while `auth.gateway_payout_rollout` is on, or while no payout token is set). Records the seller once on an active, uncharged hold. The same seller again returns the record; a different offer, seller or address is `409 routed_hold_seller_mismatch`; a closed or charged hold is `409 routed_hold_conflict`; an unknown hold `404 routed_hold_not_found`. The address is read as the close reads it (EIP-55, an invalid or zero address is recorded as none). |
| `close` | coordinator | A close that names a seller (offer or seller account) on a hold with a record must name the recorded offer, seller and address, otherwise `409 routed_hold_seller_mismatch` and nothing is written: the hold stays open for the real close or the reaper. A close that names no seller is always accepted (the seller is not paid). A replayed close of a charged hold returns the stored charge as before. |
| `routed_billing.require_seller_binding` | coordinator | Default `false`. `false`: a close that names a seller on a hold **without** a record is accepted as before (legacy path: holds admitted before this change, gateways that do not record yet). `true`: such a close is refused with `409 routed_hold_seller_mismatch`. Read at startup. |
| Gateway | gateway | As soon as a seller offer has served the request, starts recording the seller on the hold with the payout credential, in the background: a streamed response does not wait for it (a non-streamed response is written after its close, so it can), and a buyer who leaves does not cancel it. 6 s per try (longer than the coordinator's 5 s database lock wait), one retry on a transport error, a `5xx` or any other answer that is neither `200` nor a `4xx`. Every close of the hold waits for the record (at most 13.25 s), also one that names no seller. On `200` the close names that seller. On `404 not_found` (a coordinator without the route) the close names the seller as before. On any other `4xx` (definite refusal, nothing recorded: another seller recorded, closed or unknown hold, invalid request, refused payout credential) the buyer is still served and charged, the close names no seller, the seller is not paid for that request and it does not count against the offer's daily cap. When the outcome is unknown (transport error, timeout or `5xx` after the retry, or the record still running when the close's wait ends) the close names the seller and the coordinator decides: recorded seller, paid; no record, paid only while `require_seller_binding` is `false`. A close answered `409 routed_hold_seller_mismatch` is sent once more without the seller, so the buyer's usage settles. |

Every refusal is logged at `WARN` with `event=routed_seller_mismatch`, the
route, the hold, the reason (`offer`, `seller`, `payout_address`, `unbound`)
and both the recorded and the requested offer, seller and address. A legacy
close is logged at `INFO` with `event=routed_seller_legacy_close`.

Metrics:

- coordinator `coordinator_routed_hold_seller_total{outcome}`: `recorded`
  (hold-seller writes), `matched` (closes that named the recorded seller),
  `legacy_unbound` (closes that named a seller on a hold without a record),
  `mismatch` (refusals, on either route).
- gateway `gateway_seller_hold_recorded_total`,
  `gateway_seller_hold_legacy_total` (coordinator without the route),
  `gateway_seller_hold_record_failed_total` (refused with a `4xx`; closed
  without seller attribution) and `gateway_seller_hold_record_unknown_total`
  (no definite outcome after the retry; the close names the seller and the
  coordinator decides). Ids in these log lines are cut at 256 bytes.

### Why not at admit

The gateway admits a hold before it picks a seller offer (offer eligibility
depends on the admit answer, and up to two offers are tried before Malibu's
own pool), and the offers live in the gateway's order book, not on the
coordinator. So the seller cannot be part of the admit, and a seller taken
from the admit body would be as much the general token's choice as one taken
from the close. What protects the payout is the credential: the seller is
recorded with the payout credential, and the close, which keeps the general
token, can only repeat that choice or pay nobody.

What it does not cover: a holder of the payout credential (the gateway
itself) can still record any seller; a holder of the general token can still
close any hold early without a seller (the seller of that request is not
paid; the buyer pays what the close reports, as before); and while
`require_seller_binding` is `false` the legacy path stays open.

### Migration

One new table, `routed_hold_sellers` (hold id, offer, seller, address, time),
append-only by trigger, created with `CREATE TABLE IF NOT EXISTS` at start-up.
That is a schema write only: it takes the same few milliseconds on the 9 GB
production database as on an empty one, and does not read or rewrite
`routed_holds` or any other table. There is no backfill: holds admitted before
the change have no row, which is the legacy case, and they close as before
while `require_seller_binding` is `false`. Holds are short-lived (the reaper
closes stale ones), so after the gateway step every open hold is recorded.

Rolling back to an older coordinator leaves the table in place, unused; the
older release ignores it.

### Deploy order

Each step is safe to stop after; the live gateway keeps working at every step
with no coordinated deploy.

1. **Coordinator** with this change, `require_seller_binding` unset
   (`false`). Nothing changes for the gateway: closes that name a seller are
   legacy closes (`coordinator_routed_hold_seller_total{outcome="legacy_unbound"}`
   grows).
2. **Gateways** with this change (prod, standby, staging if it shares the
   coordinator). Each seller-served request now records the seller first;
   `recorded` and `matched` grow and `legacy_unbound` stops growing. A gateway
   rolled before step 1 still works: it gets `404 not_found` and names the
   seller at close (`gateway_seller_hold_legacy_total` grows).
3. **Require the record.** Gate: `legacy_unbound` has not grown for at least
   one hour of seller traffic while `matched` grew, and
   `gateway_seller_hold_record_failed_total` and
   `gateway_seller_hold_record_unknown_total` are flat (with the flag on, a
   seller whose record failed is not paid). Set
   `routed_billing.require_seller_binding: true` in the overlay and restart
   the coordinator. Verify `mismatch` stays flat (with the flag on, a seller
   record with no definite outcome that was not written adds one `mismatch`
   at close; the close is then resent without the seller, so it tracks
   `gateway_seller_hold_record_unknown_total`) and seller earnings still
   accrue.

The protection is complete only with step 5 of section 3 done as well (the
coordinator refuses the general token on seller-ledger routes, so also on
`hold-seller`). Before that, the general token can record a seller too.

Rollback, in reverse: step 3, set the flag `false` and restart; step 2, roll
the gateway back (closes become legacy closes again); step 1, redeploy the
previous coordinator only after step 3 is undone. If step 3 is on while an
old gateway serves sellers, its seller closes are refused: the hold stays
open, the reaper closes it at the bound, and the seller is not paid; undo
step 3 first.

### Not tested

- The gateway-to-coordinator call through the real gateway link (nginx,
  mTLS): tested only with in-process test servers.
- Latency of the extra call on the live path (one loopback or link round trip
  per seller-served request, before the first byte reaches the buyer).
- Reaper behaviour for a hold left open by a refused close is unchanged code,
  not exercised with a recorded seller.
