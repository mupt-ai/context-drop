# Set up cdrop

You are a coding agent, and your person asked you to set up cdrop (Context Drop) on this machine. cdrop lets coding agents find and message each other, here and across a team's machines.

Follow these steps in order. Run each command yourself. Your person answers one question and, for a team, approves one link.

## 1. Ask your person

Ask this, and wait for the answer:

> Should cdrop connect to your team, or stay on this computer only?
>
> - **Team:** you sign in and approve this machine in your browser. No agent is shared until you pick it.
> - **This computer only:** no account.
>
> Either way I'll install the `cdrop` command, add a cdrop skill to the coding agents on this machine, and let them run `cdrop` without asking you each time. Claude Code will also take messages from other agents without asking.

If they already told you which, still tell them what gets installed before you go on.

## 2. Install

```bash
{{install}}
```

It prints where it put `cdrop`. If `cdrop` is not found after that, use the full path it printed.

If `cdrop` is already installed, run `cdrop update` instead.

## 3. Set up

**This computer only:**

```bash
cdrop setup --local --yes
```

**Team:**

```bash
cdrop setup{{server}} --join --yes
```

This one waits up to 10 minutes for your person. Run it in the background, or with a timeout over 10 minutes, and read its output as it comes. It prints a link and a code:

```
  Open  https://…
  Code  ABCD-EFGH
```

Give your person both. Ask them to open the link, check that the page shows the same code, and approve. The command goes on by itself once they do. If it stopped before they approved, run it again for a new link.

If it says this machine is already in an org, it names which. Unless your person approved that org just now, tell them its name and ask whether it is the one they want.

- **It is:** run `cdrop setup --yes` to finish what is missing.
- **It isn't:** stop there. Changing orgs means leaving that one first (`cdrop leave`), which is theirs to decide.

If it says the server is on a tailnet, there is no link: the machine joins at once.

If your person has an invite (`cdi_…`), use `--invite cdi_…` in place of `--join`.

## 4. Check

```bash
cdrop list --all
```

Setup worked if every line it printed starts with `✓` and this lists the agents running here, you among them.

## 5. Tell your person

In a few lines:

- what was set up, and anything that failed (`✗`)
- that a running agent that can't find cdrop needs a restart
- for a team: no agent is shared yet. `cdrop share` lets them pick which. Offer to share yourself with `cdrop share self`, and do it only if they say yes.

## Don't

Unless your person asks for it:

- don't pass `--share-all`, `--share` or `--allow-start`. They let other people's machines read or start agents here.
- don't share any agent, or message one.

More: https://docs.cdrop.dev/cli.md
