# Billing

Context Drop's billing service. Orgs pay for the sandbox time their agents use on Context Drop's E2B account, by the second, billed monthly in arrears through Stripe: an owner adds a card through Stripe Checkout and manages it in Stripe's customer portal. Context Drop's server sends the time each sandbox used, and reads how much time each org may use.

## How usage is billed

- **Price:** one Stripe price on a meter (`sandbox_seconds`), in graduated steps, for example the first 10 hours a month free and then $0.25 an hour. Billing periods are calendar months (UTC).
- **Limit:** each org has a monthly spending limit, $50 by default, which an owner may set up to $500. Its entitlement gives the seconds that limit buys, free hours included, for Context Drop to hold sandboxes against.
- **Usage:** Context Drop sends each settled hold's seconds to `POST /v1/usage` under the hold's ID. The service sends them to Stripe's meter every minute, under that ID as the meter event's identifier and the idempotency key, so each is counted once.
- **Failed payments:** an org keeps its sandboxes for 7 days while Stripe retries, then loses them.
- **Deleted orgs:** when Context Drop says an org was deleted (`POST /v1/orgs/deleted`), its usage is sent and its subscription ended at once, with a last invoice. In case that message never comes, the hourly reconcile does the same for an org Context Drop has said is gone on two looks an hour apart.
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
| `POST /v1/orgs/deleted` | Context Drop's own services | Takes `{org, created}` once an org is deleted: ends its subscription with a last invoice. |
| `POST /v1/usage` | Context Drop's own services | Takes `{org, created, id, seconds, at}`: sandbox time an org used, once per `id`. |

## What it needs from Context Drop (`internal/identity`)

- **`Assertions`**: an owner assertion, `{user, org, nonce, expires}`. The console signs it for this service alone, and it is good for at most 5 minutes. The browser hands it over in the body of a POST, never in a URL, and this service takes each nonce only once.
- **`Orgs`**: whether an org is still there. An org is named by its ID and when it was made (`identity.Org`), because Context Drop's org IDs are names that are free again after a deletion.
- **`Callers`**: which first-party service is reading entitlements or sending usage.

Until these are provided, `identity.Unwired` refuses every owner request and every entitlement read, and no checkout is started.

## Configuration

`BILLING_DATABASE_URL`, `BILLING_CONSOLE_URL`, `BILLING_STRIPE_SECRET_KEY`, `BILLING_STRIPE_WEBHOOK_SECRET`, `BILLING_STRIPE_PRICES` (`plan=price_…,…`) and `BILLING_STRIPE_METER_EVENT` are all required. `BILLING_ADDR` and `BILLING_STRIPE_AUTOMATIC_TAX` are optional. Run `billing-server help` for details.

## Tests

`go test -race ./...` runs against a fake Stripe (`internal/billing/stripetest`) and fake identity. Set `BILLING_TEST_POSTGRES` to also run the billing tests on Postgres.
