# agentopo

Local-first security control plane, sandbox orchestrator, and observability toolkit for running untrusted AI agents inside isolated containers.

## Why `agentopo`?

Running AI coding agents directly on your workstation exposes personal files, `.env` secrets, SSH keys, and unrestricted network access. Prompt-level confirmation dialogs are not a hard security boundary.

`agentopo` provides a single local-first workflow to:

- **Isolate execution**: Run any CLI agent (`claude`, `codex`, `aider`, custom scripts, or `bash`), or a desktop app or editor that works through SSH, with full power inside a gVisor sandbox that has its own kernel, or in a plain container.
- **Protect your workspace**: The agent works on a copy without your secret files. Its changes land in a separate folder for you to review.
- **Standardize security & observability** *(in progress)*: Declare filesystem rules, domain allowlists, and resource quotas in a single `agentopo.yaml` file, with unified auditing and Prometheus/Grafana metrics.

## Current Status

`agentopo` is in its **early base-building phase**.

| Area | Status | Notes |
| :--- | :--- | :--- |
| Declarative config (`agentopo.yaml` `v1alpha1`) | **Active** | Strict YAML parsing (`KnownFields`), defaults, and injection validation |
| gVisor sandboxes (`isolation: gvisor`, default) | **Active** | Own kernel per sandbox, `sudo` works inside. Needs `agentopo setup`. Tested on amd64 |
| Plain containers (`isolation: container`) | **Active** | Docker or Podman. Shares the host kernel and is not monitored |
| Sandbox lifecycle CLI (`init`, `run`, `ps`, `stats`, `stop`, `rm`) | **Active** | Interactive TTY, exit-code forwarding, cancellation-safe cleanup |
| Continue a session (`agentopo resume`) | **Active** | Keeps the project files, the login, and the conversation. A sandbox whose `agentopo` process was killed stops by itself, and its work can be saved |
| Resource quotas & container hardening | **Active** | `--cpus`, `--memory`, `--memory-swap`, `--pids-limit`, disk space where the file system supports it, `agentopo.managed=true` ownership check; `no-new-privileges:true` for plain containers. Refuses to run if the engine drops a limit or adds a host folder, device, or network |
| Workspace copy | **Active** | The agent never gets your real folder. Changes are collected in `~/.agentopo/results/<id>` |
| Network isolation (`none`, per-session `--internal` network) | **Active** | Blocks the internet, other sandboxes, and the engine's machine. Needs an engine that supports networks without a gateway (tested with Docker 29 and Podman 6.2) |
| Consent for weaker settings | **Active** | `agentopo.yaml` can make its sandbox stricter, but `agentopo` asks you before the file weakens it. Scripts need `--trust-config` |
| Hidden files (`fs.deny_read`) | **Active** | Matching files never enter the sandbox |
| Egress domain proxy (`network.allow_domains`, `network.allow_groups`) | **Active** | HTTPS on port 443 to exact names or ready-made groups such as `npm`. Every connection is recorded. Only you can open every host, for one run |
| Agents by name (`agentopo run claude`) | **Active** | Installs Claude Code, Codex, Gemini CLI, or aider in the sandbox's image. Others can be added without code changes |
| Hidden API keys (`credentials`) | **Active** | The agent uses the model without ever seeing the key. Tested with Claude Code, Codex, Gemini CLI, and aider; other providers can be added without code changes |
| SSH access for desktop apps and editors (`agentopo open`) | **Active** | Reachable only from this machine, with a key for each project. Tested with OpenSSH clients on Windows and Linux, and with Claude Desktop on Windows |
| Sandboxes that outlive the terminal (`agentopo open`) | **Active with gVisor** | A background process of the user keeps them open and ends by itself. `run` still needs its terminal |
| Activity log (`fs.audit`, `agentopo events`) | **Active with gVisor** | Recorded outside the sandbox. The agent is stopped if recording fails. Rename and delete have no path yet |
| Follow the agent in your editor (`agentopo view`) | **Active** | A read-only copy of all files, updated every few seconds. The editor never connects to the sandbox |
| Review of changes (`agentopo diff`, `agentopo apply`) | **Active** | Compares with your files as they are now, keeps your own edits, and points out files that could run code |
| Audit history, Prometheus `/metrics`, Web Portal | **Planned** | Upcoming milestones |

## Architecture

```mermaid
flowchart LR
    subgraph host["Your computer"]
        cli["agentopo"]
        project[("Project")]
        state[("Logs and results")]
    end
    subgraph env["Linux environment"]
        sentinel["sentinel"]
        proxy["Egress proxy<br/>and key broker"]
        subgraph box["gVisor sandbox"]
            agent["AI agent<br/>and a copy"]
        end
    end
    project -->|"copy without secrets"| agent
    agent -->|"changes"| state
    state -->|"after your review"| project
    agent -->|"only way out"| proxy
    proxy --> net(["Allowed hosts"])
    box -->|"activity"| sentinel --> state
    cli --- env
```

The agent has full power inside the sandbox, and nothing that it should not have is in there. `agentopo` runs on your computer; `sentinel` is a small Linux program that records activity beside the sandbox, out of the agent's reach.

## Documentation

- [Getting started](docs/handbook/01-getting-started.md): from installation to the first applied change
- [Architecture](docs/architecture.md): the parts, their layers, and the life of a session
- [Technology stack](docs/techstack.md): what it is built with, and why
- [Handbook](docs/handbook/README.md): threat model, isolation, boundaries, activity log, and [limits](docs/handbook/07-limits.md)
- [Glossary](docs/handbook/glossary.md): every technical term in plain words

## Quick Start

### Prerequisites

- **Windows:** WSL 2 for gVisor sandboxes, or Docker or Podman for plain containers
- **Linux:** Docker Engine with systemd for gVisor sandboxes, or Docker or Podman for plain containers
- **macOS:** Docker or Podman, for plain containers only
- To build it: **Go** `1.27+` and **[Task](https://taskfile.dev)**

### Build

```bash
# Using Task (embeds sentinel in bin/agentopo)
task build

# Or build only the host CLI directly with Go (without sentinel, so `agentopo setup` will not work)
go build -o bin/agentopo ./cmd/agentopo
```

### Run Your First Sandbox

```bash
# 1. Create a starter agentopo.yaml in your project root
./bin/agentopo init

# 2. Install the gVisor environment once (with sudo on Linux), then launch a shell (or any AI coding agent)
./bin/agentopo setup
./bin/agentopo run -- bash

# 3. Inspect running sandboxes and resource usage from another terminal
./bin/agentopo ps
./bin/agentopo stats

# 4. Continue where you left off, or delete the sandbox
./bin/agentopo resume
./bin/agentopo rm <session-id>
```

### Run an Agent by Its Name

```bash
agentopo run claude                     # also: codex, gemini, aider
agentopo run claude -p "Explain this project"
agentopo run --update claude            # the newest version
agentopo run -- claude                  # a command that your own image already has
```

The first run builds an image with the agent, which takes a few minutes. If the agent is installed on your machine, the sandbox gets the same version; otherwise it gets the newest one and keeps it until `--update`.

- **API key:** name the agent's provider in `credentials` (see below), and the agent works at once without seeing the key.
- **Login instead:** without `credentials`, the agent asks you to log in inside the sandbox. `agentopo` then allows the hosts it needs for this session and lists them. The agent can read that login. `agentopo resume` keeps it; a new `run` needs a new one.
- **Your settings:** a few plain preferences, such as the model and language, are copied and listed. Logins, hooks, commands, and other settings are not.
- Flags for `agentopo` come before the agent's name. Everything after it goes to the agent.
- Your own `image` must be based on glibc (Debian, Ubuntu, Fedora), not Alpine.

To add an agent, describe it in `~/.agentopo/agents/<name>.yaml`. The [agent catalog](internal/agent/catalog/README.md) explains the format and has one file for each built-in agent. A project cannot do this, because install commands run outside the sandbox.

### Use a Desktop App or Editor

Apps that can work on another machine through SSH can work in a sandbox. Their window stays on your desktop; the agent, its commands, and the files are in the sandbox.

```bash
agentopo open
# The sandbox is open for SSH clients on this machine:
#   host         agent@127.0.0.1
#   port         21015
#   key file     ~/.agentopo/connections/63206591ac46ad7a/id_ed25519
#   folder       /workspace
#   fingerprint  SHA256:...
```

Enter these values in the app once; they stay the same for a project. Check the fingerprint when the app asks.

The sandbox stays open in the background, so you can close the terminal:

```bash
agentopo stop            # Closes the sandbox of this folder and collects its changes
agentopo open            # Shows the address again while the sandbox is open
agentopo daemon status   # What is open in the background, and for how long
agentopo daemon stop     # Ends the background process; --close closes its sandboxes first
```

- The background process starts when it is needed and ends after 10 minutes without a sandbox. It runs with your own rights and listens only on a socket that other users of the computer cannot open.
- **If it is killed, or you log off or restart, all its sandboxes stop.** Their work is kept: the next `agentopo open` names them, and `resume` or `stop` brings them back or saves their changes. See [what was not tested enough](docs/handbook/07-limits.md#what-has-not-been-tested-enough).
- API keys for `credentials` are read from the terminal in which you run `open` or `resume`, and kept only in memory.
- `--foreground` keeps the sandbox in the terminal until `Ctrl+C` instead. Plain containers always work this way, and so must a terminal with administrator rights.
- Its log is `~/.agentopo/daemon/daemon.log`.

For the Code tab of Claude Desktop, choose **Add SSH connection** in the environment selector and `/workspace` as the folder. It needs these hosts:

```yaml
network:
  allow_domains: [api.anthropic.com, claude.ai, platform.claude.com, downloads.claude.ai]
```

- **Only sessions that use this connection are isolated.** A "local" session of the same app still runs directly on your machine.
- **The app's login is inside the sandbox**, where the agent can read it. `agentopo` never handles it. Sign the session out in your account when you no longer need it.
- Connectors and similar features run through your online account, outside the sandbox and its log.
- `agentopo open` starts a new sandbox, in which the app installs its tools and signs in again. `agentopo resume` opens the last one again with all of that.
- `.git/config` stays on the host by default, so the sandbox knows no Git remotes.
- **An editor can be a way out of the sandbox.** Microsoft [warns](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-ssh) that a compromised remote machine can run code on your computer through VS Code Remote-SSH, and an agent has full control of its sandbox. Prefer to edit in the agent's app. We have not tested any editor.
- Files are copied once, when the sandbox opens. Later edits on your machine do not reach it.
- Keep SSH agent forwarding off for this connection (`ForwardAgent no`), or the sandbox could log in elsewhere with your keys.
- Your own image needs `openssh-server` and a named user. The default image has both.

### Use an Agent Without Showing It Your API Key

```yaml
# agentopo.yaml
credentials: [openai] # or anthropic, google, or several
```

The sandbox gets a local address and a placeholder. The session's egress proxy adds the real key and accepts only model requests, so the agent cannot use your key for files, batches, or anything else.

| Provider | Your key is read from | Tested with |
| :--- | :--- | :--- |
| `anthropic` | `ANTHROPIC_API_KEY` | Claude Code |
| `openai` | `OPENAI_API_KEY` | Codex, aider |
| `google` | `GEMINI_API_KEY` | Gemini CLI |

- The agent can still **spend** money with the key during the session. Set a spend limit at the provider.
- Only API keys work, not subscriptions such as Claude Pro or ChatGPT Plus.
- An agent that says "not logged in" or "invalid key" usually means that the provider rejected your key.
- Codex and Gemini CLI also need settings files. `agentopo run codex` and `agentopo run gemini` write them; for your own image, copy them from [the agent catalog](internal/agent/catalog/README.md).
- Agent features that contact the provider outside this address do not work, such as Claude Code's WebFetch.

#### Add Another Provider

Describe it in a file of its own, then name it in `credentials`. The [provider catalog](internal/provider/catalog/README.md) explains the format.

```yaml
# ~/.agentopo/providers/openrouter.yaml
key_env: OPENROUTER_API_KEY
host: openrouter.ai
header: Authorization
scheme: Bearer
allow: [POST /api/v1/chat/completions, GET /api/v1/models]
env:
  OPENAI_BASE_URL: "{{base_url}}/api/v1"
  OPENAI_API_BASE: "{{base_url}}/api/v1"
  OPENAI_API_KEY: "{{placeholder}}"
```

This file is yours, not the project's: whoever pairs a key with a host decides where the key goes, so `agentopo.yaml` can only name providers.

### The gVisor Environment

```bash
agentopo setup          # Shows what will change, asks, installs, and runs a self-test
agentopo setup check    # Proves that a monitored gVisor sandbox works
agentopo setup remove   # Removes everything that setup installed
```

- **Windows** needs WSL 2. Setup creates its own distro named `agentopo` in `~/.agentopo/environment` and leaves other distros alone. Images and sandboxes together take at most half of the disk space that is free at that moment, and never more than 100 GB.
- **Linux** needs systemd, a running Docker Engine, and `sudo`. Setup adds one runtime to `/etc/docker/daemon.json`, keeps a backup, and leaves other settings alone.
- **macOS** has no gVisor environment yet. Use `--isolation container` there.

### What a Session Leaves Behind

```bash
agentopo run -- bash
# [agentopo] 1 workspace path(s) stayed on the host because of fs.deny_read
# [agentopo] changes: 2 created, 1 modified, 0 deleted -> ~/.agentopo/results/9f2c41ab
# [agentopo] review them with: agentopo diff 9f2c41ab, then: agentopo apply 9f2c41ab
# [agentopo] activity: agentopo events 9f2c41ab

agentopo events 9f2c41ab              # What the agent did with files
agentopo events 9f2c41ab --sensitive  # Only access to hidden files, and missing records
agentopo events 9f2c41ab --network    # Only network connections, and missing records
```

- The sandbox never changes your real files; only `agentopo apply` does. `changes.json` in the result folder lists every change, and `files/` holds the new content. Files whose names your system cannot store are in `renamed/`.
- Results and logs stay until you delete them.
- Tools must support `HTTPS_PROXY`. Plain HTTP is refused, so `apt` with its default sources does not work inside a sandbox; install tools in the image.
- The agent runs as the image's user. Use an image with a normal user and `sudo` for agents that refuse to run as root.

### Continue a Session

```bash
agentopo resume                       # A session of the current folder; asks when there are several
agentopo resume 9f2c41ab              # A certain one; `agentopo ps -a` lists them
agentopo resume --new-chat            # Same files and login, new conversation
agentopo resume -f agentopo.yaml      # With other settings from now on, such as one more allowed domain
agentopo rm 9f2c41ab                  # Delete the sandbox with its login; saved changes and the log stay
```

- **What stays:** the project copy and the home directory of the agent, with its login, settings, and conversations. Everything else starts afresh, so programs installed with `sudo` are gone. Put them into your image.
- `agentopo run claude` and `agentopo open` ask whether to continue an earlier session of the folder. A new session takes a fresh copy of your project and needs a new login.
- "No conversation found" means that nobody talked to the agent in that session yet. Choose another one, or use `--new-chat`.
- If the changes cannot be saved, for example because your disk is full, the command ends with exit code 1, and the sandbox is kept.
- Later edits on your machine do not reach a resumed sandbox. Start a new session for them.
- **A stopped sandbox still holds the login**, and it takes disk space for a copy of the project. `agentopo run --rm` keeps nothing but the changes.
- Whatever a manipulated agent left in the project or its home directory is still there when you resume. Start a new session when you no longer trust the old one.
- **If `agentopo` is killed**, for example because the window of a `run` was closed, the sandbox stops within about 15 seconds. `agentopo resume` continues, and `agentopo stop <session-id>` only saves the changes.

### Follow the Agent in Your Editor

```bash
agentopo view                         # In a second terminal, while the sandbox of this folder runs
```

- It prints a folder with the whole source code as the agent sees it. Open it in any editor; it follows the agent within a few seconds.
- **Do not mark the folder as trusted** in your editor, and do not run anything in it: the agent wrote these files.
- The copy goes one way. Changes that you make there reach neither the sandbox nor your project.
- `.git`, editor settings, and Windows shortcuts are left out, because opening the folder could start something.

### Review and Apply Changes

```bash
agentopo diff                         # The newest session of the current folder, compared with your files now
agentopo diff 9f2c41ab --list         # Only the list of files
agentopo apply                        # Shows the list, asks, and then copies the changes
agentopo apply 9f2c41ab -- src go.mod # Only these files and folders
```

- **Your own edits win.** A file that you changed while the agent worked is a conflict. `apply` leaves it alone; merge it by hand with the help of `diff`.
- **`CHECK` marks files that can run code on your machine later**, such as build scripts, CI workflows, editor settings, and instructions for agents. Read these before you agree. The list cannot be complete: ordinary source code runs too, once you start the program.
- `apply` makes all listed changes or none. Previous versions are kept in `replaced/` in the result folder.
- It never writes into `.git`, through links, or into the data of `agentopo`, and it does not create links. Commits that the agent made stay in the result; commit on your machine after your review.
- Results of older `agentopo` versions cannot be applied, because they have no checksums.

### Selecting a Container Engine

This applies only to `isolation: container` (or `--isolation container`). gVisor sandboxes always use the engine from `agentopo setup`.

`agentopo` resolves the container backend in the following precedence order:

1. CLI flag: `--runtime docker` or `--runtime podman`
2. Environment variable: `AGENTOPO_RUNTIME=podman`
3. Config file: `runtime:` in `agentopo.yaml`
4. Default (`auto`): tries Docker first, then falls back to Podman

```bash
./bin/agentopo --runtime podman run -- bash
./bin/agentopo --runtime podman ps
```

### Give an Agent Network Access

```yaml
network:
  allow_groups: [npm, github]         # Hosts for common tasks
  allow_domains: [docs.example.com]   # Single hosts, exact names only
```

| Group | For |
| :--- | :--- |
| `npm` | npm, pnpm, Yarn |
| `python` | pip, uv, Poetry |
| `go`, `rust`, `ruby`, `dotnet` | Go modules, Cargo and rustup, RubyGems, NuGet |
| `java` | Maven and Gradle; the Gradle wrapper also needs `github` |
| `github` | Git over HTTPS, archives, release files |

Your own groups go into `~/.agentopo/host-groups/<name>.yaml`. The [catalog](internal/hostgroup/catalog/README.md) explains the format.

To open every public host for one run, say so yourself. A project cannot do it, and `agentopo resume` does not remember it:

```bash
agentopo run --allow-all-domains claude
```

- **The agent can then send your files anywhere.** `agentopo events <id> --network` shows where it connected, but only afterwards.
- Private addresses, plain IP addresses, plain HTTP, and other ports stay closed, so `apt` with its default sources and Git over SSH still do not work.
- Every allowed host is a way out. An agent with a token of its own can upload to GitHub, for example.

### Useful `run` Flags

- `-w, --workspace <dir>`: Folder to copy into the sandbox. `agentopo.yaml` can only name folders inside the current one, so that a project cannot reach the rest of your files
- `-f, --file <path>`: Path to config file (default: `agentopo.yaml`)
- `--rm`: Delete the sandbox after exit, so that it cannot be resumed. Its changes are still saved
- `--allow-all-domains`: Let the sandbox reach every public host for this run (see above)
- `--trust-config`: Accept everything that `agentopo.yaml` asks for, without asking, for this run (also for `open` and `resume --file`)
- `--no-tty`: Disable pseudo-TTY allocation (useful for scripts or CI)
- `-q, --quiet`: Suppress `[agentopo]` status lines on `stderr`

## Configuration (`agentopo.yaml`)

```yaml
version: v1alpha1

# Container runtime backend: "auto" (docker, fallback podman), "docker", or "podman".
runtime: auto

# "gvisor" (own kernel, monitored) or "container" (shares the host kernel, not monitored).
isolation: gvisor

# Image to run the AI agent inside. "agentopo-workbench" is built on first use, with common tools, SSH, and sudo.
image: agentopo-workbench

# Host directory that is copied into the sandbox as the agent's workspace.
workspace:
  host: .
  container: /workspace

# Hard resource limits enforced by the container runtime.
resources:
  cpus: 2
  memory: 4g
  pids_limit: 1024 # gVisor needs about two per process
  disk: 20g # for the project copy and for the agent's home directory, each

# audit records file activity; deny_read lists files that never enter the sandbox.
fs:
  audit: true
  deny_read:
    - "**/.env"
    - "**/.env.*"
    - "**/*.pem"
    - "**/*.key"
    - "**/*.p12"
    - "**/*.pfx"
    - "**/*.ppk"
    - "**/*.jks"
    - "**/*.keystore"
    - "**/*.kdbx"
    - "**/id_rsa"
    - "**/id_ecdsa"
    - "**/id_ed25519"
    - "**/.ssh/**"
    - "**/.git/config"
    - "**/.git/config.worktree"
    - "**/.git/modules/**/config"
    - "**/.git-credentials"
    - "**/.netrc"
    - "**/_netrc"
    - "**/.npmrc"
    - "**/.pypirc"
    - "**/.aws/credentials"
    - "**/.docker/config.json"
    - "**/.kube/config"
    - "**/credentials.json"
    - "**/*.tfstate"
    - "**/*.tfstate.*"
    - "**/*.tfvars"

# Only HTTPS to exactly these hosts works. The agent can send your code to any of them.
network:
  egress: proxy # "proxy" (only the hosts below) or "none" (offline)
  allow_groups: [npm]
  allow_domains: []

# Providers whose API keys stay on the host.
credentials: [openai]

# Non-sensitive environment variables passed to the sandbox.
env: {}
```

## Development

Developer tools (`golangci-lint`, `air`) are isolated in `tools/go.mod` so the main `go.mod` stays minimal.

```bash
task fmt     # Format code with gofumpt and goimports
task lint    # Run golangci-lint v2 (.golangci.yaml)
task test    # Run all unit tests (go test ./...)
task check   # Run lint + test (must pass before finishing changes)
task build   # Cross-compile sentinel (linux/amd64, linux/arm64) and build agentopo
```

See [AGENTS.md](AGENTS.md) for architecture rules, Go style guidelines, testing conventions, and security mandates.
