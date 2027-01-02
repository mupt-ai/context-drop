# Public entry routing

This is the marketing service, not the authenticated console. Route contextdrop.dev, cdrop.dev and their www aliases here. app.cdrop.dev redirects to the canonical console. Preserve the old service revision for rollback.

**Before sending traffic to this revision**, route console.contextdrop.dev directly to the native server with its own TLS certificate, SERVER_URL=https://console.contextdrop.dev and registered Google callback https://console.contextdrop.dev/auth/google/callback. A request bearing that host here returns 421 rather than looping or revealing an infrastructure hostname. Do not change nameservers. Leave legacy DNS records for unrelated hosts untouched.

Verify the public console serves /console/ and nested assets, rejects anonymous /discover and /invoke, and sends /auth/google/start to the exact public callback. Confirm device enrollment, Google sign-in, loading the original account, and sign-out before switching the entry service. For tenant login also verify /auth/broker/start and /auth/broker/redeem using the auth mod rollout guide. If verification fails, keep the prior entry and restore the previous host mapping, server URL and provider configuration as a unit.
