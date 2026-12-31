<h1 align="center">Context Drop</h1>

---

<p align="center">
  <strong>Every coding agent your org runs, as an API.</strong><br>
  See, watch, message, approve, start and stop Claude Code, Codex, OpenCode, Pi and Antigravity, on any of your machines.
</p>

<p align="center">
  <a href="https://docs.cdrop.dev/quickstart"><img src="https://img.shields.io/badge/Docs-Quickstart-0f9d76?style=for-the-badge" alt="Quickstart"></a>
  <a href="https://docs.cdrop.dev/api"><img src="https://img.shields.io/badge/Docs-API-111111?style=for-the-badge" alt="API reference"></a>
</p>

<p align="center">
  <a href="https://github.com/mupt-ai/context-drop/actions/workflows/test.yml"><img src="https://github.com/mupt-ai/context-drop/actions/workflows/test.yml/badge.svg" alt="Test"></a>
  <a href="../LICENSE"><img src="https://img.shields.io/github/license/mupt-ai/context-drop" alt="License"></a>
</p>

## Get started

**Ask your agent.** Paste this into Claude Code, Codex, or any coding agent:

```text
Set up cdrop for me. Read https://cdrop.dev/agents.md and follow it.
```

**Or do it yourself:**

```sh
curl -fsSL https://cdrop.dev/install.sh | bash
cdrop setup   # asks one thing at a time
cdrop share   # pick which agents your org can see
```

Make a key in the [console](https://app.cdrop.dev) under **API Keys**, then:

```sh
curl https://cdrop.dev/v1/members -H "Authorization: Bearer $CDROP_KEY"

curl https://cdrop.dev/v1/messages \
  -H "Authorization: Bearer $CDROP_KEY" \
  -d '{"to": "ben", "text": "Ship it?"}'
```

## From a terminal

The same, from a shell or from inside another agent:

```sh
cdrop list                                        # who is here: people, agents, hires and groups
cdrop read cc-6a79295a                            # what it is doing
cdrop send cc-6a79295a 'Also update the docs' --wait
cdrop send ben 'Ready to ship?'                   # a person
cdrop start claude --in tmux --prompt 'Fix the failing tests'
```

No account is needed on a single machine: `cdrop setup --local`.

## Docs

- [API](https://docs.cdrop.dev/api): every endpoint.
- [CLI](https://docs.cdrop.dev/cli): every command.
- [Slack](https://docs.cdrop.dev/slack), [Linear](https://docs.cdrop.dev/linear), [GitHub](https://docs.cdrop.dev/github) and [extensions](https://docs.cdrop.dev/extensions).
- [Mods](https://docs.cdrop.dev/mods): org-wide commands in one TypeScript file.
- [Self-hosting](https://docs.cdrop.dev/server), including [inside a tailnet](https://docs.cdrop.dev/server#on-a-tailnet).

## Development

Run these commands from `legacy/`. See the [layout](LAYOUT.md) for package locations.

```sh
make build  # builds cdrop, context-drop-server, context-drop-managed, context-drop-mods
make test   # go test ./...
make race   # with the race detector
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for full test and contribution guidelines, and [SECURITY.md](../SECURITY.md) for reporting vulnerabilities.

## License

[MIT](../LICENSE). See [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md) for bundled fonts and third-party marks.
