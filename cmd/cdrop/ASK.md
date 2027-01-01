# Isolated `cdrop ask`

```sh
cdrop ask agent:ID 'Which checks failed?' --send-context
```

This generates an answer **from an output snapshot**, not from the full transcript or the live agent. It never posts to a mailbox, resumes a session, executes tools or writes back an answer. `messages.ask` is a separate live mailbox operation.

Configure all three variables in a trusted CLI environment:

- `CDROP_ASK_URL`: full HTTPS Chat Completions URL, including the path (for example `https://provider.example/v1/chat/completions`). No user information, query, fragment or redirects.
- `CDROP_ASK_MODEL`: provider model ID.
- `CDROP_ASK_API_KEY`: dedicated bearer key. No relay or harness credential fallback.

`--send-context` is required on each invocation, before even looking up the target. Use `--` after the options to treat the remaining words as literal arguments. As with `read`, use an exact agent ID to avoid name or prefix lookup. The selected relay authorizes `agents.read`; a failed read, mismatched ID or blank context stops generation.

Only consent if the provider is approved to receive the question and the latest 16 KiB of output. Output may contain secrets and is **not redacted**. You can inspect it with `cdrop read` first, but it may change between reads. The provider gets a single request with `store: false`, no conversation history, and no separate agent metadata. Verify provider retention policies independently. Treat the generated text as untrusted. The request times out after 60 seconds and responses over 1 MiB are rejected.

`--json` returns `answer`, `source: "output_snapshot"` and `truncated`. The flag only indicates whether this command shortened the snapshot to a UTF-8-safe tail. Even when false, earlier output may already be missing.
