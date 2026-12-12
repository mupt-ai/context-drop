# Billing

Context Drop's billing service. An org's owners pay through Stripe Checkout and manage their subscription in Stripe's customer portal. Context Drop's own services read whether an org has paid.

It is a Go module of its own. Nothing in `cli/` imports it, and it imports nothing from `cli/`. It has its own database, secrets and deployment. Self-hosted Context Drop never runs it.

## What it serves

| Route | Who | What |
|---|---|---|
| `POST /v1/owner/checkout` | an org's owner, with an owner assertion | Starts or resumes the org's one checkout. A form post gets a 303 redirect to Stripe; JSON gets `{url}`. |
| `POST /v1/owner/portal` | an org's owner, with an owner assertion | Opens Stripe's customer portal. |
| `POST /v1/owner/status` | an org's owner, with an owner assertion | Returns the org's billing as this service's records have it. Only the console's origin may read it from a page. |
| `POST /v1/billing/stripe` | Stripe | The webhook. It must be signed within 5 minutes. Each event is read once, and its subscription is then read from Stripe. |
| `GET /v1/entitlements/{org}?created=` | Context Drop's own services | Returns `{active, plan, until}`. |

## What it needs from Context Drop (`internal/identity`)

- **`Assertions`**: an owner assertion, `{user, org, nonce, expires}`. The console signs it for this service alone, and it is good for at most 5 minutes. The browser hands it over in the body of a POST, never in a URL, and this service takes each nonce only once.
- **`Orgs`**: whether an org is still there. An org is named by its ID and when it was made (`identity.Org`), because Context Drop's org IDs are names that are free again after a deletion.
- **`Callers`**: which first-party service is reading entitlements.

Until these are provided, `identity.Unwired` refuses every owner request and every entitlement read, and no checkout is started.

## Configuration

`BILLING_DATABASE_URL`, `BILLING_CONSOLE_URL`, `BILLING_STRIPE_SECRET_KEY`, `BILLING_STRIPE_WEBHOOK_SECRET` and `BILLING_STRIPE_PRICES` (`plan=price_…,…`) are all required. `BILLING_ADDR` is optional. Run `billing-server help` for details.

## Tests

`go test -race ./...` runs against a fake Stripe (`internal/billing/stripetest`) and fake identity. Set `BILLING_TEST_POSTGRES` to also run the billing tests on Postgres.
