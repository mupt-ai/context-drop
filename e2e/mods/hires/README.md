# Hires integration tests

Set `CONTEXT_DROP_TEST_POSTGRES` to a disposable local Postgres test URL
whose role can create databases. From the repository root run

```sh
go test -race -count=1 -v ./e2e/mods/hires
```

Without that variable the cases skip. The shared demo helper creates and
drops a fresh database per test. The in-process relay uses synthetic caller
IDs and a permissive test policy to exercise the mod's own permissions.
Never install that policy or the test-only lease expiry method in a host.

The suite covers delegation and revocation, per-hire and organization
isolation, restart persistence, FIFO processing, competing claims, expiry,
pause, resume, fire and rejected stale results. The mock runner concatenates
messages to make memory changes visible. No external worker, API keys,
sandbox or model service is required.
