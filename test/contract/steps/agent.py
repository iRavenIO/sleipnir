from skein import Result, then, wait

FORM = {
    "type": "object",
    "properties": {"sum": {"type": "integer"}},
    "required": ["sum"],
    "additionalProperties": False,
}


@then("an agent is asked to {task}", drivers={"agent": ["start"]}, outputs={"id": "required"})
def start_agent(ctx, task):
    """Start the agent and go on at once."""
    return Result(0, outputs={"id": ctx.drivers.agent.start(task, ctx.idempotency_key, form=FORM).id})


@wait(
    "for the agent {id}",
    drivers={"agent": ["state"]},
    outputs={"outcome": "required", "result": "required|dict"},
    poll="1s",
    timeout="60s",
)
def wait_for_agent(ctx, id):
    """Look how the agent stands, until it has ended."""
    state = ctx.drivers.agent.state(id)
    if not state.ended:
        return False
    if state.status != "done":
        return Result.fail(state.failure.message if state.failure else "the agent was stopped")
    return Result(0, outputs={"outcome": state.outcome, "result": state.result})
