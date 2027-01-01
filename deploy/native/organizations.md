# Native organization creation

Optional. Set ORG_DOMAIN to a dedicated lowercase DNS suffix and ORG_PROVISIONER to an absolute operator executable on **one controller**. Without both, leave both unset. By default only the controller owner can create organizations. For self-service, use a dedicated directory as described below. The verified account address (not editable profile data) is bound at reservation. Neither a client nor the provisioner gets an OAuth token. Do not enable creation on child servers.

The program receives a single JSON object on stdin with id, slug, url, owner_id and owner_email. It has a clean environment and a three-minute deadline. It must protect these fields, make retries idempotent on id, reject existing tenants, and exit zero only after the new server is ready. Do not fork detached provisioning jobs that can race a later attempt. Treat a timeout as an unknown outcome, not permission to create a second database.

## Self-service signup

Start a separate controller with its own fresh database, login providers, OWNER_EMAIL and no workspace bundles. Set ORG_DIRECTORY_ONLY=true, ALLOW_SIGNUP=true, ORG_DOMAIN and ORG_PROVISIONER (see the [dynamic adapter](dynamic/README.md) for arbitrary slugs). Sign in as OWNER_EMAIL first to initialize it. Keep this database dedicated to the directory; never serve it as a shared workspace. Do not open signup on an existing workspace.

Every verified signup can now provision servers. Set capacity and signup limits before public exposure. At /console/ each person sees only the organizations they created. Choose **Create Org**, refresh status and open the ready console. Sign in there with the same verified address and invite teammates there. Invited members use that console's URL directly. No existing workspace or credentials are transferred.

## Preallocated slot adapter (Linux)

This adapter activates **prepared slots**, not unlimited arbitrary names. Set ORG_PROVISIONER to the absolute path of provision.py, installed root-owned with mode 0755. For each approved slug:

1. Reserve a fresh database and a unique IAM principal restricted to that database. Configure an isolated tenant service account, its private socket, dedicated loopback port, exact HTTPS route, and individual OAuth client with the corresponding callback. Use wildcard DNS and TLS, reject unknown hosts. Never reuse a live database or expose a generic redirect callback.
2. Under /var/lib/cdrop-slots/SLUG use a root-owned directory and root-owned origin file containing https://SLUG.DOMAIN. Create a requests directory owned by the controller and grouped to the tenant (mode 2750) and a status directory owned by the tenant and grouped to the controller (mode 2750). Do not use a shared group across slots. Binding files contain owner data; never log or serve these paths.
3. Configure a systemd path unit with PathExists pointing at requests/binding.json. Its associated service runs as the tenant, with a private environment file supplying SERVER_URL, LISTEN_ADDR=127.0.0.1:PORT, DATABASE_URL and OAuth credentials. ExecStart runs start-slot.py activate SLUG. ExecStartPost runs start-slot.py ready SLUG. Use absolute paths and TimeoutStartSec=100. The operator must ensure only that tenant can use the port. A new request cannot replace a pinned binding. Keep failed slots quarantined and reconcile the server and queue before retrying.
4. Verify the route, closed signup, first verified owner, denial of strangers, session isolation and permission boundaries before customer use. The ready marker verifies local service startup, not external DNS, provider consent or OAuth completion. The controller does not configure external DNS, provider apps or database credentials. For dynamic infrastructure use a separate trusted adapter implementing the same contract.
