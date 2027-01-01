# Handover

As of 1 January 2027. For whoever goes on with this repository. What the parts do stands in the [README](../README.md); here is where the work stands and what to know before the next change.

## Where it stands

The library and the command work. The service does not exist yet. There is no release and no tag.

| Part | State |
|---|---|
| Log, in files and in an object store | done |
| Doors to models: `anthropic_messages`, `openai_responses`, `openai_chat` | done |
| Loop: limits, take-up after a crash, a long run made shorter, a change of the model, a fresh start with a note | done |
| Policy, questions to a person, the mark for text from outside | done |
| Tools: files with undo, `fetch`, those of the host program, MCP servers, `script`, subagents | done |
| The command `sleipnir run` | done |
| The service: `api`, `work`, `migrate` | not begun, [14](https://github.com/iRavenIO/sleipnir/issues/14) |

## The next step

Issue [14](https://github.com/iRavenIO/sleipnir/issues/14), the service and its table of runs. All that it names in this repository is done. It lacks two things in the shared part of Odin, which its text does not say:

- **The queue has no stream for `odin.cmd.sleipnir.>`.** A create has to publish `odin.cmd.sleipnir.wake`, and the queue takes no message without a stream.
- **The key service has no key for the logs of runs.** `log/objstore` seals each object with a function that the service has to give.

Both belong into the one table of products, [odin 89](https://github.com/iRavenIO/odin/issues/89), with the entry for this product in [odin 37](https://github.com/iRavenIO/odin/issues/37). The rule of Odin is that a service waits for the shared package and builds nothing around it. Odin 37 says that it waits for issue 14, so the order of the two has to be turned round.

For issue 14: the package for the token check is `odin/pkg/credential` with `odin/pkg/authz`, and not `odin/pkg/auth` as the issue says. `odin/pkg/once` keeps the `Idempotency-Key`.

## What waits, and for what

| Issue | Waits for |
|---|---|
| 8, answers of Huginn in the middle | the owner, who has to allow one step of it |
| 23, small tools | 8 |
| 15 to 20, 27, 28 | 14 |
| 30, 35, 36 | 23 and other parts of Odin |
| 69, 74, the form as an answer | 14 and 58 |
| 56, 84, 85 | the gate, Bifröst |
| 82 | ranges and rules of `tool/dial` that `odin/pkg/netguard` lacks, as an issue in odin. Then 85 deletes the package |
| 86, 87 | 14 and 18 |
| 88 | Dagr |

## What was not tried

- **No model of a real provider.** All tests use models that play a script, and a stand-in for the providers.
- **No MCP server of somebody else.**
- **Windows.** The code is only compiled for it, by `go vet`.
- **The second watch on memory.** A script is stopped by the watch in its own process, and tests show that. The run's own watch, on Linux, has no test that needs it.

## How to work here

- One issue, one branch, one pull request. It merges by itself when the checks are green.
- `make check` needs `staticcheck` 2026.2.2. `go test ./loop` and `./cmd/sleipnir` are the slow ones, about half a minute each.
- Every change to the loop needs a test that dies at each write. `loop/crashtest` has the store for it. For a run with subagents, `Also` gives the stores that die together.
- A test that counts what runs side by side must not trust a time. Let the calls wait for each other.

## Traps

- **Two readers of a log are compared with `Chain.Same`.** `==` does not compile, because two readers of the same lines once differed.
- **`tool.Failed` is a promise** that a call did nothing, or that the other side said how it ended. Everything else after the first byte is `tool.Unknown`. This decides whether a model dares to call again.
- **An outer call runs again from its beginning after a crash.** It has to make the same inner calls in the same order.
- **The command does not trust a log that it takes up.** So a call that was in flight, also one of a subagent, goes on only if a rule allows it without a question.
- **A program that offers the tool `script` begins its main function with `script.Child()`.** Without that the child would be the whole program again.
