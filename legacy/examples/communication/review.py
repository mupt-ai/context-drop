"""Collect two independent reviews and send the combined report using cdrop."""
import json
import subprocess
import sys


def cli(*args):
    return json.loads(subprocess.check_output(["cdrop", *args], text=True))


first, second, recipient, change = sys.argv[1:]
catalog = {mod["name"]: mod for mod in cli("mods", "base")}


def call(name, **fields):
    schema = catalog[name]
    if not fields.keys() <= schema["input"]["properties"].keys():
        raise ValueError(f"{name} does not support these inputs")
    result = cli("call", name, "--json", json.dumps(fields), "--print-json")
    if not set(schema["output"].get("required", [])) <= result.keys():
        raise ValueError(f"Incomplete {name} response")
    return result


lines = [f"Review of {change}"]
for agent, area in [(first, "Correctness"), (second, "Tests")]:
    answer = call("base:ask", id=agent, question=f"{area} for {change}")
    lines.append(f"{area} ({agent}) — {answer['answer']}")
report = "\n".join(lines)
sent = call("base:send", to=recipient, text=report)
if not sent["results"] or not all(r.get("delivered") for r in sent["results"]):
    raise RuntimeError("Review delivery failed")
print(report)
