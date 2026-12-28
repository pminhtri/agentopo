# 2. Threat model

A *threat model* describes what is worth protecting, who might attack it, and what the defence is. This chapter does that for an AI agent on your computer.

## Why agents need a sandbox

A coding agent does more than suggest text. It runs commands, installs packages, and edits files, often for a long time without anyone watching. Without a sandbox, it does so with **your** rights: it can read your SSH keys, your `.env` files, and every other project.

Most agents ask before they run a command. That helps against mistakes, but it is not a security boundary:

- **People stop reading.** After the fiftieth question, everyone clicks *Allow*.
- **A harmless command can do harm.** `npm install` runs scripts written by strangers.
- **The agent can be tricked.** It cannot reliably tell your instructions from text in a file. This is called [prompt injection](glossary.md#prompt-injection).

## Rules or walls

There are two ways to keep an agent from doing something:

```mermaid
flowchart LR
    subgraph rules["Rules: ask the agent to behave"]
        A1["Tricked agent"] --> B1{"Does it follow<br/>the rule?"}
        B1 -->|"not this time"| C1["Your secrets"]
    end
    subgraph walls["Walls: make it impossible"]
        A2["Tricked agent"] --> B2["Looks for secrets"]
        B2 --> C2["Nothing there"]
    end
```

`agentopo` builds walls. It assumes that the agent **will** be tricked one day, and asks: what can it reach then?

This also makes the agent more useful. Inside the walls, it needs no permission for anything. It can use `sudo`, install packages, and break things, because it is only a copy.

## What is protected

| Asset | Example |
| :--- | :--- |
| Secrets | API keys, `.env`, private keys |
| Your computer | Other projects, personal files, the operating system |
| Your network | Router, printers, company servers |
| Your project | Working code, Git history |
| The record | Knowing what really happened |

## Who attacks

Rarely the agent itself, usually somebody who gets text or code in front of it:

- the author of a **repository, issue, or web page** that contains hidden instructions,
- the author of a **package** that your project installs,
- a **project** whose own `agentopo.yaml` tries to weaken the sandbox.

`agentopo` treats everything in the sandbox as hostile, and everything that comes out of it as well: file names, file contents, and even the names of processes in the log.

## Threats and answers

| Threat | Answer | What remains |
| :--- | :--- | :--- |
| Reads secrets in the project | Files in `fs.deny_read` are not copied in. Attempts to open them are recorded | A secret in a file that no pattern matches is copied |
| Steals the API key | The key never enters the sandbox | The agent can spend money with it |
| Deletes or damages files | It has only a copy | Nothing, unless you apply the damage |
| Plants code in the project | You review changes, and risky files are marked | You can overlook something |
| Sends your code away | Only hosts that you allowed are reachable | **An allowed host can receive everything** in the sandbox |
| Attacks your network | There is no route, and the proxy refuses private addresses | |
| Breaks out through the kernel | gVisor stands between the agent and the real kernel | A flaw in gVisor itself |
| Works unseen, or changes the log | Recording happens outside. Without it, the sandbox is stopped | It can make some paths in the log wrong. See [How far to trust it](05-activity-log.md#how-far-to-trust-it) |
| Uses up the computer | Limits for CPU, memory, processes, and disk space | On Linux, an agent can still fill the disk. See [Resource limits](03-isolation.md#resource-limits) |
| A project weakens its own sandbox | It cannot name folders outside itself, define agents, or decide where a key goes | Its `agentopo.yaml` can ask for more hosts, fewer withheld files, a plain container, or no log. `agentopo` shows this and [waits for your consent](04-boundaries.md#settings-of-a-project), so **read before you agree** |

[Chapter 7](07-limits.md) explains the limits in more detail.

**Next:** [3. Isolation](03-isolation.md)
