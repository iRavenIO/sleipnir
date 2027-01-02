# Sleipnir

The runtime of Odin: it runs the loop of an agent. It asks a model, runs the tools that the model names, gives the results back, and goes on until the work ends or a limit stops it.

It is two things. A program can hold the loop itself, as a Go library or with the command `sleipnir run`. Or a portal asks the service: `sleipnir api` makes the runs, and `sleipnir work` takes their turns.

**There is no release yet.** The first one is a loop for a chat:

| | The service | The library and the command |
|---|---|---|
| Tools of MCP servers, questions to a person, a stream to follow, messages to a run at work | yes | yes |
| Files, scripts, subagents | no | yes |
| A shell | no | no |

**Stored forms have numbers.** Until the first release the number of the request form (`loop.Fmt`) stays 1, because nobody holds a stored log. From then on every change of a stored form raises its number, also the change of a fixed text in a request. A program that does not know a number says so and does not guess.

## What it does

- Run the loop: ask the model, use a tool, read the result, go on.
- Keep limits on turns, time and money, and stop or steer a run while it works.
- Go on after a pause or a crash. A tool that is not safe to repeat is never run a second time without the model knowing.
- Ask a person in the middle of a run, and work with subagents.

Models are called through [Huginn](https://github.com/iRavenIO/huginn).

## The log of a run

The state of a run is one file that only grows. Each line is one entry:

```json
{"v":1,"seq":2,"prev":"<SHA-256 of the line before>","at":"2026-12-28T10:00:00.000Z","kind":"user","body":{"text":"hello"}}
```

| Member | What it is |
|---|---|
| `v` | The version of this form: 1 |
| `seq` | The number of the entry. It starts at 1 and has no gaps |
| `prev` | The SHA-256 of the line before, in hexadecimal and without its newline. It is empty in the first entry |
| `at` | The time in UTC, with milliseconds |
| `kind` | One of the kinds below |
| `body` | What an entry of this kind holds. The members are in [`log/kinds.go`](log/kinds.go) |

| Kind | What it says |
|---|---|
| `start` | What the run was started with. It is the first entry and stands nowhere else |
| `user` | A message of the person |
| `model_start`, `assistant` | A model call is about to be sent; its whole answer |
| `tool_start`, `tool_end` | A tool is about to run; how the call ended |
| `ask`, `answer` | A question to the person; the answer |
| `signal` | An interrupt or a stop |
| `mark` | Text from outside has entered the run |
| `retry`, `withhold`, `compact` | The next requests are built in another way: another form, results left out, a summary or a note in place of old entries |
| `model` | The run goes on with another model |
| `input` | A text of a stranger that the run began with, such as that of an event |
| `go_on` | The model had finished, and the program that holds the run wants more |
| `resume` | The run was taken up again |
| `end` | How the run ended, and why |

The reader is strict. An unknown member, kind or version, a member that is missing, a gap in `seq` or a wrong `prev` refuses the whole log, and the error names the line. A last line without its newline was never acknowledged: it is cut off when the log is opened. Nothing else is ever removed.

The chain shows a change in the middle of a log. It does not stop somebody who writes the whole file anew.

Only one process may hold a run. An append names the number that it expects to be next. If another process has written that number, the append fails with `ErrConflict`, and the caller must stop.

The file store keeps this in one folder:

| Path | What it is |
|---|---|
| `<run>.jsonl` | The log |
| `<run>.lock` | The lock of an append |
| `blobs/<sha256>` | Large contents, named by their SHA-256 |
| `inbox/<run>/<id>.json` | What waits for the holder of the run |

It runs on Linux, macOS and the BSDs, on a file system that honours `flock`.

Until the first release the form can still change.

### In an object store

`log/objstore` keeps a run in an object store, for a service without a disk of its own. Each entry is one object:

| Key | What it is |
|---|---|
| `<prefix>runs/<run>/log/<number as 12 digits>` | An entry |
| `<prefix>runs/<run>/blobs/<sha256>` | A blob |
| `<prefix>runs/<run>/inbox/<id>` | Something that waits for the run |

An entry is written only if its key is absent. So of several writers of one number one wins, and the others get `ErrConflict`. Some object stores do not know this condition and let everybody win. Call `objstore.Prove` before the first use: it lets 50 writers race for one key.

The caller seals every object with its own functions `Seal` and `Open`. They get the key of the object and must refuse it under another key. The name of a blob is the SHA-256 of its content, so whoever can list the store can check a guess of a content.

`objstore.DeleteRun` removes all objects of a run. End the run first. A bucket that keeps versions keeps the old ones.

## The command

`sleipnir run` is one run in one process, for a job, a step of a workflow or a program that starts it as a child:

```bash
sleipnir run --task "Say what this folder holds." --root . --log ~/runs/logs --state ~/runs/state --url https://gateway.example --key-file ~/runs/key --door openai_chat --model <model>
```

- **The flags say everything.** The command opens no port and reads no settings from the work folder. `sleipnir run --help` names all flags.
- **The run can read its work folder.** So the logs, the state, the key and the policy must lie elsewhere, or the command does not start.
- **`--policy`** names a JSON file with the keys of "What a run may do", such as `{"agent":{"tools":{"allow":["write","edit"]}}}`. Without one, `read`, `write` and the other tools need a yes. Without `agent.model.allow` the model of `--model` is allowed.
- **Tools:** those of "Files", `read_result`, and `ask` if a person is there.

At a terminal a line is a message, and questions are asked there. Ctrl-C ends the step in flight and the run waits for a message; a second Ctrl-C stops the run. With `--input json` another program does all this by lines of JSON. With `--on-ask leave` a question ends the program, and a later start brings the answer with `--answer <id>=yes` or `=no`; until then no process lives. In every other case nobody is there, and each question gets a no. [`docs/events.md`](docs/events.md) describes the lines of the input and the output. The last line is always the result:

```json
{"type":"result","result":"It holds ...","is_error":false,"permission_denials":[],"cause":"done","sentence":"The model has finished.","run":"slr_...","state":"ended"}
```

| Exit code | Meaning |
|---|---|
| 0 | The run has completed its work |
| 1 | It failed, or the program stopped before the run ended |
| 2 | The command is wrong. Nothing began |
| 3 | A limit stopped the run |
| 4 | A person stopped the run |
| 5 | The run waits for an answer, with `--on-ask leave` |

With `--form <file>` the run has to hand in a value, and the file is the JSON schema that it fits. The last line then has `outcome`:

- `form`: the value stands in `form`, and was compared with the schema once more.
- `cannot`: there is no result. `cannot` has the `reason` and what was `missing`. The exit code is 0 here too, so read `outcome`.
- If `outcome` is missing, the run has handed in nothing. After three values that do not fit, it ends with the cause `form_not_met` and the exit code 1.

`--facts <file>` names a JSON of at most 40,000 characters with what is known before the task. Both stand in the log by their digest, so a run cannot go on with another form or other facts.

To go on with a run, give `--run <id>` and the other flags again, and `--message <text>` if you have something to say.

- **The log gives no rights.** At each start the folder, the policy and the limits come from the flags. A yes in the log counts no more, and a question is asked again. From then on the run counts as one that has read text from outside.
- **A log can be an older copy.** If a backup or a program that synchronises folders has put the folder of the logs back, add `--restored`. Only you can know that. The run then ends with `older_copy`, because a step that it has done may be missing in the log. Start it once more with a message to go on.
- **`--state`** names a file that keeps how far each run has come. It finds an older copy by itself, if the file was not put back too. So it must lie outside the folder of the logs. Do not delete it.

### As the agent in a flow of Skein

[Skein](https://github.com/iRavenIO/Skein) runs flows in plain language, and its driver [`agent`](https://github.com/iRavenIO/skein-drivers/blob/main/docs/agent.md) hands one step to an agent. With `--input agent` the command is that agent: one JSON document comes in, and one goes out. In `config/drivers/agent.yaml` of the project:

```yaml
command: [sleipnir, run, --input, agent, --root, ., --log, /var/lib/runs/logs, --state, /var/lib/runs/state, --url, https://gateway.example, --key-file, /var/lib/runs/key, --door, openai_chat, --model, <model>]
understands: [form]
```

| In the contract | In Sleipnir |
|---|---|
| `task`, `form` | the task, and the schema of `--form` |
| `tools`, `profile`, `ceiling`, `place` | refused with the exit code 2, because the command does nothing with them. Give what a run may do with `--policy` |
| `result` | the last answer; with a form, what the run has handed in |
| `outcome` | `form` or `cannot`, for a run with a form |
| `failure` | `reason` is the `cause` of the run, and `message` its `sentence` |
| `read` | `{"level":"stranger"}` if the run is marked |
| `cost`, `question` | missing: the command does not know the cost, and nobody is there for a question, so each gets a no |

The exit code is 0 whenever a document went out, also one with a `failure`. Each start is a new run. That one key gives one run is the work of the driver.

### Tools of the program that starts the command

With `--host-tools` the program that starts the command brings tools of its own. Their names begin with `host__`. This parent has one that counts words:

```json
[{"name":"host__count_words","description":"Counts the words of a text.","effect":"read",
  "schema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}]
```

```python
import json, subprocess, sys

command = subprocess.Popen(
    ["sleipnir", "run", "--input", "json", "--host-tools", "tools.json", *sys.argv[1:]],
    stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, encoding="utf-8")

def send(item):
    command.stdin.write(json.dumps(item) + "\n")
    command.stdin.flush()

for line in command.stdout:
    event = json.loads(line)
    if event["type"] == "host":
        words = len(event["args"]["text"].split())
        send({"type": "host_answer", "id": event["id"], "outcome": "done", "text": str(words)})
    elif event["type"] == "ask":
        send({"type": "answer", "ask": event["ask"], "answer": "yes" if event["tool"] == "host__count_words" else "no"})
    elif event["type"] == "result":
        print(event["result"])
```

| Member of a tool | What it says |
|---|---|
| `effect` | `read` changes nothing. `repeat` changes something, and a call with the same name twice is one step. `once` is everything else, and such a call is never sent again |
| `outside` | `true` if the tool reads what strangers write or reaches places outside. Its result marks the run, and after that a call of it needs a yes |
| `recover` | `true` if the parent can tell by the name of a call what became of it. After a crash it is asked, in place of an outcome `unknown` |
| `timeout_seconds` | How long an answer may take: 300 unless it says otherwise, and at most 1800 |

The policy decides about these tools as about every other one. [`docs/events.md`](docs/events.md) has the form of the lines.

### Tools of MCP servers

`--mcp <name>=<address>` gives a run the tools of a server that speaks the Model Context Protocol over HTTP. The flag can come several times. In Go it is `mcp.Open`, and `mcp.Restore` for a run that is taken up.

```bash
sleipnir run --mcp tracker=https://mcp.example.org/mcp --task "What is open?" --root . --log ~/runs/logs --state ~/runs/state --url https://gateway.example --key-file ~/runs/key --door openai_chat --model <model>
```

- **Names.** A tool is named `mcp__<server>__<tool>`. A tool whose whole name no provider takes is left out, and the error output says so.
- **Nothing that a server says about itself decides anything.** Its tools are of the class `once`, unless `agent.mcp.read` names them. Without `agent.mcp.allow` the servers of the flags are allowed. Each call needs a rule or a yes, as with every other tool.
- **The definitions stay.** They go into the log when the run begins, and no server is asked for them again. A run that goes on needs the same servers in the flags, because the log holds no address.
- **Hidden characters.** A server whose definitions hold a character that nobody sees is refused. A description is cut at 2 KiB.
- **Many tools.** With more than 40 definitions the model gets `tool_search` and `tool_call` in their place. The call that `tool_call` makes has the rules, the question and the place in the log of its own tool.
- **A call is sent once.** If the answer is lost, its outcome is `unknown`, also after a status such as 502. Only a tool of the class `read` is tried once more.
- **Every result marks the run**, see "Text from outside".
- **No sign-in.** The client holds no secret and does no OAuth, and it reaches only public addresses.

## The service

`sleipnir api` is the part of Odin that makes runs for a portal and shows them. `sleipnir work` takes the runs and goes on with them until they end or wait for a person.

| Route | Does |
|---|---|
| `POST /sleipnir/v1/runs` | Makes a run from a `task`, with `instructions`, `tools` (names of MCP servers) and `limits` if you like. The same `Idempotency-Key` makes one run |
| `GET /sleipnir/v1/runs` | The caller's runs, the newest first |
| `GET /sleipnir/v1/runs/{id}` | One run: its state, its cause and its counts, and once it has ended, whether it has read the text of a stranger |
| `DELETE /sleipnir/v1/runs/{id}` | Removes the run with its log. A run at work is refused with `run_active` |
| `GET /sleipnir/v1/runs/{id}/events?after=` | The entries of the log behind a number, 200 at a time |
| `GET /sleipnir/v1/runs/{id}/events/follow?after=` | The same as a stream, and then each new entry |
| `POST /sleipnir/v1/runs/{id}/messages` | A message. It steers a run at work, and opens one that has ended |
| `POST /sleipnir/v1/runs/{id}/interrupt`, `/stop` | Ends the step in flight; ends the run |
| `PUT /sleipnir/v1/origins/{id}/close` | No create with this origin begins a run any more |
| `GET /sleipnir/v1/runs/{id}/asks` | The questions that wait for an answer |
| `POST /sleipnir/v1/runs/{id}/asks/{ask}/answer` | `yes`, `yes_for_this_run` or `no`. The first answer counts |
| `GET /sleipnir/v1/runs/{id}/blobs/{sha256}` | A longer text that an entry names |

[`openapi.yaml`](openapi.yaml) describes each of them.

- **A user sees only their own runs.** Another user's run is `404`.
- **A run can belong to the client of a key instead of a person**, for a program that starts runs on a timer or an event. The key has the scope `sleipnir.run`, belongs to a key client and names no user.
  - Its create says everything itself: `instructions`, `model`, all three `limits`, and `ceiling_credits`, the most that the run may cost.
  - The key reads how such a run stands and stops it. It reads what a run with a form has handed in, and no other content: the events, the texts, the questions, a message and the delete are `403`.
  - To hand a step of a [Skein](https://github.com/iRavenIO/Skein) flow to such a run, make it with a `form`. [`OdinAgent`](https://github.com/iRavenIO/skein-odin/blob/main/docs/agent.md) is the driver for it, and a test here runs a flow through it. This is how it answers the contract for an agent:

    | In the contract | In the service |
    |---|---|
    | `start` | the create: `task`, `form` and `tools` as they are, `key` as the `Idempotency-Key`, `ceiling` as `ceiling_credits`. The driver takes the `model` from its settings, or from a `profile` there. `place` has no field and is refused |
    | `status` | `running` while the state is `queued`, `running` or `waiting`; then `done` for the cause `done`, `stopped` for `person`, and `failed` for every other |
    | `outcome`, `result` | `result.outcome`, and the member of `result` with that name |
    | `failure` | `cause` and `sentence` |
    | `read.level` | `read.level` |
    | `question`, `answer` | none: each question gets a no |
    | `cost` | not in the run; the gateway counts it |
    | `stop` | the stop; `run_ended` says that there is nothing to stop |
  - Nobody is at the screen, so each question is answered "no" at once.
  - An owner or an administrator (`sleipnir.run.read_all`) lists such runs with `?owner_kind=client`, reads them, stops them and deletes them.
  - It can name its `origin`, such as one firing of a schedule. **One origin gives one run**: a create that is sent again, from anywhere and with any body, gets the run that is there. `PUT /sleipnir/v1/origins/{id}/close` makes sure that no create begins one any more, and gives the run if there is one. `GET /sleipnir/v1/runs?origin=<id>` finds it.
  - `inputs` are texts of strangers, such as that of the event that started the run: at most four, of 256 KiB together. Each stands in the log as an entry of its own (`input`), and never in the task or the instructions. The model reads it as a JSON string, as data. A run with an input starts marked. A user can give inputs too.
  - With `"marked": true` it begins as a run that has read a stranger's text. `tags` (`schedule`, `hook`) go with each call of a model.
  - It calls models with the key of the service and with no user. Each call names its ceiling, and an answer that does not say that this ceiling holds is not read: the run ends with the cause `no_ceiling`, and no tool runs.
  - The policy in the setting `sleipnir.policy.default` holds for it, as it was when the run was made. Without that setting the create is `409 policy_required`.
- **A policy in a create is refused** with `policy_unsupported`, and never passed over. Every tool call of a person's run is a question to them, until the service can take a policy.
- **Limits only go down.** One above that of the service is refused.
- **The text of a run stands in the log and nowhere else**: in no column and no line of the service. Text that is still arriving goes through the queue sealed, and no stream keeps it. Each run has a key of its own, which the key service seals. Whoever has only the object store reads nothing.
- **What breaks off is finished.** The same request sent again goes on with the run that it made. A create that nobody repeats is removed after an hour, and a removal is carried on every 10 minutes.

### Follow a run

The stream sends server-sent events. An `entry` has its number in the log as its id, so a browser that lost the connection goes on where it was. What it sends comes from the log alone, so a client that comes late gets everything.

An event `ask` holds a question that waits for an answer.

An event `delta` holds text that the model is still writing: `{"type":"delta","answer":7,"text":"..."}`. It has no id, because it is not in the log. Put the parts with the same `answer` together. Drop them when the entry `assistant` or `end` comes, or a part with another `answer`: then the call was made again. A client that came in the middle of an answer gets no parts of it, only the entry. What the model thinks and what it gives to a tool are not sent before their entry.

An event `gap` ends the stream: `{"type":"gap","after":12}`. Ask again with that number. It comes when the client took longer than 30 seconds for one event, when another worker took the run, when the service ends, and after 10 minutes, so that a client shows its token again. A slow client never holds up the run.

### The workers

- **Any number of copies can run.** Each takes the runs that wait, up to `sleipnir.work.max_runs`. It hears of a new run at once, and looks by itself every 10 seconds, so a lost message costs no more than that.
- **A run has one holder**, by a lease of 30 seconds in the cache. When a worker dies, another one goes on with its runs after that time. When two believe that they hold one run, the log refuses the second, and it stops.
- **Other services learn of a run by events on the queue**: `odin.sleipnir.run.ended` with `state` (`done`, `failed` or `stopped`), the `cause`, `owner_kind`, `owner_id` and the `origin_id` if there is one, `odin.sleipnir.question.opened` with `kind` (`call` or `question`), and `odin.sleipnir.question.closed` with `how` (`answered`, `ended` or `timeout`). They hold ids and no text. While the queue is away they wait, and an event that comes twice has the same id.
- **A run that waits for a person holds no worker.** The answer gives it to the next free one.
- **A stop reaches the holder at once**, by the same message that names a new run. Should the message get lost, the holder finds it within 2 seconds.
- **A worker that is stopped gives its runs back**, and the next one goes on at once.

| Away | What happens |
|---|---|
| The object store | No entry can be written, so no tool starts. The holder tries for 5 minutes and then gives the run up. Another try follows a minute later |
| The cache | A worker keeps its runs and takes no new one |
| The queue | A run starts up to 10 seconds later |
| The database | Runs go on. **A call that must not run twice is not run**, because nobody can note that it starts. It closes with an error that the model sees. Calls that only read go on |

### What a run may do in Odin

A run works on after the token of its user has ended. So each run gets a credential of its own from Heimdall, which acts for that user. It can ask a model (`huginn.call`) and send spans (`saga.ingest`), and nothing else.

- **The user gives it, by sending something.** A create, a message and an answer carry the user's token, and with it the service asks Heimdall for a credential for that one run. A key of the installation that names a user has no such token, so it cannot make a run.
- **It lasts 60 minutes, and the worker renews it while the run works.** Heimdall refuses that 24 hours after the user last sent something.
- **A run whose credential has ended waits**, with the cause `credential`. The next message or answer opens it again.
- **It is stored sealed**, and only a worker can open it. It is ended a minute after the run has ended, and at once when the run is deleted.
- **Each call of a model names the run** as `odin-tag-run` and `odin-session-id`, and the span to which it belongs in `odin-trace-id` and `odin-parent-id`.

### The spans of a run

A worker tells [Saga](https://github.com/iRavenIO/saga) what a run did: one span of the kind `agent` for the run, one `step` for each turn and one `tool` for each call. They hold names, times, ids and how it ended, and no text of the run.

- **They come from the log alone**, their ids too. So a run that another worker takes over keeps its trace, and a span that is sent twice is one.
- **A run that goes on after its end or after an answer begins a new trace.** Its first span names the one before in `odin_link`, as `<trace>/<span>`.
- **A run never waits for Saga.** Spans that cannot be sent are dropped. `/metrics` counts them as `sleipnir_spans_dropped_total`, and a line of the log names the run (`run.spans_dropped`). That also happens in an installation without Saga, and with a key that lacks `run:saga.ingest`.

### When a user is deleted

The service hears that from Heimdall. It stops the runs of that user that are at work, and removes all of them with their rows and their logs. While a store is away it tries again.

### After a backup was put back

The database keeps, for each run, how far its log had come before a call that must not run twice. So the service sees by itself when the object store alone was put back to an older copy. When the database was put back too, nothing can see it, and you have to say so before the workers start:

```sh
sleipnir restored --before now
```

A run whose newest entry is older than that time then ends with `older_copy`, and none of its calls runs. A message to it goes on all the same.

### Start it

It needs the stores of Odin and reads from the environment: `ODIN_NAME`, `ODIN_BASE_URL`, `ODIN_TENANT_ID`, `ODIN_SLEIPNIR_DB_URL`, `ODIN_CACHE_URL`, `ODIN_QUEUE_URL`, `ODIN_KEYSERVICE_URL` and `ODIN_KEYSERVICE_ROLE`. Run `sleipnir migrate` first, and again with each new version. Requests come in at port 8080. Port 8081 is for the installation: `/readyz`, `/healthz` and `/metrics`.

An administrator then chooses a model in Odin's settings and gives the service its key. Until then a create is refused with `not_ready`.

| Setting | Holds | Without it |
|---|---|---|
| `sleipnir.model.name`, `.door`, `.window` | the model, its interface, and how many tokens it can hold | no run is made |
| `sleipnir.runs.key` | the key of the service at Heimdall, sealed: a key of the installation that belongs to a key client and has the scopes `heimdall.run.issue` and `run:huginn.call`, and `run:saga.ingest` for the spans. For runs of clients it also needs `huginn.call`, `huginn.ceiling.run` and `saga.ingest` | no run is made |
| `sleipnir.policy.default` | the policy of every run of a client, as JSON of at most 2,000 characters, in the form that `--policy` reads | no client can start a run |
| `sleipnir.work.max_runs` | how many runs one copy of the worker holds | 200 |
| `sleipnir.tools.servers` | the MCP servers that a run may name, each with its address | a run has no tool but the built-in ones |
| `sleipnir.origin.clients` | the programs that may name an origin: the id of the client of each key, with a short name for the program. Each name has origins of its own | no create may name an origin |
| `sleipnir.limits.turns`, `.minutes`, `.model_calls` | the most that a run can have | 50, 30 and 300 |

## From the log to a request

`loop.Messages` builds the next request from the log and the blobs that it names, and from nothing else. The order never changes during a run: the tools, Sleipnir's own system text, the texts of the caller, the messages. A provider keeps the start of a request that it has seen before, so a new entry only adds at the end. Three kinds of entries change what stands before: `retry`, `withhold` and `compact`. They also take away the signed thinking that was bound to the old form.

The files in `loop/testdata` show logs and the requests they give. `go test ./loop -update` writes them again.

## The way to a model

A door sends a request to a model and reads the answer as a stream. An answer is whole or it is an error: when a stream breaks, nothing of it is used.

| Door | In Go | What goes back to the provider |
|---|---|---|
| `anthropic_messages` | `door.NewMessages` | The thinking, unchanged and in its place |
| `openai_responses` | `door.NewResponses` | Every item of an answer, unchanged. Each request says `store: false` |
| `openai_chat` | `door.NewChat` | The texts and the calls. This door has no thinking |

| Why the answer ended | `anthropic_messages` | `openai_responses` | `openai_chat` | May its tool calls run? |
|---|---|---|---|---|
| `tools` | `tool_use` | completed, with a call | `tool_calls` | Yes |
| `done` | `end_turn`, `stop_sequence` | completed | `stop` | It has none |
| `length` | `max_tokens`, `server_timeout` | `max_output_tokens`, `reasoning_deadline_exceeded` | `length` | No |
| `window` | `model_context_window_exceeded` | | | No |
| `paused` | `pause_turn` | | | No |
| `refused` | `refusal` | `content_filter`, or a refusal in the text | `content_filter`, or a refusal | No |
| `invalid` | `schema_enforcement_failed` | | `function_call` | No |

A cause that this program does not know, or one that contradicts the answer, is `invalid` too.

An answer may have at most 64 MiB as it comes over the wire. Its texts, calls and thinking must fit into one line of the log, which has at most 16 MiB. The log names the bytes of the wire as a blob.

For tests there are two stand-ins. `door/fake` is a scripted model in Go. `door/standin` is a scripted provider over HTTP that speaks the three doors and refuses what the real ones refuse. In a test build the doors reach only `127.0.0.1` and `::1`, so no test calls a real model.

## A turn

`loop.Start` begins a run. `Run.Go` asks the model, runs the tools that it names and gives the results back, until the run ends.

A tool says what it does to the world. That decides what happens to a call:

| Class | What it means | Beside others | When its result is lost |
|---|---|---|---|
| `read` | It changes nothing | Up to 8 at once | One more try, then `error` |
| `repeat` | It changes something, and the same call twice does what one call does | Alone | One more try under the same name, then `unknown` |
| `once` | Everything else | Alone | It is never run again. The outcome is `unknown`, and the model is told so |

Each call has a name of its own, `<run>/<number of its entry>`. A `tool_start` stands in the log before a tool runs. Before a `repeat` or a `once` call, a keeper outside the log is told its number too. If it cannot be told, the tool does not run.

A message for a run waits in its inbox as `{"kind":"user","body":{"text":"hello"}}`. The loop takes it before the next question to the model, never between a question and its answer.

## What a run may do

`Config.Policy` says what a run may do. The caller gives it as a Go struct, already merged and checked. Its zero value allows no model, and no tool without a question.

The policy decides about each call by the name of the tool, in this order:

| Rule | Key | What happens |
|---|---|---|
| Deny | `agent.tools.deny`, or a tool of a server that `agent.mcp.allow` does not name | The call does not run |
| Ask | `agent.tools.ask` | The person is asked |
| Allow | `agent.tools.allow` | The call runs |
| No rule | | The person is asked. Without a person the call does not run |

`mcp__<server>__*` names all tools of one server. No rule looks at the text of an argument. The run's own tools `read_result` and `ask` need no rule, but a rule can deny them.

| Key | What it does |
|---|---|
| `agent.model.allow` | The models that a run may ask. With any other the run ends with the cause `policy` |
| `agent.limits.turns`, `.minutes`, `.model_calls` | Of these and the limits of the caller the lower one holds |
| `agent.limits.inner_calls` | How many calls one call can make: 200 unless it says otherwise |
| `agent.script` | Whether the model may run a program that calls the tools. `false`, the default, is the stricter value |
| `agent.subagents.depth` | 1, the default, lets a run have subagents. 2, the most, lets those have some too |
| `agent.subagents.max` | How many subagents work at once below one run: 4, which is also the most, unless it says less |
| `agent.ask.timeout_minutes`, `agent.ask.max` | How long a question waits, and how many a run may ask: 60 and 20 |
| `agent.fetch.allow` | The hosts with paths that `fetch` may read without a question |
| `agent.tainted` | What becomes of outward calls once text from outside has entered the run: `ask` (the default), `deny` or `allow` |
| `agent.paths.deny` | Patterns of paths that can be neither read nor written |
| `agent.paths.readonly` | Patterns of paths that cannot be written |
| `agent.paths.stranger` | Patterns of paths that hold what a stranger wrote. Reading one marks the run, and `**` marks it from its first entry |
| `agent.mcp.read` | Whole names of MCP tools that change nothing. Every other MCP tool counts as one that can change something and is never sent twice |

The policy is not kept in the log. Whoever takes a run up gives it anew, and a rule that denies wins over a yes in the log. With `ResumeOptions.Anew` no yes in the log counts at all; that is for a log that lies where others can write.

### Points of the program that holds the run

Some rules are no list of names: run the tests when files were changed, or change nothing at night. So the program that holds the run can have a say at three points. With the command it is the parent, by `--host-points` ([the form of the lines](docs/events.md#points-of-the-parent)). In Go they are the interfaces of `loop.Points`.

- **Before a tool** it lets the policy decide alone, wants a question to the person, or denies the call.
- **After a tool** it can put another text in the place of a result, for example without a secret. Nothing of the first text is written, neither in the log nor in a blob.
- **Before the end** it can send the model on with a message, three times at most for each message of the person. The limits of the run hold.

A point is only ever stricter than the policy. It cannot allow what the policy denies, lift a question, or change the arguments of a call. If no answer comes in 30 seconds, the call is denied, the result is withheld, or the run ends.

### A question to the person

A question is an `ask` entry: an id, the tool, one sentence about what the call will touch, and the arguments. A tool with a method `Touches` writes that sentence itself. While the run waits, none of its calls is in flight, and the wait is no running time.

`Config.Asker` is told of each question; the library shows nothing itself. The answer comes through the inbox:

```json
{"kind":"answer","body":{"ask":"sla_...","verdict":"yes","by":"person","words":"Only this once."}}
```

| Answer | What it means |
|---|---|
| `yes` | This call runs |
| `yes_for_this_run` | This call runs, and so does every later one of the same tool in this run |
| `no` | The call is denied. The model reads the words, if there are any |

The first answer counts, and a later one is written as ignored. The program itself says `no` by `timeout` when nobody answers in time, by `limit` after the last question that the run may ask, and by `nobody` when no person is there.

`Run.Look` makes the run see an answer at once. Without it the run looks every ten seconds.

With the tool `ask` the model asks the person a question of content, such as which folder is meant. It gives no permission for anything, but it counts as a question.

### Text from outside

No check makes a model deaf to a text that it reads. A page can hold an instruction, and the model may obey it. Sleipnir holds what the program can hold: once text from outside has entered a run, nothing leaves the run without a question.

- The first result of `fetch` or of an MCP tool, or a file of a stranger, writes a `mark` entry. It stands in the log before the model reads that result, also after a crash.
- From then on `agent.tainted` decides about each call of `fetch` and of every MCP tool, also one that only reads, because an address can carry a secret out. With `ask` the person is asked, and without a person the call is denied. The question warns the person.
- A `yes_for_this_run` from before the mark does not hold after it. One for `fetch` holds for one host, and one for an MCP tool for that tool.

The calls of one answer are decided together: the model wrote them before it read any of their results. Other tools of the caller are not held back by the mark.

### Pages

`fetch.Tool.Own` is the base address of your installation of Odin. With it the tool refuses each address below `/dagr/in/`, where events come in, so that a run cannot start itself again. It compares the name of the host, so another name or the IP address of the same installation is not seen.

`tool/fetch` reads one page with a GET and gives its text, at most 5 MiB and within 30 seconds. It sends no cookie and no key. It follows a redirect only to the same page, such as from `http` to `https`; any other address goes back to the model, because the policy has to decide about it.

`tool/dial` makes the connection. It resolves a name once and connects to the address that it has checked. It refuses private, local and metadata addresses in IPv4 and IPv6, and addresses that are written as a number in another form. It uses no proxy.

## A call that makes other calls

A tool can have the effect class `outer`. Such a tool does nothing itself and makes other calls, as a script does (see "A script of the model").

- **An inner call goes the whole way of any other:** the policy, a question to the person, the effect class, the mark and the log.
- **Its `tool_start` names the outer call** with `in`, its own place among the inner calls with `nth`, and holds its arguments. Only inner calls of the class `read` are open side by side. The reader refuses a log in which a number is missing, any other inner call is open beside one, or an outer call ends first.
- **Its result goes to the outer tool** and never into a request.
- **After a crash the outer call runs again from its beginning.** Inner calls that are over give what the log holds. One of the class `once` that was in flight gives `unknown`. If the outer call now makes another inner call than before, it ends with `unknown`.
- **Only a tool of this module can be an outer one.** An inner call cannot be an outer one too, nor the tool `script`, `agent` or `hand_in`, and its arguments have at most 1 MiB.

### A script of the model

A model that needs forty files asks forty times, and every result stays in its context. With the tool `script` it writes the loop once, and only what the program prints comes back. The tool is there only if `agent.script` is `true`.

```python
for i, r in enumerate(together([("read", {"path": p}) for p in ["a.txt", "b.txt"]])):
    if r.ok and "needle" in r.text:
        print(i)
```

- **The language is Starlark.** It looks like Python and has no file, no network, no clock and no random number, so after a crash the same program makes the same calls.
- **A tool is a function** with named arguments: `read(path="a")`. `call("its-name", ...)` reaches a tool whose name is no identifier. `together([...])` makes several calls, and those that only read run side by side.
- **A result has `ok`, `text` and `unknown`.** A call that fails does not end the program.
- **Each call has its own rule,** its own question and its own place in the log, as above. The tool `script` itself needs no rule besides `agent.script`, and a rule can still take it away.
- **The program runs in a child process:** the same executable, with an empty environment and two pipes. It is stopped over 256 MiB of memory, because Starlark cannot bound that. The child looks at its memory itself, and on Linux the run looks too.
- **Other limits:** a million steps, 64 KiB of source, 4 MiB of output, and the running time of the run.

In Go the tool is `script.New`, and the main function of the program has to begin with `script.Child()`.

The same task with and without the tool, with a model that plays a script: find which of 40 files of 3.7 KB hold a word.

| | Requests | Characters of all messages sent |
|---|---|---|
| One call for each file | 41 | 3,185,233 |
| One program | 2 | 549 |

A real model writes longer programs and may ask for several files at once. For two or three calls a program does not pay.

`go.starlark.net` (BSD-3-Clause) is the interpreter in Go, from the authors of Bazel, where the language comes from. It is a dependency because a language of our own would be one that no model knows.

## A subagent

With the tool `agent` a model gives a part of its work to another run with a fresh context. It names a task, and the tools that the subagent gets if that is not all of them. The last answer of the subagent is the result. In Go the tool is there if `Config.Subs` can open the log of a subagent. The command keeps those logs beside that of the run.

- **A subagent is a run with a log of its own.** Its id comes from the id of the run above it and the number of the `tool_start` that asked for it. So the same call after a crash finds the same subagent and goes on with it.
- **The call needs a rule or a yes,** as with any tool. `agent.tools.deny` takes the tool away.
- **The rules are the same** for each call that a subagent makes. But it asks nobody: what would need a yes is denied, and the result says that the run above can make the call.
- **The limits are those of the whole tree.** Model calls and running time are taken from the first run. Turns are each run's own.
- **The mark goes both ways.** A subagent of a marked run begins with a mark, and the result of a marked subagent marks the run that reads it.
- **A stop or an interrupt ends every subagent at work.** When the program stops in order or the computer has slept, the call stays open, and the run goes on with the same subagent later.
- **Work in a subagent counts as progress,** so crashes during its long work do not end the run above with `resume_loop`.

Subagents that work at once share the folder. Nothing keeps two of them from changing the same file, so the tasks have to be apart. `sleipnir undo` puts back the files of one log, and each subagent has its own.

## Files

`tool/files` gives a run six tools: `read`, `list`, `find` and `search` only read, `write` and `edit` change a file. `files.Open` opens the folder once, when the run starts, and no argument of a tool can change it. Further folders that the run can only read have a name, such as `@docs`.

- **No path leads out.** A link, a `..` or a file that is swapped during a call ends in an error.
- **Rules about paths hold for the place that a path leads to**, after its links are followed. A pattern such as `secrets` holds for everything below it too, `**/.env` for every `.env`. The case of letters does not count.
- **A write is done in one step**, so a file is never half written. Before it begins, the log holds the SHA-256 of the old and of the new content. After a crash the tool compares: if the file is the new one, the call is done; if it is the old one, it is written; if it is neither, the outcome is `unknown`.

The old content of each file is kept as a blob beside the log. To put the files of a run back, end the run and call:

```bash
sleipnir undo --root <folder> --log <folder of the logs>/<run>.jsonl
```

A file that somebody else has changed since stays as it is, and the command says so. Folders that the run made stay too. Only what `write` and `edit` did can be put back.

## A long run

The window of a model is the number of tokens that it can hold at once. `Create.Window` names it. Without it a run is never made shorter; the smallest that a run takes is 32,000.

**A long result is cut once, when it is written.** Over 16 KiB, the whole goes into a blob, and the first 4 KiB and the last 2 KiB stay in the request. Each run has the tool `read_result`, with which the model reads the rest in parts of up to 15 KiB. It reads only what the log of its own run names, and nothing that a guard has withheld.

**When the window gets full, the model writes a summary.** That happens when a request passes the window less a reserve. The reserve is 15 percent, at least 16,000 tokens, and more if `MaxTokens` needs it. The tokens up to the last answer are those that the provider counted. What came since counts as one token for three bytes.

A `compact` entry holds the summary. After it a request begins with three parts:

1. **The kept list.** The program makes it from the log and never from the summary: the task, the later messages of the person, the questions with their answers, the calls that were denied or whose outcome is unknown, the newest 200 paths of files that the run wrote, the references of the newest 100 long results, and what is used of the limits. It has at most 30,000 tokens. What has no room gives way from the end of this list, but never the task. A task over 8 KiB stands there with its start and its end.
2. **The summary**, under a heading that calls it data. Each of its lines begins with `| `, so no line of it can pass for a message of the person.
3. **The newest entries**, up to 15,000 tokens, word for word.

In a window under 106,000 tokens these parts are smaller. The log itself keeps everything.

The summary costs one model call, which counts against the limit. If the request for it is too long, results are cut, then left out, and then only the messages of the person are given. After two failures the run ends with `context_full`, and a message lets it try again.

### A fresh start with a note

Sometimes the old talk only disturbs. An item `{"kind":"compact","body":{"from":0,"to":0,"summary":"<note>","reset":true}}` in the inbox then begins it anew. The later requests hold the system text, the note and nothing else from before, but for what guards something: denied calls, calls with an unknown outcome, and the mark. The note takes the place of the task. An open question gets a no first. The limits go on, and the log keeps everything.

### Another model

A run can go on with another model, for example when a strong one has made the plan and a cheaper one carries it out. An item `{"kind":"model","body":{"model":"<model>","door":"openai_chat","window":200000}}` in the inbox asks for it. What is missing of `door` and `window` stays as it is. The command has the flags `--model`, `--door` and `--window` for it when it takes up a run; without them the run keeps what it has.

- **Who may:** only the person and the caller, and only for a model that `agent.model.allow` names. Any other one is noted with `ignored`, and the run goes on with the old model.
- **When:** before the next call of the model. Tools that run are finished first.
- **What goes along:** the texts, the calls and the results. Signed thinking and everything else in the form of the old provider stays out.
- **The window** holds at once. If the talk does not fit, the new model first writes a summary of it.
- **The price:** the provider's cache is lost once. The entry `model` says in `tokens` about how large the first request is.

## The end of a run

A run always ends, and its last entry says why. When it ends, every call of the last answer is closed first.

| Result | Cause | When |
|---|---|---|
| `completed` | `done` | The model has finished |
| `stopped` | `turns` | 50 answers since the last message |
| `stopped` | `minutes` | 30 minutes of running time. The time after an end, the wait for a person, a crash and a sleep do not count |
| `stopped` | `model_calls` | 300 calls of the model in the whole run. A call that was lost counts |
| `stopped` | `loop` | The same tool was called five times in a row with the same arguments |
| `stopped` | `ceiling` | The spending limit of the run was reached |
| `stopped` | `ceiling_shared` | A spending limit was reached that the run shares with others, such as that of a team |
| `failed` | `form_not_met` | What the model handed in did not fit the form three times |
| `failed` | `no_ceiling` | The gateway does not hold the run to the spending limit that it was given |
| `stopped` | `person`, `place` | A person, or the place where the run lives, stopped it |
| `failed` | `cut_off` | An answer was cut off, and so were the three that should have gone on from it |
| `failed` | `model_refused`, `model_unavailable` | The model refused to answer, or could not be reached |
| `failed` | `context_full` | The run no longer fits into the model's window |
| `failed` | `resume_loop`, `older_copy` | See "After a crash" |
| `failed` | `policy`, `guard` | The policy or a guard forbids what the run needs |

`place`, `model_unavailable` and `guard` have their names, but nothing gives them yet.

`Create.Limits` can lower the limits and never raise them. They are checked between two steps, and the time and the signals of a person also every ten seconds while a tool or the model works.

A message opens an ended run again. It brings new turns, but no new time and no new model calls.

If an answer was cut off, none of its calls runs, because their arguments may be cut too.

A person stops a run with `{"kind":"signal","body":{"signal":"stop"}}` in its inbox. `interrupt` does the same, but the run goes on at once if a message comes with it. `Run.Look` makes the run look into the inbox right now.

### A run that ends with a form

`Create.Form` is a JSON schema, and the service takes it as `form`. Such a run ends with a value that a program can use, and has two ways out:

- **`hand_in`** takes a value that fits the form. The run ends as `done` with the outcome `form`.
- **`cannot`** takes `reason`, one sentence, and `missing`, a list of what the agent would have needed. The run ends as `done` too, with the outcome `cannot`. It is a result and not a failure.

What holds for them:

- A value that does not fit goes back to the model with its mistakes, each with its path. The third wrong one ends the run as `form_not_met`. An answer without a call counts as a wrong one.
- **Nothing else runs in that turn.** Calls that stand beside a way out are not run, also if the value does not fit, and also after a crash.
- The last entry names the outcome, the digest of the value and how many tries it took. The service gives all three as `result` in `GET /sleipnir/v1/runs/{id}`. A run that ends in another way has no value, and never half of one.
- A message opens such a run again, and then it has to hand in again.
- `Create.Facts` (`facts`) is a JSON that stands before the task, as data.

With `Create.OnlyForm` (`only_form`) the run has no other tool at all, and it is marked from its start as one that has read a stranger's text. Use it for an agent that reads what strangers write while nobody watches.

If the model can hold a JSON schema for its answer, say so with `Create.HoldsSchema`. A run with `OnlyForm` then asks the provider for the answer in that form, and its answer is what it hands in. Sleipnir compares the value with the form all the same. The first entry says which way was taken. The service does not use this yet, because the gateway does not say which models can.

## After a crash

`loop.Resume` takes a run up from its log. It writes a `resume` entry that names what was open, and `Run.Go` goes on from there:

| What the log holds | What happens |
|---|---|
| A question to the model without an answer | It is asked again and counted again |
| A `read` call without an end | It runs again |
| A `repeat` call without an end | It runs again under the same name, so its guard knows it |
| A `once` call without an end | It is not run again. Its outcome is `unknown`, and the model is told to check |
| A question to the person without an answer | The run waits on, and the `Asker` of the new program is told of it |
| A call that never began | The policy decides about it, and then it runs |

The program cannot tell a call that never ended from one whose end was not written, and it does not claim to. A run that is taken up three times at the same step ends as `failed` with the cause `resume_loop`.

### A log from a backup

A copy of a log can be whole and still miss its end. A call that the real run made would then look as if it never began. So the keeper is asked for the highest number that it heard of. If the log is behind it, or the keeper does not know the run, nothing is run: the open calls are closed, and the run ends with the cause `older_copy`. A message that a person sends after that is the yes to go on with the copy.

If nothing at all is left of the log, `loop.Start` refuses to begin the run again under its old id.

If the log and the keeper were put back to an older state together, the program cannot see it; whoever restores must say so with `RestoredBefore`. After a person has accepted an older copy with the keeper's number n, a second older copy of the same run is not seen until the run has passed entry n.

### A computer that slept

When the clock jumps by more than a minute, the process stood still. The calls in flight are cancelled, a `resume` entry with `slept` says for how long, and the run goes on.

## What you need

- Go 1.27.
- `staticcheck`, for `make check`.

## Test

```sh
make check
make test
```

Both need nothing else. `make itest` tries the service on the development stack of Odin. It looks for a clone of [`odin`](https://github.com/iRavenIO/odin) beside this folder, whose stack runs (`odin/dev/up.sh`), and skips the test without one. A workflow of its own feeds the reader with chance input: `go test -run '^$' -fuzz FuzzReader -fuzztime 60s -fuzzminimizetime 1x ./log`, and the same with `FuzzEntry`.

## Part of Odin

Odin is a back end for AI agents that you run yourself. See [odin.iraven.io](https://odin.iraven.io). The charts are in [`asgard`](https://github.com/iRavenIO/asgard).

The parts of Odin have names from the old stories of the North. Sleipnir is the horse of Odin with eight legs.

## Licence

Apache License 2.0. See [LICENSE](LICENSE).
