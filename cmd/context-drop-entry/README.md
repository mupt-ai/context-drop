# Public routing

Serve the homepage at https://cdrop.dev. Both www aliases and contextdrop.dev redirect to cdrop.dev. Console links and console.contextdrop.dev lead to https://app.cdrop.dev/. Legacy request bodies, OAuth codes and query strings must not be forwarded across domains.

The marketing handler does not serve authenticated content. Route app.cdrop.dev directly to the native service with SERVER_URL=https://app.cdrop.dev and Google callback https://app.cdrop.dev/auth/google/callback. Serve / using the console's /console/ asset internally, with no browser redirect. Preserve /auth, /ws, /invoke, /discover and nested console assets. See mods/auth/README.md for broker setup. Never use app as a tenant slug.

Validate TLS and sign-in, then update the directory's google_broker setting and corresponding tenant binaries. Do not change nameservers. Roll back the native server, OAuth client and edge revision together.
