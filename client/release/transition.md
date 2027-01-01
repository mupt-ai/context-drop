# Try the native CLI on an existing machine

This is a side-by-side install, not a profile conversion. Keep your old binary,
`~/.context-drop`, `~/.cdrop`, any custom profile directories and existing
sessions intact. Don't run the public installer, `make install`, or a legacy
logout. Never copy tokens, sockets or profile files between clients.

## Choose and verify the package

A maintainer can manually run **Native CLI package check** on a reviewed
revision. It builds just `./cmd/cdrop`, tests installation and offline commands
on Linux and macOS (amd64 and arm64), and retains workflow artifacts for seven
days. It doesn't tag, publish, sign, deploy or switch any installer. Run
`python3 -I client/release/install_test.py` for synthetic offline installer tests.

1. Check the repository, successful run and full commit SHA. Download
   `cdrop-native-cli-SHA-OS-ARCH` for your machine (`uname -s` and `uname -m`;
   Darwin means macOS, x86_64 means amd64, aarch64 means arm64). Unzip the
   Actions download into a fresh directory. Leave the inner tarball intact.
2. Get the **tarball** SHA-256 from that target's trusted job summary, not
   the outer ZIP digest. The bundled `.sha256` alone cannot authenticate a
   download. If you can't establish the source, stop.
3. From a trusted checkout of the same revision, as your normal user, substitute
   the actual file and digest below. The offline Python 3 installer accepts only
   one top-level executable `cdrop`, creates a private `~/.cdrop-native`, and
   refuses any existing destination, including symlinks. On failure stop and
   inspect; don't delete existing state to force a retry.

```sh
python3 -I client/release/install.py /path/to/archive.tar.gz SHA256
"$HOME/.cdrop-native/bin/cdrop" version
```

Expect `cdrop native-SHA` with the exact full commit. Stop on mismatch or an
OS security warning; these are candidate builds, not notarized releases.

## Enroll separately

Use a fresh terminal outside any agent. Keep these settings scoped to that
terminal; use the absolute binary path, not a shell alias or an inherited
`cdrop`. Set the same private state path for **every** native invocation.

```sh
unset CDROP_RELAY_URL CDROP_RELAY_TOKEN CDROP_AGENT_ID CDROP_ALLOW_START
export CDROP_HOME="$HOME/.cdrop-native/state"
cli="$HOME/.cdrop-native/bin/cdrop"
"$cli" servers --json
```

Expect no saved servers on first use. Stop on unexpected entries. For an
offline check only, `"$cli" setup --local --yes --no-agents` does not enroll.
For enrollment, confirm the native HTTPS origin with your administrator,
replace the example below, and approve a **new machine** in the correct account.
Verify the displayed origin and code privately. Don't share the code or log it.

```sh
"$cli" setup --join --server https://native.example.org --yes --no-agents --no-daemon --no-browser
"$cli" whoami --json
"$cli" servers --json
```

Check the active origin and new machine ID locally. These checks do not prove
connectivity. When ready, `"$cli" mods` contacts that server and may start the
native background daemon. Keep remote launch disabled and leave harnesses on
the old client until ready to switch. For a dedicated native shell, prepend
`$HOME/.cdrop-native/bin` to `PATH` **only there**, keep `CDROP_HOME` set and
verify `command -v cdrop` and `cdrop version` before launching new sessions.
See [setup and identity](../README.md) before allowing setup to change shared
harness settings. Existing sessions and permissions aren't migrated.

To switch back, close that shell and use the unchanged old client and original
environment. Closing a shell doesn't revoke enrollment or stop a daemon. To
retire the trial, first finish native work, verify the native machine ID and
origin again in the isolated shell, use `"$cli" logout https://native.example.org`
with the actual origin to remove **only** the native login, and revoke that new
machine on the native server. No legacy profile cleanup is needed.
