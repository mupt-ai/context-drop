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
