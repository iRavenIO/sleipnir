# Handover

As of 1 January 2027. For whoever goes on with this repository. What the parts do stands in the [README](../README.md); here is where the work stands and what to know before the next change.

## Where it stands

The library, the command and the service work, and each run has a credential of its own. **The first release is built but not made.** A tag makes it, and the owner decides about the tag.

| Part | State |
|---|---|
| Log, in files and in an object store | done |
| Doors to models: `anthropic_messages`, `openai_responses`, `openai_chat` | done |
| Loop: limits, take-up after a crash, a long run made shorter, a change of the model, a fresh start with a note | done |
| Policy, questions to a person, the mark for text from outside | done |
| Tools: files with undo, `fetch`, those of the host program, MCP servers, `script`, subagents | done |
| The command `sleipnir run` | done |
| The service: runs, workers, following a run, messages, stop, answers, events on the queue | done |
| The credential of a run, and the tags at Huginn | done |
| A ceiling of Huginn ends a run with `ceiling` | open, the rest of 19. It needs 8 |
| Spans for Saga, the image, the data of a deleted user | done |

## The next step

**Before the first release:** one trial with the real services of Odin together and the model of a real provider. Its key has to have the scopes `heimdall.run.issue`, `run:huginn.call` and `run:saga.ingest`. Then the owner sets the tag, and `release.yml` does the rest. From that moment every change of a stored form raises its number: see the README.

**After it:** the part of 19 that is open, once the owner has decided about 8.

## What waits, and for what

| Issue | Waits for |
|---|---|
| 8, answers of Huginn in the middle | the owner, who has to allow one step of it |
| 19, its last part: the ceiling | 8 |
| 23, small tools | 8 |
| 27, 28, 29, 32 to 42 | 23, and other parts of Odin |
| 43 | aviary 24 |
| 44 and the other parts for a phone | a phone to measure on |
| 58, and behind it 59 to 62, 69, 74, 87 | heimdall 33 |
| 56, 57, 84, 85 | Bifröst |
| 82 | 85, which deletes `tool/dial`. See below |
| 88 | Dagr |

**Issue 82 has nothing to ask of odin.** `tool/dial` and `odin/pkg/netguard` were compared on 1 January 2027: 600,000 addresses, among them both ends of each closed range and their neighbours. They agree on all of them. One rule differs: for a name with a public and a private address, `dial` refuses at the connection. `netguard` refuses it in `Check`, and its dialer checks each address by itself. So whoever uses `netguard` has to call `Check` first.

## What was not tried

- **No model of a real provider.** All tests use models that play a script, and a stand-in for the providers.
- **No other service of Odin.** The service was tried with the real stores, and with stand-ins for Huginn, Heimdall and Saga.
- **No MCP server of somebody else.**
- **Windows.** The code is only compiled for it, by `go vet`.
- **The second watch on memory.** A script is stopped by the watch in its own process, and tests show that. The run's own watch, on Linux, has no test that needs it.

## How to work here

- One issue, one branch, one pull request. It merges by itself when the **required** checks are green. "Test the service on the development stack" is not one of them, and one pull request was merged while it was red. So open a pull request as a draft, and mark it as ready when that job is green too.
- Read the comments of an issue again right before you begin it. The plans of the services change each other.
- The tests with real stores are `make itest`. They run on GitHub.
- `make check` needs `staticcheck` 2026.2.2. `go test ./loop` and `./cmd/sleipnir` are the slow ones, about half a minute each.
- Every change to the loop needs a test that dies at each write. `loop/crashtest` has the store for it. For a run with subagents, `Also` gives the stores that die together.
- A test that counts what runs side by side must not trust a time. Let the calls wait for each other.

## Traps

- **Read the list of runs with `rq.Weak`.** Another copy of the database may not have the newest row yet.
- **A worker settles a run only if nothing came in meanwhile.** Each thing that a person sends raises `told`, and `Settle` compares it. Whoever adds a way to send something has to call `Tell`.
- **An event of the queue comes from an entry of the log**, by `internal/tell`. Its id comes from the run and the number of the entry, so never make one elsewhere.
- **No text of a run goes into the queue in clear.** The live text is sealed with the key of the run.
- **Two readers of a log are compared with `Chain.Same`.** `==` does not compile, because two readers of the same lines once differed.
- **`tool.Failed` is a promise** that a call did nothing, or that the other side said how it ended. Everything else after the first byte is `tool.Unknown`. This decides whether a model dares to call again.
- **An outer call runs again from its beginning after a crash.** It has to make the same inner calls in the same order.
- **The ids of spans come from the log.** So `trace.Run` has to see every entry, also the old ones, and always in the order of the log.
- **A tool server on a private address is refused.** `tool/dial` reaches the public internet only. A test allows an address with `dial.AllowForTest`, so the proof of the service runs the test binary as the program.
- **The command does not trust a log that it takes up.** So a call that was in flight, also one of a subagent, goes on only if a rule allows it without a question.
- **A program that offers the tool `script` begins its main function with `script.Child()`.** Without that the child would be the whole program again.
