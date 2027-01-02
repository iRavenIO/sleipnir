"""The contract for an agent of Skein, with the command as the agent: python check.py <folder> <command and its flags>.

The model behind it answers by a script, in this order: a sum for the flow, a text, `cannot`, and three wrong sums."""

import shutil
import sys
import time
from pathlib import Path

from skein.testing import driver_for_test, run_flow
from skein_drivers_agent import CommandAgent, ScriptedAgent

HERE = Path(__file__).parent
FORM = {
    "type": "object",
    "properties": {"sum": {"type": "integer"}},
    "required": ["sum"],
    "additionalProperties": False,
}

root = Path(sys.argv[1]) / "project"
shutil.copytree(HERE, root)
agent = driver_for_test(CommandAgent, root, {"command": sys.argv[2:], "understands": ["form"]})


def ended(key, **more):
    run = agent.start("Add 1 and 2.", key, **more)
    assert agent.start("Another task.", key, **more) == run, "one key gives one run"
    for _ in range(600):
        state = agent.state(run.id)
        if state.ended:
            return state
        time.sleep(0.05)
    raise AssertionError(f"{key} did not end")


fake = ScriptedAgent([[{"status": "running"}, {"status": "done", "outcome": "form", "result": {"sum": 3}}]])
for name, driver in (("the fake", fake), ("the command", agent)):
    done = run_flow(root / "flows" / "add.skein", {}, drivers={"agent": driver}, root=root)
    assert done.status == "passed", f"{name}: {done.explain()}"
    assert done.outputs("added") == {"outcome": "form", "result": {"sum": 3}}, f"{name}: {done.outputs('added')}"

text = ended("text")
assert (text.status, text.outcome, text.result) == ("done", None, "It is 3."), text
cannot = ended("cannot", form=FORM)
assert (cannot.status, cannot.outcome, cannot.result["reason"]) == ("done", "cannot", "There is no number."), cannot
wrong = ended("wrong", form=FORM)
assert (wrong.status, wrong.failure.reason, wrong.result) == ("failed", "form_not_met", None), wrong
print("the contract holds")
