# Chiefs' worker

Runs [chiefs of staff](../docs/chief-of-staff.mdx) on pi-durable. The Context Drop server calls it for each message a chief gets, and it calls the server back for the chief's conversation log and for its tools (the server checks and runs those). The tools on a chief's own computer, an E2B sandbox, it runs itself, with the E2B key the server sends for the message. It keeps nothing a chief needs: its files are a copy of the log the server keeps in its database, so any number of instances can run and any can take any chief's next message.

```
POST /v1/turn    run one message to its end
POST /v1/read    a chief's transcript
POST /v1/check   try a model with one prompt
POST /v1/forget  drop what this instance holds of a removed chief
POST /v1/computer/kill  throw a chief's computer away
GET  /health
```

Every call but `/health` carries `X-Chief-Token`, which must equal `CHIEF_WORKER_TOKEN`; the worker refuses to start without one.

```sh
npm ci
CHIEF_WORKER_TOKEN=secret node src/server.mjs     # listens on $PORT, default 8080
npm test                                          # E2B_API_KEY=… runs the test against a real sandbox too
```

| Variable | Default | |
| --- | --- | --- |
| `CHIEF_WORKER_TOKEN` | required | the secret calls carry |
| `PORT` | `8080` | |
| `CHIEF_WORKER_DIR` | `/tmp/chief-worker` | where an instance keeps its copy of logs |

Files: `src/server.mjs` (the API), `src/session.mjs` (a message and a read), `src/store.mjs` (pi-durable's storage over the server's log), `src/computer.mjs` (a chief's E2B sandbox), `src/models.mjs`, `src/schema.mjs`. Needs Node 24 (`node:sqlite`).
