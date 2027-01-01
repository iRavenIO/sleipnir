# The lines of `sleipnir run`

`sleipnir run` writes one JSON object on each line of its output. The member `type` says what a line is. A reader leaves out a line whose type it does not know.

| Type | When it comes | Members |
|---|---|---|
| `entry` | With `--events`, for each entry that this start of the program writes to the log | `entry`: the line of the log as it is, with its number in `seq` |
| `ask` | With `--events` or `--input json`, when a question waits | `ask` (its id), `tool`, `touches` (one sentence about the call), `args` (the arguments, as text), `until` (when the answer becomes no) |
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
| `is_error` | `false` only if the run has completed its work |
| `permission_denials` | The calls that did not run because a rule or a person said no: `entry`, `tool`, `args` |
| `cause` | Why the run ended, as in the entry `end`. It is `unfinished` if only the program stopped and the run can go on |
| `sentence` | The same for people |
| `run` | The id of the run |

If the command is wrong, nothing begins, the exit code is 2 and there is no such line.

## The input

With `--input json` each line of the input is one item:

```json
{"type":"message","text":"Look at the tests too."}
{"type":"answer","ask":"sla_01KDHZY0V0000000000000000B","answer":"yes"}
{"type":"answer","ask":"sla_01KDHZY0V0000000000000000B","answer":"no","words":"Not in that folder."}
{"type":"interrupt"}
{"type":"stop"}
```

- `answer` is `yes`, `yes_for_this_run` or `no`. To answer a question of the model itself, send `yes` with the text in `words`.
- `interrupt` ends the step in flight, and the run waits for a message. `stop` ends the run.
- When the input ends, nobody can answer any more: each question gets a no, and a run that waits for a message stops.
