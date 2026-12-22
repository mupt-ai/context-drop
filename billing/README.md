# Billing

Context Drop's billing service. An org that wants its agents' computers on Context Drop's E2B account subscribes to the Team plan: a flat monthly fee, which includes some sandbox time, and the time past that by the second, billed monthly in arrears through Stripe. An org that doesn't subscribe brings its own E2B key instead. The owner subscribes through Stripe Checkout and manages the subscription in Stripe's customer portal: an owner adds a card through Stripe Checkout and manages it in Stripe's customer portal. Context Drop's server sends the time each sandbox used, and reads how much time each org may use.

## How usage is billed

- **Price:** a plan is a flat monthly price, $20 for Team, plus one price on a meter (`sandbox_seconds`) in graduated steps: the first 100 hours a month are included, then $0.20 an hour. A subscription counts only if it pays both prices, each once. Billing periods are calendar months (UTC).
- **Limit:** each org has a monthly spending limit on its whole bill, $50 by default, which an owner may set up to $500. The fee comes out of the limit first, and the rest pays for time past the included hours: by default $30, which buys 150 hours, for 250 in all. The entitlement gives those seconds for Context Drop to hold sandboxes against. The included hours are the org's even if the limit is under the fee.
- **Usage:** Context Drop sends each settled hold's seconds to `POST /v1/usage` under the hold's ID. The service sends them to Stripe's meter every minute, under that ID as the meter event's identifier and the idempotency key, so each is counted once.
- **Failed payments:** an org keeps its sandboxes for 7 days while Stripe retries, then loses them.
- **Deleted orgs:** when Context Drop says an org was deleted (`POST /v1/orgs/deleted`), its usage is sent, and its subscription is ended with a last invoice as soon as Stripe's meter has counted that usage, usually within a couple of minutes. An invoice made before then would miss it, so the service checks the meter's event summaries every minute until they match what it sent. If that message never comes, the hourly reconcile does the same for an org that Context Drop has said is gone on two checks an hour apart.
- **Tax:** with `BILLING_STRIPE_AUTOMATIC_TAX=true`, checkout asks for a billing address and Stripe Tax charges tax on every invoice.

It is a Go module of its own. Nothing in `cli/` imports it, and it imports nothing from `cli/`. It has its own database, secrets and deployment. Self-hosted Context Drop never runs it.

## What it serves

| Route | Who | What |
|---|---|---|
| `POST /v1/owner/checkout` | an org's owner, with an owner assertion | Starts or resumes the org's one checkout. A form post gets a 303 redirect to Stripe; JSON gets `{url}`. |
| `POST /v1/owner/portal` | an org's owner, with an owner assertion | Opens Stripe's customer portal. |
| `POST /v1/owner/limit` | an org's owner, with an owner assertion | Sets the org's monthly spending limit (`limit_cents`), and returns its billing. |
| `POST /v1/owner/status` | an org's owner, with an owner assertion | Returns the org's billing as this service's records have it. Only the console's origin may read it from a page. |
| `POST /v1/billing/stripe` | Stripe | The webhook. It must be signed within 5 minutes. Each event is read once, and its subscription is then read from Stripe. |
| `GET /v1/entitlements/{org}?created=` | Context Drop's own services | Returns `{active, plan, from, until, sandbox_seconds}`. |
| `POST /v1/orgs/deleted` | Context Drop's own services | Takes `{org, created}` once an org is deleted, and sets its subscription to end with a last invoice once Stripe has counted its usage. |
| `POST /v1/usage` | Context Drop's own services | Takes `{org, created, id, seconds, at}`: sandbox time an org used, once per `id`. |

## What it needs from Context Drop (`internal/identity`)

- **`Assertions`**: an owner assertion, `{user, org, nonce, expires}`. The console signs it for this service alone, and it is good for at most 5 minutes. The browser hands it over in the body of a POST, never in a URL, and this service takes each nonce only once.
- **`Orgs`**: whether an org is still there. An org is named by its ID and when it was made (`identity.Org`), because Context Drop's org IDs are names that are free again after a deletion.
- **`Callers`**: which first-party service is reading entitlements or sending usage.

`identity.ContextDrop` provides all three. Context Drop's server and this service share a secret (`BILLING_SERVICE_TOKEN` here, `CONTEXT_DROP_BILLING_TOKEN` there). Context Drop sends it on every call, and this service sends it when it asks `GET <BILLING_CONTEXT_DROP_URL>/v1/billing/orgs/{org}?created=`. Owner assertions are signed with a key drawn from that secret (HMAC-SHA256 of `context-drop billing owner assertion v1`), so the secret itself never signs: `v1.` + base64url JSON `{aud: "billing", user, org, created, nonce, exp}` + `.` + base64url HMAC-SHA256 of everything before the last dot.

## Configuration

`BILLING_DATABASE_URL`, `BILLING_CONSOLE_URL`, `BILLING_STRIPE_SECRET_KEY`, `BILLING_STRIPE_WEBHOOK_SECRET`, `BILLING_STRIPE_PRICES` (`plan=usage_price+fee_price,…`, for example `team=price_…+price_…`) and `BILLING_STRIPE_METER_EVENT` are all required. `BILLING_ADDR`, `BILLING_STRIPE_AUTOMATIC_TAX`, and the pair `BILLING_CONTEXT_DROP_URL` and `BILLING_SERVICE_TOKEN` are optional. Run `billing-server help` for details.

## Tests

`go test -race ./...` runs against a fake Stripe (`internal/billing/stripetest`) and fake identity. Set `BILLING_TEST_POSTGRES` to also run the billing tests on Postgres.

## Prepaid hires (off by default)

An owner can opt a **new** agent into the org wallet. Only Me is the default;
sharing requires a separate confirmation. Anyone allowed to message it can use
the remaining wallet. There is no auto-refill or per-agent allowance. The owner
who approved it must still own the org at dispatch. Other agents keep using
Team, BYOK or Link as before. A prepaid hire needs none of them. The normal
billing-server settings above are still required to run the existing service.

### Operator prerequisites

1. Use a **separate Context Drop Stripe account**, not Dari or Mupt. Set
   `BILLING_INFERENCE_STRIPE_ACCOUNT=acct_…`, `BILLING_INFERENCE_STRIPE_KEY`
   (`sk_test_…` or `sk_live_…`) and `BILLING_INFERENCE_WEBHOOK_SECRET` for a
   dedicated account webhook at `POST /v1/inference/stripe`. Subscribe to
   `checkout.session.completed`, `checkout.session.async_payment_succeeded`,
   `charge.refunded` and `charge.dispute.created`. Use distinct databases for
   test and live. Startup verifies the account and pins account + mode to the
   ledger. No shared products, prices, customers, meters or subscriptions.
   Only signed events verified again with that account's API key for a locally
   recorded, paid $10 USD card Checkout grant credits. Redirects grant nothing.
2. Require prepaid mode from `mupt-ai/dari-mono#1557` on
   `https://routing.dari.dev/v1/chat/completions` (operation UUID and cost
   ceiling headers), with capabilities and receipts at `/v1/prepaid`. Verify
   the dedicated key rejects ordinary inference without both prepaid headers.
   Set `BILLING_INFERENCE_GATEWAY_KEY`
   only on billing, using a dedicated allowlisted platform org. Rotate only
   within that same org: another org cannot see or fence existing requests.
   No Dari end-user billing. The pinned capability fixture is
   `internal/billing/testdata/prepaid.json`. Verify the published GPT-6 Luna
   tariff matches the console before enabling. Text and function tools only.
3. Use the updated hires-worker with managed `CONTEXT_DROP_E2B_KEY` and the
   existing worker service credentials on Context Drop. Configure HTTPS billing
   and the identity token pair above. Provide the same new random secret (at
   least 32 bytes) as `BILLING_INFERENCE_SIGNING_KEY` on billing and
   `CONTEXT_DROP_INFERENCE_SIGNING_KEY` on Context Drop. Do not expose keys in
   the browser, sandbox or CLI. Workers get a short-lived scoped grant.
4. Set `BILLING_PREPAID_COMPUTER_CENTS_PER_HOUR=20` and explicitly opt in with
   `BILLING_INFERENCE_ENABLED=true` only after verifying all prerequisites.
   Checkout needs the worker check, signing probe and matching gateway limits.
   Confirm using isolated test infrastructure first. To stop new purchases and
   dispatches, remove the Context Drop signing key first; keep billing, the
   gateway, reconciliation and the Stripe webhook running for outstanding work.

### Accounting and recovery

Amounts are integer micro-USD per org ID **and creation timestamp**. A message
requires $0.398906 available ($0.40 rounded up). Computer time reserves $0.133334
for up to 40 minutes: opens permitted for 20 minutes, sandbox auto-pause set
on creation and a 20-minute timeout on create/resume even if the worker dies.
A confirmed running interval costs $0.20/hour by the second, rounded up once.
No tool use costs zero. No Team meter event is emitted. Each inference call
reserves $0.265572 before dispatch and settles at the gateway receipt cost;
unused funds return to the wallet. The worker gets a buffered stream only
after settlement. Tool loops can need multiple reservations.

Monitor `inference_calls` where `cost IS NULL` (oldest `opened` first, Unix
seconds). The billing loop reads receipts, never resubmits inference. A missing
operation after ten minutes needs an atomic upstream cancel fence. Only a
terminal receipt releases funds; unknown, over-limit or malformed responses
remain held. Investigate persistent holds against the same gateway org and
operation UUID, restoring connectivity rather than manually replaying charges.
A rejected or waived receipt costs zero. A lost worker response stops the
prepaid turn instead of funding an automatic retry. Check the conversation
before manually sending a new message. On server failover, a queued turn can
resume from the log with a separate computer reservation if funds permit.
The original reservation still protects any outstanding work, and identical
inference requests retain their operation ID. Missing computer reports are waived
after two hours at platform expense, never converted into a maximum charge.
Refunds reverse cumulative amounts, disputes quarantine the whole pack for
manual review (no automatic reinstatement), and debt blocks further spend.
Check Stripe deliveries against `inference_checkouts` and `inference_payments`;
redelivery is safe. Never credit from usage telemetry or a browser redirect.

For 30 minutes, billing keeps an AES-GCM-encrypted copy of the winning
completion in `inference_replies`. Only the identical operation with a valid
grant and open computer hold can replay it. This covers disconnects between
billing and the worker; a receipt alone cannot reconstruct a completion lost
upstream. Expired copies are swept every minute. Drain active turns before
rotating the signing secret, which also protects the short-lived replies.
Prepaid hires accept console messages only. The creator chooses Only Me or
explicitly allows the organization to spend. That audience is fixed at creation;
prepaid hires cannot use app keys, sender plans or saved credentials.
