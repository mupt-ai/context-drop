# Auth

One host namespace is one organization. Serve the host as the HTTP handler.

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

Allow auth's provider HTTP and service actions, storage.query and people.create,
people.get, people.update including nested storage.query. Keep storage private.
Use a fixed HTTPS origin (HTTP loopback for development). The first verified
login becomes owner. Restrict initial access or set Config.OwnerEmail before
exposing the server. After bootstrap, verified logins matching
both the imported address and current directory email can claim their imported
profile even with signup closed. Set Config.AllowSignup to admit new members.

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
