# Auth

One host namespace is one organization. Serve the host as the HTTP handler.

## Tenant Google login (optional)

Use the native auth mod on both sides. On the console server set SERVER_URL=https://console.contextdrop.dev and GOOGLE_BROKER_ENABLED=true with a dedicated Google web client registered for exactly https://console.contextdrop.dev/auth/google/callback. Route that host directly to the console server, including GET /auth/broker/start and POST /auth/broker/redeem; do not redirect to an infrastructure hostname. Keep the directory's Google login separate.

On each tenant set SERVER_URL=https://SLUG.cdrop.dev, GOOGLE_BROKER_URL=https://console.contextdrop.dev, OWNER_EMAIL to its verified creator and ALLOW_SIGNUP=false. Omit GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET. The directory must return exactly the ready origin at https://native-02.native.contextdrop.dev/.well-known/cdrop/tenants/SLUG. Do not reuse slugs. Require exact HTTPS host routing and exclude cookies, query strings and bodies from logs.

The two OAuth legs have separate state and PKCE. Only a one-use code and state travel back through the browser. Verified profile data is stored in the broker OAuth table until redeemed (60-second validity; expired rows cleaned on subsequent starts). Google tokens stay on the broker. Each tenant applies its own invitation, membership and owner checks before issuing a local session.

Before routing traffic, verify provider registration, TLS, readiness and login with a disposable tenant. Verify stranger denial and that tenant sessions cannot access the console. Restore prior origins, routes and OAuth settings together on rollback. Sessions are not transferred between hosts.

```go
var host *modkit.Host
relay := core.New(core.Config{
    Authenticate: func(ctx context.Context, token string) (core.Identity, error) {
        return auth.Authenticate(ctx, host, token)
    },
    Authorize: policy,
})
host = modkit.NewHost(relay, orgID)
db := storage.Postgres(dsn, orgID,
    storage.Schema{Mod:"people", Migrations:people.Migrations(), Statements:people.Statements()},
    storage.Schema{Mod:"auth", Migrations:auth.Migrations(), Statements:auth.Statements()})
err := host.Install(db, people.Mod(), auth.Mod(auth.Config{
    PublicURL: origin,
    Logins: []*auth.Login{auth.GitHubLogin(id, secret, "", ""), auth.GoogleLogin(gid, gsecret)},
}))
```

Allow auth's provider HTTP and service actions, storage.query, storage.transaction, people.create,
people.get, people.update including nested storage.query. Keep storage private.
Use a fixed HTTPS origin (HTTP loopback for development). The first verified
login becomes owner. Restrict initial access or set Config.OwnerEmail before
exposing the server. After bootstrap, verified logins matching
both the imported address and current directory email can claim their imported
profile even with signup closed. Set Config.AllowSignup to admit new members.

Keep invitation methods owner-only in the permissions policy (including
method discovery); do not allow them as default or delegated scopes. Auth
also checks the direct person against the bootstrap owner.

- `auth.invite {email}` creates or renews a seven-day invitation. Returns
  `{email, expires_at, sign_in_url}` with RFC3339 expiry. Share the console URL
  manually; it contains neither an email nor a credential. No email is sent.
- `auth.invitations {}` returns the active invitations in email order.
- `auth.cancelInvite {email}` returns whether a live invitation was removed.
  It does not revoke accounts or disable open signup or imported claims.

Server hooks use Host.Service. With ctx context.Context and host *modkit.Host:

- auth.Inspect(ctx, host, token) returns (auth.Credential, error) for active tokens.
  ID is the credential UUID, IdentityID the prefixed principal, PersonID the raw
  directory UUID, Owner the person's bootstrap role, Kind one of session,
  machine, key, agent. Only sessions authenticate as person:<uuid>.
  Never grant owner privileges to a key, machine or agent based on its creator.
- auth.Revoke(ctx, host, credentialID) returns error. Recheck on new requests.
  The server owns disconnection of already authenticated sockets.
- auth.IssueAgent(ctx, host, personID, agentID, ttl) returns (auth.Issued, error).
  Supply raw IDs and a positive time.Duration. Issued has Token and Credential.

GET /auth/{github,google}/start?next=/ and /callback use PKCE. GET /auth/session
reads the HttpOnly cd_session cookie. POST /auth/logout clears and revokes it.
POST /auth/device/start takes JSON {"machine":"laptop"} and returns code and
poll. POST /auth/device/approve takes {"code":"ABCD-EFGH"} with a session.
POST /auth/device/poll takes {"poll":"..."} and returns approved plus a one-time
credential string and machine ID on success. Cookie writes require same-origin
Origin. Relay methods auth.createKey, auth.listCredentials and auth.revoke
are personal session operations. See api for wire types.

auth.ByIdentity(ctx, host, identityID) returns (auth.Credential, error) for
active machine:<id>, agent:<id> or key:<id>. Config.OnRevoke func(identityID string)
runs after revocation including logout. Use Config.OnCredentialRevoke
func(identityID, credentialID string) to disconnect only sockets authenticated
with that credential. Allow the auth service to invoke
auth.revoke for server revocations. GET /auth/device serves the sign-in and
same-origin approval form. The start response includes verification_uri.
