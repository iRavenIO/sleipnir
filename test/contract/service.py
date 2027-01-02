"""The contract for an agent of Skein, with the service as the agent: python service.py <folder> <address>.

The folder holds the file `credential`. The model behind the service answers by a script, in this order: a sum for the
flow, `cannot`, and three wrong sums."""

import shutil
import sys
import time
from pathlib import Path

from skein.testing import driver_for_test, run_flow
from skein_drivers_odin.agent import OdinAgent

HERE = Path(__file__).parent
FORM = {
    "type": "object",
    "properties": {"sum": {"type": "integer"}},
    "required": ["sum"],
    "additionalProperties": False,
}

folder = Path(sys.argv[1])
root = folder / "project"
shutil.copytree(HERE, root)
settings = {"base_url": sys.argv[2], "credential_file": str(folder / "credential"), "model": "m", "ceiling": 25, "turns": 20}
agent = driver_for_test(OdinAgent, root, settings)


def ended(key):
    run = agent.start("Add 1 and 2.", key, form=FORM)
    another = driver_for_test(OdinAgent, root, settings)  # one that remembers nothing
    assert another.start("Add 1 and 2.", key, form=FORM) == run, "one key gives one run"
    for _ in range(300):
        state = agent.state(run.id)
        if state.ended:
            agent.stop(run.id)
            assert agent.state(run.id) == state, "a run that has ended stays as it is"
            return state
        time.sleep(0.1)
    raise AssertionError(f"{key} did not end: {agent.get_run(run.id)}")


done = run_flow(root / "flows" / "add.skein", {}, drivers={"agent": agent}, root=root)
assert done.status == "passed", done.explain()
assert done.outputs("added") == {"outcome": "form", "result": {"sum": 3}}, done.outputs("added")

cannot = ended("cannot")
assert (cannot.status, cannot.outcome, cannot.result["reason"]) == ("done", "cannot", "There is no number."), cannot
assert cannot.read.level is None, cannot
wrong = ended("wrong")
assert (wrong.status, wrong.failure.reason, wrong.result) == ("failed", "form_not_met", None), wrong
print("the contract holds")
