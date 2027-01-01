# The lines of `sleipnir run`

`sleipnir run` writes one JSON object on each line of its output. The member `type` says what a line is. A reader leaves out a line whose type it does not know.

| Type | When it comes | Members |
|---|---|---|
| `entry` | With `--events`, for each entry that this start of the program writes to the log | `entry`: the line of the log as it is, with its number in `seq` |
| `ask` | With `--events` or `--input json`, when a question waits | `ask` (its id), `tool`, `touches` (one sentence about the call), `args` (the arguments, as text), `until` (when the answer becomes no) |
| `host` | With `--host-tools`, when a tool of the parent is called, and with `--host-points` at each point | `id`, `method`, `call`, `tool`, `args`, see "Calls of the parent" |
| `refused` | With `--input json`, for a line of the input that is no item | `error` |
| `result` | Always, as the last line, once a run is open | See below |

An entry comes after it stands in the log, in the order of the log. Entries that an earlier start has written do not come again; they stand in the log. A question that was open when the program stopped comes again as `ask`. For a question of the model itself `tool` is `ask` and `touches` is the question; there is no `args`.

```json
{"type":"entry","entry":{"v":1,"seq":2,"prev":"<SHA-256>","at":"2027-01-01T10:00:00.000Z","kind":"user","body":{"text":"Go."}}}
{"type":"ask","ask":"sla_01KDHZY0V0000000000000000B","tool":"write","touches":"It calls the tool write.","args":"{\"path\":\"a\"}","until":"2027-01-01T11:00:00Z"}
```

## The last line

| Member | What it is |
|---|---|
| `result` | The text of the last answer of the model |
| `state` | `ended`, `waits` (a question ended the program, see below) or `unfinished` (only the program stopped, and the run can go on) |
| `is_error` | `false` if the run has completed its work or waits for an answer |
| `permission_denials` | The calls that did not run because a rule or a person said no: `entry`, `tool`, `args` |
| `cause` | Why the run ended, as in the entry `end`. If the run has not ended, it is the same as `state` |
| `sentence` | The same for people |
| `run` | The id of the run |
| `question` | Only with the state `waits`: `ask`, `tool`, `touches`, `args` and `until`, as in a line `ask` |

If the command is wrong, nothing begins, the exit code is 2 and there is no such line.

## A question that ends the program

With `--on-ask leave` a question ends the program with the exit code 5, and the run waits without a process. Nothing is read from the input.

```json
{"type":"result","result":"","is_error":false,"permission_denials":[],"cause":"waits","sentence":"The run waits for an answer. Start it again with --run and --answer to go on.","run":"slr_...","state":"waits","question":{"ask":"sla_...","tool":"write","touches":"...","args":"{\"path\":\"a\"}","until":"2027-01-01T11:00:00Z"}}
```

To go on, start the run again with `--run <id>`, the other flags and `--answer <ask>=yes` or `--answer <ask>=no`. `--words <text>` goes to the model with the answer; for a question of the model itself it is the answer.

- A start without `--answer` gives the same question with the same id and calls no model.
- The same answer again changes nothing and is no mistake.
- An id that is not open, another answer, or an answer after `until` is refused with the exit code 2, and nothing changes. After `until` a start without `--answer` goes on with a no.
- The time until the answer is no running time of the run.

## The input

With `--input json` each line of the input is one item:

```json
{"type":"message","text":"Look at the tests too."}
{"type":"reset","note":"The plan is in PLAN.md. Only the tests are left."}
{"type":"model","model":"<model>","door":"openai_chat","window":200000}
{"type":"answer","ask":"sla_01KDHZY0V0000000000000000B","answer":"yes"}
{"type":"answer","ask":"sla_01KDHZY0V0000000000000000B","answer":"no","words":"Not in that folder."}
{"type":"host_answer","id":"h1","outcome":"done","text":"7"}
{"type":"interrupt"}
{"type":"stop"}
```

- `answer` is `yes`, `yes_for_this_run` or `no`. To answer a question of the model itself, send `yes` with the text in `words`.
- `reset` begins the talk anew: from then on the model reads the note and nothing of the earlier talk, but for calls that were denied or whose outcome is not known. An open question gets a no. The limits go on, and the log keeps everything.
- `model` lets the run go on with another model from the next call on. `door` and `window` stay as they are if they are missing. The door is reached at the same `--url` with the same key. A model that `agent.model.allow` does not name changes nothing: the entry `model` then has `"ignored":true`. In a run that has ended the change waits for the next message.
- `interrupt` ends the step in flight, and the run waits for a message. `stop` ends the run.
- When the input ends, nobody can answer any more: each question gets a no, and a run that waits for a message stops.

## Calls of the parent

With `--host-tools` the command asks its parent by a line `host` and waits for the item `host_answer` with the same `id`. Several lines can wait at the same time, and the answers can come in any order.

```json
{"type":"host","id":"h1","method":"tool","call":"slr_01KDHZY0V0000000000000000A/5","tool":"host__count_words","args":{"text":"one two"}}
{"type":"host_answer","id":"h1","outcome":"done","text":"2"}
```

| `method` | What the parent does |
|---|---|
| `tool` | It runs the call. `call` is the name of the call: the same name twice is the same step |
| `outcome` | It runs nothing and says what became of the call with this name. This comes only after a crash, for a tool with `"recover":true` |

| `outcome` of the answer | What it means |
|---|---|
| `done` | The tool has done it. `text` is the result for the model |
| `error` | The call failed and changed nothing. `text` says why |
| `unknown` | Nobody knows what became of it |

- The call stands in the log before the line is written. So a call of the class `once` is never sent a second time.
- If the answer does not come in time, or the input ends before it, the outcome of a `once` or `repeat` call is `unknown`. A call of the class `read` or `repeat` is first sent once more with a new `id`.
- A line of the input that is no JSON may have been an answer. So every call that waits is taken as lost.
- An answer that comes after that is `refused`. The same is true after an interrupt.

## Points of the parent

With `--host-points before_tool,after_tool,before_end`, or some of these three, the command asks its parent there, in the same form. A point that the flag does not name is never asked. The flag does not stand in the log, so each start of the run needs it.

```json
{"type":"host","id":"h1","method":"before_tool","tool":"write","args":{"path":"a"}}
{"type":"host_answer","id":"h1","outcome":"deny","text":"Nothing is written at night."}
{"type":"host","id":"h2","method":"after_tool","call":"slr_01KDHZY0V0000000000000000A/8","tool":"read","args":{"path":"b"},"outcome":"ok","text":"key=1234"}
{"type":"host_answer","id":"h2","outcome":"replace","text":"key=[masked]"}
{"type":"host","id":"h3","method":"before_end","text":"I am done."}
{"type":"host_answer","id":"h3","outcome":"go_on","text":"The tests have not run yet."}
```

| `method` | When | `outcome` of the answer | Without an answer in 30 seconds |
|---|---|---|---|
| `before_tool` | Before each call that the policy does not deny, and before a question to the person | `go`: the policy decides alone. `ask`: the person is asked, also if the policy allows the call. `deny`: the call does not run. `text` is the reason | `deny` |
| `after_tool` | After a call with the outcome `ok` or `error`, before anything of its result is written | `keep`, or `replace` with the new result in `text`. The outcome of the call stays | The result is withheld |
| `before_end` | When the model has finished. `text` is its last answer | `end`, or `go_on` with a message for the model in `text`. After three times for one message of the person nobody is asked | `end` |

The log names what a point did: the text of a denied call, `changed` with `replaced` or `withheld` in `tool_end`, and the entry `go_on`. An answer that was lost, or that does not fit the method, counts as none.
