# 5. Activity log

`agentopo` records which files an agent opens, which programs it starts, and where it tries to connect. This chapter shows how to read the log, how it is made, and how far you can trust it. A [reference](#reference) of all fields is at the end.

## Read it

```bash
agentopo events <id>               # Everything
agentopo events <id> --sensitive   # Only attempts to open withheld files
agentopo events <id> --network     # Only connections
```

A log may look like this:

```text
TIME          ACTION   RESULT     PROCESS  DETAILS
09:00:04.125  read     not_found  cat      /workspace/.env  [sensitive: **/.env]
09:00:05.010  connect  denied              hostile.test:443  (domain not allowed)
```

The agent tried to read `.env`, which was never copied into the sandbox, and then to reach a host that is not allowed. Neither worked. But both are a good reason to look closely at what this agent has read before.

The filters always show missing records too, because a gap could hide exactly what you are looking for.

## How it is made

```mermaid
flowchart LR
    agent["Agent and<br/>its programs"] -->|"system calls"| kernel["gVisor"]
    kernel -->|"trace"| sentinel["sentinel"]
    sentinel -->|"events"| host["agentopo"]
    proxy["Egress proxy"] -->|"connections"| host
    host --> file[("events.jsonl")]
    subgraph box["Sandbox"]
        agent
        kernel
    end
```

**The recorder is outside the sandbox.** A recorder next to the agent could be stopped by it, or its log changed. [sentinel](glossary.md#sentinel) gets its information from gVisor, the agent's own kernel, so it also sees programs that the agent starts indirectly.

**No recording, no agent.** The agent starts only when `sentinel` is ready. If recording stops and does not come back within seconds, the sandbox is ended.

**The log stays readable.** Programs open thousands of files. Repeated accesses are merged into one entry with a count, and reading system libraries is summarized. Attempts to open withheld files are never merged across files.

## How far to trust it

| You can rely on | Because |
| :--- | :--- |
| The agent cannot switch recording off | It happens outside the sandbox |
| Missing records are shown | Lost events appear as `audit.gap` |
| `file.change` shows what really changed | `agentopo` compares the files itself after the sandbox has stopped |

| You cannot rely on | Because |
| :--- | :--- |
| Every path being true | A hostile program can change the name of a file at the very moment it opens it |
| Seeing how much was read | The log shows that a file was opened, not how many bytes were read |
| Paths of renamed and deleted files | gVisor does not report them. The event is there, marked with `path_unknown` |
| Names of processes | A program can choose its own name |

The log is for **understanding** what happened. Protection comes from what the agent cannot reach.

The log contains no file contents, no prompts, and no arguments of commands, because these could be secrets.

## Reference

Each session has a file `~/.agentopo/audit/<id>/events.jsonl` with one [JSON](glossary.md#json-lines) object per line.

### Fields of every event

| Field | Meaning |
| :--- | :--- |
| `v` | Version of the format, currently `1` |
| `session` | Session ID |
| `seq` | Position in the file, without gaps |
| `src_seq` | Number given by `sentinel`. Missing on events of the host |
| `time` | When it first happened, in UTC |
| `kind` | One of the kinds below |

### Kinds

| `kind` | Meaning | Fields |
| :--- | :--- | :--- |
| `session.start` | A run begins | `agent`, `image`, `isolation`, `coverage` |
| `process.exec` | A program was started | `pid`, `ppid`, `exe` |
| `file.access` | A file was opened, renamed, or deleted, or an attempt failed | `op`, `path` or `path_unknown`, `zone`, `outcome`, `pid`, `process`, `count`, `last_time`, `sensitive`, `rule` |
| `net.connect` | A connection or model request | `host`, `port`, `outcome`, `detail`, `count`, `last_time` |
| `file.change` | A file differs from what the sandbox received | `path`, `change`, `size_before`, `size_after` |
| `audit.gap` | Records are missing | `reason`, and `lost` if the number is known |
| `session.end` | A run is over | `exit_code`, `duration_ms`, `result` |

A session that was resumed has several `session.start` and `session.end` events.

### Values

| Field | Values |
| :--- | :--- |
| `coverage` | `full` with gVisor, `reduced` with plain containers |
| `op` | `read`, `write`, `open` (it is unknown which of the two), `delete`, `rename` |
| `zone` | `workspace`, `home`, `temp`, `system`, or `unknown` |
| `outcome` | `ok`, `not_found`, `denied`, `error` |
| `change` | `created`, `modified`, `deleted` |
| `result` | `success`, `failure` (exit code other than 0), `error` (`agentopo` had to step in) |
| `sensitive` | `true` when the path matches `fs.deny_read`. `rule` is the pattern |
| `path_raw` | The path in Base64, when it is not valid text |

### Reasons for gaps

| `reason` | Meaning |
| :--- | :--- |
| `buffer_full` | More events than could be passed on. Those about withheld files are kept longest |
| `source_dropped` | gVisor discarded events |
| `source_error` | gVisor sent something unexpected |
| `sequence` | Numbers were missing |
| `size_limit` | The log reached its maximum size |
| `monitor_lost` | Contact with `sentinel` was lost, or `agentopo` was killed |
| `proxy_lost` | The egress proxy stopped early |
| `sandbox_died` | The sandbox disappeared, usually because of a resource limit |

### Example

```json
{"v":1,"session":"9f2c41ab","seq":1,"time":"2026-01-15T09:00:00.000Z","kind":"session.start","agent":"example-agent","image":"agentopo-workbench","isolation":"gvisor","coverage":"full"}
{"v":1,"session":"9f2c41ab","seq":2,"src_seq":1,"time":"2026-01-15T09:00:04.120Z","kind":"process.exec","pid":31,"ppid":12,"exe":"/usr/bin/cat"}
{"v":1,"session":"9f2c41ab","seq":3,"src_seq":2,"time":"2026-01-15T09:00:04.125Z","kind":"file.access","op":"read","path":"/workspace/.env","zone":"workspace","outcome":"not_found","pid":31,"process":"cat","count":1,"last_time":"2026-01-15T09:00:04.125Z","sensitive":true,"rule":"**/.env"}
{"v":1,"session":"9f2c41ab","seq":4,"time":"2026-01-15T09:06:10.000Z","kind":"file.change","path":"/workspace/main.go","change":"modified","size_before":812,"size_after":990}
{"v":1,"session":"9f2c41ab","seq":5,"time":"2026-01-15T09:06:10.050Z","kind":"session.end","exit_code":0,"duration_ms":370050,"result":"success"}
```

New optional fields can appear without a new version. When a field is removed or changes its meaning, `v` increases.

**Next:** [6. Examples and comparison](06-examples.md)
