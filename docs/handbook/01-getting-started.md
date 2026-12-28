# 1. Getting started

In this chapter, you install `agentopo`, run an agent in a [sandbox](glossary.md#sandbox), and copy its work into your project.

## What you need

| Computer | For gVisor sandboxes (recommended) | For plain containers |
| :--- | :--- | :--- |
| **Windows** | [WSL 2](glossary.md#wsl-2). Docker Desktop is not needed | Docker or Podman |
| **Linux** | Docker Engine, systemd, and `sudo` | Docker or Podman |
| **macOS** | Not available yet | Docker or Podman |

If WSL 2 is missing on Windows, install it once and restart the computer if Windows asks for it:

```powershell
wsl --install --no-distribution
```

## Install

`agentopo` is a single file. Build it with [Go](https://go.dev) and [Task](https://taskfile.dev):

```bash
task build
```

The program is then in `bin/`. Add that folder to your `PATH` to call it from anywhere.

> [!NOTE]
> A plain `go build` also works, but the result lacks [sentinel](glossary.md#sentinel), so `agentopo setup` refuses to run.

Then install the sandbox environment. This shows what will change, asks for your consent, and ends with a self-test:

```bash
agentopo setup          # On Linux: with sudo
```

| Command | Purpose |
| :--- | :--- |
| `agentopo setup check` | Proves that a monitored sandbox works |
| `agentopo setup remove` | Removes everything that setup installed |

## Run an agent

Go to your project and create a settings file:

```bash
cd my-project
agentopo init
```

Then start an agent by its name:

```bash
agentopo run claude     # also: codex, gemini, aider
```

The first start builds an image and takes a few minutes. Later starts are quick.

**How does the agent get access to its model?** There are two ways:

| | API key | Login |
| :--- | :--- | :--- |
| What you do | Name the provider in `agentopo.yaml`, for example `credentials: [openai]`, and set the key in your terminal | Nothing. The agent asks you to log in |
| Can the agent see it? | **No.** The key stays outside, with the [key broker](glossary.md#key-broker) | Yes, the login is in the sandbox |
| Do you have to repeat it? | No | For each new session. `agentopo resume` keeps it |

| Provider | Variable with the key | Agents |
| :--- | :--- | :--- |
| `anthropic` | `ANTHROPIC_API_KEY` | `claude` |
| `openai` | `OPENAI_API_KEY` | `codex`, `aider` |
| `google` | `GEMINI_API_KEY` | `gemini` |

An agent cannot see a brokered key, but it can spend money with it. Set a spending limit at the provider.

To run something else, put it after `--`:

```bash
agentopo run -- bash
```

## Follow the agent in your editor

While a sandbox is running, open a second terminal in the same project:

```bash
agentopo view
```

It prints a folder. Open that folder in your editor, for example with `code "<folder>"`. It shows the whole source code as the agent sees it, and follows every change within a few seconds. When the editor asks whether you trust the authors, answer **no**: you can still read and search everything. See [Following the agent](04-boundaries.md#following-the-agent).

## Look at the result

Your project has not changed yet. The agent worked on a copy, and its changes are waiting for you:

```bash
agentopo diff            # What did it change?
agentopo events <id>     # What did it do?
agentopo apply           # Copy the changes into the project
```

`agentopo` prints the session ID at the end of each run. `diff` and `apply` take the newest session of the current folder without one.

Pay attention to files marked with `CHECK`. They can run code on your computer later, for example build scripts. See [Changes](04-boundaries.md#changes).

## Continue later

```bash
agentopo resume          # Same files, login, and conversation
agentopo ps -a           # All sandboxes that can continue
agentopo rm <id>         # Delete one, with its login
```

A new `agentopo run` starts with a fresh copy of your project. `resume` continues with the old copy, so it does not contain what you changed on your computer since then.

## Use a desktop app or editor

An app that can work on another computer through [SSH](glossary.md#ssh) can work in a sandbox. Its window stays on your desktop, while the agent, its commands, and the files are in the sandbox.

```bash
agentopo open
```

This prints an address, a port, and a key file. Enter them in the app once; they stay the same for a project. The sandbox remains open in the background, so you can close the terminal.

```bash
agentopo stop            # Close it and collect the changes
agentopo daemon status   # What is open?
```

Only what the app does *through this connection* is isolated. Its local mode still works directly on your computer.

## Settings

`agentopo init` creates `agentopo.yaml` with a comment for each setting. These are the ones you will change most:

| Setting | Meaning |
| :--- | :--- |
| `network.allow_groups` | Ready-made lists of hosts for common tasks, such as `npm`, `python`, or `github` |
| `network.allow_domains` | Single hosts that the agent may reach, such as `docs.example.com`. Exact names only |
| `fs.deny_read` | Files that never enter the sandbox |
| `credentials` | Model providers whose keys stay outside |
| `image` | The [image](glossary.md#image) with your tools |
| `resources` | Limits for CPU, memory, processes, and disk space |

The file can be shared with your team. It never contains keys.

When the file asks for less protection than the defaults, `agentopo` shows what and asks you once. It asks again only when the file wants something new. See [Settings of a project](04-boundaries.md#settings-of-a-project).

## If something does not work

| What you see | Reason | What to do |
| :--- | :--- | :--- |
| `built without sentinel` | The program was built with a plain `go build` | Use `task build` |
| `apt install` fails in the sandbox | The default package sources use plain HTTP, and only HTTPS is allowed | Install the packages in your own image |
| `nobody can agree to these settings here` | A script runs `agentopo`, and `agentopo.yaml` asks for something that you have not accepted yet | Run the command once in a terminal, or add `--trust-config` |
| A tool cannot reach the internet | Its host is not allowed, or it ignores the `HTTPS_PROXY` variable | See `agentopo events <id> --network`, and add the host if you trust it |
| `No conversation found` | Nobody talked to the agent in that session | `agentopo resume <id> --new-chat` |
| The sandbox ended by itself | Most likely it reached the memory or process limit | Raise `resources` |
| `No space left on device` in the sandbox | It reached `resources.disk`, or images and sandboxes together reached the limit of the environment | Raise `resources.disk` for new sessions, or delete old ones with `agentopo rm` |
| An agent does not start in your own image | The image is based on Alpine | Use one based on Debian, Ubuntu, or Fedora |

The [README](../../README.md) describes every option.

**Next:** [2. Threat model](02-threat-model.md)
