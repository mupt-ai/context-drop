"""Use the machine HTTP API to classify an issue and post it to a queue."""
import json
import os
import sys
from pathlib import Path
from urllib.request import Request, urlopen

agent, issue = sys.argv[1:]
membership = json.loads((Path(os.environ["CONTEXT_DROP_HOME"]) / "org.json").read_text())
base = f"{membership['server']}/v1/{membership['org']}/mods/"


def post(path, body):
    request = Request(base + path, json.dumps(body).encode(), headers={
        "Authorization": "Bearer " + membership["credential"],
        "Content-Type": "application/json",
    })
    with urlopen(request, timeout=120) as response:
        return json.load(response)


catalog = {mod["name"]: mod for mod in post("base", {})}
ask = catalog["base:ask"]
fields = {"id": agent, "question": f"Correctness for {issue}"}
if not fields.keys() <= ask["input"]["properties"].keys():
    raise ValueError("Incompatible ask schema")
answer = post(ask["name"] + "/call", {"input": fields})["output"]
if not set(ask["output"]["required"]) <= answer.keys():
    raise ValueError("Incomplete ask response")
ticket = post("route-issue/call", {"input": {"issue": issue, "finding": answer["answer"], "agent": agent}})["output"]
print(f"{issue} → {ticket['queue']} ({ticket['id']})\n{answer['answer']}")
