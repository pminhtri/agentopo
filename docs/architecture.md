# Architecture

This page shows the parts of `agentopo`, how they are layered, and what happens during a session. Terms in *italics* are explained in the [glossary](handbook/glossary.md). For the reasons behind each technology, see [techstack.md](techstack.md).

- [The idea](#the-idea)
- [The big picture](#the-big-picture)
- [Layers of protection](#layers-of-protection)
- [What crosses the boundary](#what-crosses-the-boundary)
- [Life of a session](#life-of-a-session)
- [When something fails](#when-something-fails)
- [Code structure](#code-structure)
- [Files on the host](#files-on-the-host)
- [Platforms](#platforms)

## The idea

An AI agent that works on its own runs commands, installs packages, and edits files. It also reads text written by strangers, which can trick it. `agentopo` therefore does not try to judge what the agent *intends*. It limits what the agent *can reach*.

Three principles decide most design questions:

1. **Isolate.** The agent works in an environment separate from your computer.
2. **Observe from outside.** Activity is recorded where the agent cannot change or stop it.
3. **Free inside, nothing outside.** Inside the sandbox, the agent may do anything, even as *root*. What it must not have is not blocked but left out: a secret that was never copied in cannot be stolen.

## The big picture

There are three zones, and trust decreases from one to the next.

```mermaid
flowchart TB
    subgraph host["Zone 1: your computer (trusted)"]
        user(["You"])
        cli["agentopo<br/>command line and background process"]
        project[("Your project<br/>and secrets")]
        state[("~/.agentopo<br/>logs, results, sessions")]
    end

    subgraph env["Zone 2: Linux environment (managed by agentopo)"]
        engine["Container engine"]
        sentinel["sentinel<br/>records activity"]
        proxy["Egress proxy<br/>and key broker"]
        subgraph box["Zone 3: sandbox (not trusted)"]
            kernel["gVisor kernel"]
            agent["AI agent, its tools,<br/>and a copy of the project"]
        end
    end

    internet(["Allowed hosts, HTTPS only"])

    user --> cli
    cli -->|"starts and stops"| engine
    engine --> box
    project -->|"copy without secrets"| agent
    agent -->|"changed files"| state
    state -->|"after your review"| project
    agent --- kernel
    kernel -->|"trace of files and processes"| sentinel
    sentinel -->|"events"| state
    cli -->|"API key, in memory only"| proxy
    agent -->|"only way out"| proxy
    proxy --> internet
```

| Zone | What is in it | Who controls it |
| :--- | :--- | :--- |
| **1. Your computer** | Your files, your keys, the `agentopo` program, logs, and results | You |
| **2. Linux environment** | The *container engine*, `sentinel`, and the proxies. On Windows, this is a *WSL 2* distro of its own. On Linux, it is the machine itself | `agentopo` |
| **3. Sandbox** | The agent, its tools, and a copy of the project | The agent. Assume that it is hostile |

`agentopo` consists of two programs:

- **`agentopo`** runs on your computer. It is the only program that you call.
- **`sentinel`** is a small Linux program inside `agentopo`. It runs *beside* the sandboxes, never in them. It has two jobs: it records activity, and it serves as the egress proxy.

## Layers of protection

The agent sits in the middle, and every layer around it is a separate obstacle. Each one assumes that those inside it have already failed.

```mermaid
flowchart TB
    subgraph L6["6 · Your review: nothing reaches the project before you apply it"]
        subgraph L5["5 · Outside monitoring: without a record, the sandbox is stopped"]
            subgraph L4["4 · Closed network: the egress proxy is the only way out"]
                subgraph L3["3 · Container limits: CPU, memory, processes, and disk are capped"]
                    subgraph L2["2 · Separate kernel: system calls go to gVisor"]
                        subgraph L1["1 · What is not there: secrets and host files were never copied in"]
                            A(["AI agent, free to do anything here"])
                        end
                    end
                end
            end
        end
    end
    L6 -->|"only what you approve"| P[("Your project")]
```

| Layer | Stops | Details |
| :--- | :--- | :--- |
| 1. What is not there | Reading `.env`, SSH keys, API keys | [Files](handbook/04-boundaries.md#files) |
| 2. Separate kernel | Breaking out through a flaw in the Linux kernel | [Isolation](handbook/03-isolation.md) |
| 3. Container limits | Using up your computer's CPU, memory, or disk | [Isolation](handbook/03-isolation.md#resource-limits) |
| 4. Closed network | Sending data to unknown hosts, attacking your local network | [Network](handbook/04-boundaries.md#network) |
| 5. Outside monitoring | Working unseen, or changing the log | [Activity log](handbook/05-activity-log.md) |
| 6. Your review | Damaging your project, or planting code in it unnoticed | [Changes](handbook/04-boundaries.md#changes) |

With `isolation: container`, layer 2 is missing and layer 5 is reduced. `agentopo` prints a warning in that case.

## What crosses the boundary

Everything that enters or leaves the sandbox takes one of these paths. There is no other.

| What | Direction | How |
| :--- | :--- | :--- |
| Project files | In | A copy, without the files in `fs.deny_read`. No folder of yours is ever *mounted* |
| Changed files | Out | Collected in a result folder. `agentopo apply` copies them after your review |
| Files to look at | Out | `agentopo view` keeps a read-only copy up to date while the sandbox runs. Nothing is read back from it |
| Internet access | Out | Through the session's *egress proxy*, to exactly the hosts in `network.allow_domains` and `network.allow_groups`, or to every public host when the user starts the run with `--allow-all-domains` |
| Model requests | Out | Through the *key broker*, which adds your API key outside the sandbox |
| Activity | Out | One way, from gVisor to `sentinel` to a log on your computer |
| Terminal or SSH | Both | Through the container engine. The sandbox opens no port |

## Life of a session

A *session* is one sandbox with its files, log, and result. This is what `agentopo run` does:

```mermaid
sequenceDiagram
    autonumber
    actor U as You
    participant A as agentopo
    participant P as Egress proxy
    participant M as sentinel
    participant S as Sandbox

    U->>A: agentopo run claude
    A->>U: Ask, if agentopo.yaml weakens the sandbox in a new way
    A->>A: Check agentopo.yaml, the folder, and the API keys
    A->>P: Create a closed network, start the proxy, pass the rules and keys
    A->>S: Create the container and read its limits back
    A->>S: Copy the project in, without withheld files
    A->>M: Announce the sandbox
    M-->>A: Ready to record
    A->>S: Start the agent
    loop While the agent works
        S->>M: Files and processes
        M-->>A: Events for the log
        S->>P: Connections and model requests
        P-->>A: Every decision, before data leaves
    end
    S-->>A: The agent ends
    A->>S: Stop it and collect the changed files
    A-->>U: Summary
    U->>A: agentopo diff, then agentopo apply
    A->>U: Copy the approved changes into the project
```

Two points are worth noting:

- **The order matters.** The agent starts only after the limits were checked and `sentinel` is recording (steps 5 to 9).
- **The project is untouched until the last step.** Even if everything before it goes wrong, your files are as you left them.

`agentopo open` works the same way, but SSH clients enter the sandbox instead of an agent in your terminal. A background process keeps it open until `agentopo stop`.

`agentopo resume` builds a new container, network, and proxy around the files of an earlier session, with all the same checks.

## When something fails

`agentopo` is *fail-closed*: when it cannot guarantee protection, it stops instead of continuing without it.

| Event | Reaction |
| :--- | :--- |
| The engine ignored a limit, uses another runtime than requested, or adds something such as a host folder | The agent does not start |
| gVisor or `sentinel` is not available | The agent does not start. There is no silent change to a weaker mode |
| Monitoring stops during a session and does not recover within seconds | The sandbox is ended, its changes are collected, and the log shows a gap |
| The proxy stops | The sandbox is offline, because it has no other way out |
| `agentopo` itself is killed | The sandbox stops by itself after a short time. `agentopo resume` continues it, and `agentopo stop` saves its changes |
| Changes cannot be saved, for example because the disk is full | The sandbox is kept, so nothing is lost |
| Applying changes fails halfway | All files get their previous content back |

## Code structure

Each package belongs to a layer and uses only packages below it. This keeps rules in one place: whatever calls `sandbox`, be it the command line or the background process, gets the same checks.

```mermaid
flowchart TB
    subgraph L1["Programs"]
        cmdA["cmd/agentopo"]
        cmdS["cmd/sentinel"]
    end
    subgraph L2["Interface: talks to the user"]
        cli
        daemon
    end
    subgraph L3["Coordination: runs a session from start to end"]
        sandbox
    end
    subgraph L4["Capabilities: one job each"]
        linuxenv
        oci["runtime/oci"]
        workspace
        sentinel
        gateway
        agent
        provider
        hostgroup
    end
    subgraph L5["Building blocks"]
        runtime
        audit
        egress
        catalog
        textdiff
    end
    subgraph L6["Foundation"]
        config
        pathrule
    end

    cmdA --> cli
    cmdS --> sentinel
    cli --> daemon
    cli --> sandbox
    cli --> textdiff
    daemon --> sandbox
    daemon --> gateway
    sandbox --> linuxenv
    sandbox --> oci
    sandbox --> workspace
    sandbox --> gateway
    sandbox --> agent
    sandbox --> provider
    sandbox --> hostgroup
    linuxenv --> sentinel
    linuxenv --> workspace
    oci --> runtime
    workspace --> runtime
    sentinel --> audit
    sentinel --> egress
    agent --> catalog
    provider --> catalog
    provider --> egress
    hostgroup --> catalog
    hostgroup --> egress
    runtime --> config
    config --> pathrule
```

The diagram leaves out some direct uses of lower layers, such as `sandbox` using `config`.

| Package | Responsibility |
| :--- | :--- |
| `cli` | Commands, questions, and output. No security decisions |
| `daemon` | The background process that keeps `agentopo open` sandboxes running, and the private socket that controls it |
| `sandbox` | The whole life of a session: order of steps, monitoring, collecting, resuming, cleanup |
| `linuxenv` | Installs and starts the Linux environment (`agentopo setup`) |
| `runtime/oci` | Drives Docker and Podman. Differences between them are data, not branches in the code |
| `runtime` | Types that every kind of sandbox shares, such as limits and session IDs |
| `workspace` | Copies the project in, collects changes, and applies them |
| `sentinel` | Turns gVisor's trace into events, and runs the proxy |
| `egress` | Decides which connections are allowed, and adds API keys to model requests |
| `gateway` | SSH keys and the local port of each project |
| `agent`, `provider` | Read the descriptions of agents and model providers |
| `hostgroup` | Names the hosts of common tasks, such as `npm` |
| `catalog` | Reads a folder with one YAML file for each name |
| `audit` | Event types, strict decoding, and storage of logs |
| `textdiff` | Compares two texts |
| `config` | Format and validation of `agentopo.yaml` |
| `pathrule` | Patterns such as `**/.env` |

**Agents and providers are data.** The Go code names no vendor. Each agent and each model provider is a YAML file in a catalog, and you can add your own in `~/.agentopo/`. A project cannot, because install commands run outside the sandbox, and whoever pairs a key with a host decides where the key goes.

## Files on the host

Everything is below `~/.agentopo`, readable only by you.

| Folder | Content |
| :--- | :--- |
| `audit/<session>/` | The activity log, `events.jsonl` |
| `results/<session>/` | Changed files, `changes.json`, and previous versions of files that `apply` replaced |
| `views/<session>/` | Read-only copy of a running sandbox's files, for `agentopo view` |
| `sessions/<session>/` | What `resume` needs: settings and checksums. Names of providers, never keys |
| `approvals/` | What you have accepted from each project's `agentopo.yaml` |
| `connections/<project>/` | SSH keys and port of a project, for `agentopo open` |
| `daemon/` | Socket and log of the background process |
| `environment/` | The WSL distro on Windows, and downloads |
| `agents/`, `providers/`, `host-groups/` | Your own descriptions, if you add any |

The files *inside* a sandbox live in two *volumes* of the container engine, one for the project and one for the agent's home directory. `agentopo rm` deletes them.

## Platforms

| Computer | Linux environment | State |
| :--- | :--- | :--- |
| **Windows** | A WSL 2 distro named `agentopo`, which `agentopo setup` creates. Other distros are left alone | Supported |
| **Linux** | The machine's own Docker Engine, to which `setup` adds gVisor and `sentinel` | Supported |
| **macOS** | None yet, so only `isolation: container` with Docker or Podman | No gVisor, reduced monitoring |

On Windows, the agent runs in gVisor *inside* the distro. The distro alone would not be a boundary: all WSL distros share one kernel, and root in a distro can mount the Windows drives.
