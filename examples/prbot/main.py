"""Review a synthetic diff using only the public cdrop command."""

import json
import os
import subprocess


def call(agent, name, **payload):
    result = subprocess.run(
        ["cdrop", "call", name, "--json", json.dumps(payload), "--print-json"],
        env={**os.environ, "CDROP_RELAY_TOKEN": agent},
        check=True, stdout=subprocess.PIPE, text=True, timeout=15,
    )
    return json.loads(result.stdout)


def consume(agent, sender, **match):
    inbox = call(agent, "messages.inbox")
    [message] = [
        m for m in inbox
        if m["from"] == "agent:" + sender and m["to"] == "agent:" + agent
        and all(m.get(k) == v for k, v in match.items())
    ]
    return call(agent, "messages.read", id=message["id"])


def main():
    diff = "PR #42: + if retries <= limit: retry()"
    requests = {}
    for agent in ("logic", "tests"):
        [question] = call("bot", "messages.ask", to="agent:" + agent, body=diff)
        requests[agent] = question["id"]

    notes = []
    for agent, parent in requests.items():
        question = consume(agent, "bot", id=parent)
        if agent == "logic":
            note = "Use < to enforce the retry cap." if "<=" in question["body"] else "Looks good."
        else:
            note = "Add a test for retries equal to limit."
        call(agent, "messages.reply", id=parent, body=note)
        answer = consume("bot", agent, parent_id=parent)
        notes.append(agent + ": " + answer["body"])

    review = "\n".join(notes)
    receipt = call("bot", "mock.send", target="pr/42", text=review)
    print("Review", receipt["id"], review, sep="\n")


if __name__ == "__main__":
    main()
