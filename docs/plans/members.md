# Everyone is a member

People, agents, hires and groups are all members. You list them, message them and
reach them the same way. No backwards compatibility.

## How it works

- Everyone has an inbox. `cdrop send ben "ship it?"` works with nothing connected.
- A person picks how to be reached: browser notifications, Slack or their own app.
  They can add several, such as a phone and a laptop.
- First sign-in requires at least one of these, proven by tapping a test message.
  There is no skip. One exception: if the page finds that none of them can work
  here, the person goes on with the console inbox and keeps seeing a reminder.
- Messages to people and hires wait, and wake a hire. Sending to an offline agent
  on a machine fails, so a stale instruction never runs hours later.
- The sender is told what happened, including "saved, but Ben was not notified".
- A group message goes to each member except the sender, with a delivery for
  each, so one offline agent fails alone. A reply goes to the sender only.
- Messages are kept 30 days. A server set to keep none holds only unread ones.

## Types

```go
type Member struct {
    ID      string // for the API: "u_3f9a", "agent_7f3a", "hire_2b1c", "group_9d4e"
    Name    string // what you type: "ben", "laptop/cc-6a79", "ops"
    Kind    Kind   // person | agent | hire | group
    Owner   string // who it belongs to; empty for people
    Status  Status // working | idle | blocked | offline | unknown
    Can     []Capability
    Agent   *AgentInfo  // agents and hires: program, model, machine, folder, parent
    Person  *PersonInfo // only people: email, role, photo
    Members []string    // only groups
}

type Message struct {
    ID, From, To string // To is a member, or a place like "slack:#deploys"
    ReplyTo      string
    Text         string
    Files        []File
    Human        bool // a person sent this; see "Who counts as a person"
    At           time.Time
}

type Delivery struct {
    MessageID, To string
    State         State // queued | delivered | read | failed
    Via, Reason   string
}

type Link struct { // one way to reach one person
    ID, Member, Channel, Address string
    Verified                     time.Time
    Preferred                    bool
}

type Key struct {
    ID, Owner, Label string
    Can              Level // read | message | start | manage
    CanApprove       bool   // may answer permission prompts; never with Only
    Only             string // limits the key to one hire
}
```

## Interfaces

```go
type Agent interface { // an agent on a machine, or a hire
    Deliver(ctx, id string, m Message) (Delivery, error)
    Read(ctx, id string, o ReadOptions) ([]Entry, error)
    Ask(ctx, id, question string) (string, error)
    Stop(ctx, id string) error
}

type Channel interface { // a way to reach a person
    Name() string
    Link(ctx, person Member) (Step, error) // Step is a page they finish
    Deliver(ctx, l Link, m Message) (Delivery, error)
    Unlink(ctx, l Link) error
}

type Places interface { // somewhere to post that is not a member
    Owns(address string) bool
    Post(ctx, address string, m Message) (Delivery, error)
}

type Host interface { // how channels, agents and extensions call back
    Receive(ctx, org string, m Message) error
    Seen(ctx, org, messageID, member string, outcome Outcome) error
}

// Outcome is what happened to one member's delivery. Channels report read;
// agents report all three:
// read:  taken in; the delivery becomes "read"
// slow:  not taken in after two minutes; it stays "delivered"
// ended: the agent ended first; the delivery becomes "failed"
```

## Who counts as a person

What a person says can be permission for an agent. What an agent or app says is
only information. The server decides which, from how the message arrived.

| The message came from | Human |
| --- | --- |
| The signed-in console | yes |
| A linked Slack account | yes |
| A person's own API key | yes |
| A key limited to one hire | no |
| `cdrop` in a terminal (signed in as the machine), an agent, a mod | no |
| Someone on Slack or Linear who is not linked | no |

## The security fix

Today an agent can run `cdrop` as its owner without asking. It can make a key that
reads and answers the owner's inbox, redirect their messages, and change who in
Slack can reach agents.

These now need a person in the console: creating keys, adding or removing links,
and changing who in Slack can reach agents. Asking by CLI or API changes nothing
by itself. It returns a console page for the person to confirm.

## API

```
GET POST          /v1/members
GET PATCH DELETE  /v1/members/{id}
POST              /v1/members/{id}/ask
GET               /v1/members/{id}/events | screen
GET POST DELETE   /v1/members/{id}/links
POST              /v1/members/{id}/links/{link}/test
GET POST          /v1/messages            (your inbox: ?to=me)
POST              /v1/messages/{id}/reply
POST              /v1/invites             (how people are added)
```

`POST /v1/members` starts an agent, makes a hire or makes a group, depending on
the `kind` you send.

Approvals, machines, credentials, connections, mods and org settings get
endpoints too. Anything the console or CLI can do, the API can do, apart from the
confirmations above, which it can only ask for.

## CLI and agent tools

- `cdrop list` shows everyone. `cdrop people` is removed.
- `send`, `reply`, `ask`, `read`, `start`, `stop`, `inbox` and `link`.
- Tools keep everything they can do today. Only listing and messaging merge:
  `members` replaces both lists, and `send` and `reply` replace the four
  message tools. A hire's limits still apply to each destination.

## Hires

A hire has an inbox like everyone else. Creating one also offers it a Slack bot
or an app key. Its model key is checked without sending it a message.

## Folders

```
cmd/          the programs
core/         the types above and the wire protocol
client/       runs on your machine
server/       runs on the server
web/          web.go, console/ (a file per page), home/, shared/
mods/         types and client; mods/service/ runs them
extensions/   sdk/, slack/, linear/, github/, example/
```

`client` and `server` both use `core` and never each other. Extensions use only
`sdk` and `core`. A test enforces this. The web stays plain JavaScript.

## Existing data

- Kept: accounts, orgs, machines, hires and their memory, saved credentials, and
  Slack, Linear and GitHub connections.
- Dropped: API keys, personal Slack links, reach preferences, the message log and
  read receipts. People set up again.
- Every person gets a name from their email, with `-2` added if it is taken.
- Webhook addresses registered with Slack, Linear and GitHub do not change.

## Order of work

One branch and one PR, with commits in this order:

1. Move folders and split client from server, with no change in behavior.
2. Members.
3. Messages and inbox.
4. Channels, the sign-in step, keys and the security fix.
5. API, CLI and tools.
6. Web.
7. Docs, skills, Docker files, release scripts and installer.

Every commit builds and passes tests. An `agy` agent reviews each file for
readability. Merging and deploying wait for approval. The server and hires worker
deploy together, and everyone runs `cdrop update`. The open PRs will conflict.
