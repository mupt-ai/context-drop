# Machine login

Run `cdrop login SERVER`, sign in and type the displayed device code at
the approval page. Use `--no-browser` in a terminal without a browser.
Each approved machine gets its own ID. Names are display labels.

- `cdrop servers --json` lists saved profiles without their tokens.
- `cdrop use SERVER` selects a profile.
- `cdrop mods` discovers the selected server's methods.
- `cdrop logout [SERVER]` removes local credentials. Use the browser session
  to revoke a machine on the server as well.
- `cdrop daemon [SERVER]` runs in the foreground for diagnosis.

The Unix client uses a private directory (override with CDROP_HOME) and
a Unix socket per login. The daemon registers the device, sends heartbeats
and reconnects automatically. Interrupted requests are never replayed.
CDROP_RELAY_URL and CDROP_RELAY_TOKEN select a direct client instead.
