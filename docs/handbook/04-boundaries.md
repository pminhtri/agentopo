# 4. Boundaries

A sandbox without any opening would be safe and useless. The agent needs your code, a model, and perhaps some packages. This chapter describes each opening and how it is guarded.

- [Settings of a project](#settings-of-a-project): why it cannot weaken its own sandbox
- [Files](#files): how the project gets in
- [Following the agent](#following-the-agent): how you watch it work
- [Changes](#changes): how the work gets out
- [Network](#network): what the agent can reach
- [API keys](#api-keys): how it uses a key that it cannot see
- [SSH](#ssh): how apps get in
- [Sessions](#sessions): what stays for later
- [Installing agents](#installing-agents): why a project cannot do it

## Settings of a project

`agentopo.yaml` is part of the project, so a stranger may have written it, or a `git pull` may have changed it. It can always make the sandbox stricter. When it asks for *less* protection than the defaults, `agentopo` needs your consent first:

```text
$ agentopo run claude
agentopo.yaml asks for less protection than usual:
  network.allow_domains: docs.example.com
      the agent can send your files there
  credentials: openai
      the agent can spend money with your key
Do you accept this for the project? [y/N]
```

This concerns allowed hosts, API keys, a plain container, a log that is turned off, usual secrets that are no longer withheld, and higher limits.

- `agentopo` remembers your answer for this file. It asks again only when the file wants something that you have not accepted before, and shows only what is new.
- Without a terminal, nobody can answer, so the command stops. `--trust-config` accepts everything for one run. In a script, use it only for projects whose settings you control.
- What you choose yourself on the command line, such as `--isolation container`, needs no question.
- `agentopo resume` continues with the settings that the session started with.

## Files

**Your folder is never connected to the sandbox.** Many tools [mount](glossary.md#mount) the project into a container, which means that the agent edits your real files. `agentopo` sends a copy instead.

1. `agentopo` reads the project and leaves out everything that matches `fs.deny_read`.
2. It notes a [checksum](glossary.md#checksum) of each file. This is the *baseline* that changes are compared with later.
3. It sends the copy into a [volume](glossary.md#volume), a storage area of the container engine.

Files that were left out are called *withheld*. By default, these are files that usually hold secrets: `.env`, private keys, `.npmrc`, `.netrc`, cloud credentials, Terraform state, and `.git/config`, which can contain the password of a Git server. The list in your `agentopo.yaml` replaces the default one, so add your own patterns there. A link to a withheld file does not help the agent, because the target is not there either.

A project can set `workspace.host` only to a folder inside itself. Otherwise, a stranger's `agentopo.yaml` could ask for your home directory. Only you can choose another folder, with `--workspace`.

## Following the agent

An editor that connects *to* the sandbox trusts it, and that can be a way out. `agentopo view` turns this around: it copies the files *out*, again and again, into a folder of their own, and the editor only sees that folder.

```mermaid
flowchart LR
    box["Sandbox"] -->|"one way, every few seconds"| view["Read-only copy"]
    view --> editor["Your editor"]
    view -.->|"no way back"| box
```

- **It shows everything**, not only what changed. Withheld files are missing, because the sandbox never had them.
- **Nothing goes back.** The files are read-only, and what you do there reaches neither the sandbox nor your project. `apply` never uses this copy.
- **Some files are left out** because opening the folder could start something: `.git`, editor settings such as `.vscode`, and Windows shortcuts. Links are left out too. `agentopo` lists what is missing, except `.git`.
- **Do not mark the folder as trusted.** The agent wrote these files. In VS Code, choose *No, I don't trust the authors*; check that no folder above it, such as your home directory, is already trusted. And do not build or run anything there.

The copy is in `~/.agentopo/views/<id>` until you delete the session with `agentopo rm`.

## Changes

When the sandbox has stopped, `agentopo` compares its files with the baseline and stores what changed in `~/.agentopo/results/<id>`. **This data comes from a hostile place**, so:

- No file can be written outside the result folder, whatever its name says. A name like `../../.bashrc` is an old trick called [path traversal](glossary.md#path-traversal).
- Links are listed but never created on your computer.
- The number and total size of files are limited.
- File names and contents are cleaned before they appear in your terminal, because control characters could change what you see.

Then it is your turn:

```bash
agentopo diff     # Look
agentopo apply    # Decide
```

`apply` follows these rules:

| Rule | Reason |
| :--- | :--- |
| Your own edits win | A file that you changed in the meantime is a *conflict* and stays as it is |
| Checksums are compared again right before writing | You may have edited something while reading the list |
| All or nothing | If one file fails, all others get their previous content back |
| Replaced files are kept | They are in the result folder, in `replaced/` |
| Nothing goes into `.git` | A Git hook would run at your next commit |
| Risky files are marked with `CHECK` | Build scripts, CI workflows, editor settings, and instructions for agents can run code later |

The marks are a help, not a guarantee. Ordinary source code also runs as soon as you start your program.

## Network

The sandbox is in a network without an exit. The only other member is the [egress proxy](glossary.md#egress-proxy), a small container of its own.

```mermaid
flowchart LR
    agent["Agent"] -->|"I want example.com"| proxy{"Egress proxy"}
    proxy -->|"on the list"| ok["example.com, port 443"]
    proxy -->|"not on the list"| no["Refused and recorded"]
    agent -.->|"no route"| lan["Your network,<br/>other sandboxes,<br/>the internet"]
```

For each connection, the proxy checks:

1. **Is the name on the list?** Only exact names count. `example.com` does not include `api.example.com`.
2. **Is it HTTPS, on port 443?** Everything else is refused.
3. **Is the address public?** The proxy looks the name up itself and refuses private addresses. Otherwise, an attacker could let a harmless name point to your router. This is called [DNS rebinding](glossary.md#dns-rebinding).
4. **Does the encrypted connection ask for the same name?** This prevents asking for one host and talking to another behind the same address. What happens *inside* the encrypted connection stays hidden. A large hosting service may therefore pass a request on to another of its customers.

The decision is recorded **before** any data leaves. If recording fails, the connection is refused.

> [!IMPORTANT]
> The agent can send everything in the sandbox to a host that you allow. Allow as few as possible, and think twice about hosts where anyone can upload something, such as `github.com`.

## API keys

An agent needs a key to use a model, but whatever is in the sandbox belongs to the agent. The [key broker](glossary.md#key-broker) solves this. It is part of the proxy container, outside the sandbox.

```mermaid
sequenceDiagram
    participant A as agentopo
    participant B as Key broker
    participant S as Agent in the sandbox
    participant M as Model provider

    A->>B: The real key, kept in memory only
    A->>S: A placeholder and the broker's address
    S->>B: Model request with the placeholder
    B->>B: Is this request allowed?
    B->>M: The same request with the real key
    M-->>S: Answer
```

- The real key is never in a file, a command line, a container setting, or the log.
- The proxy settings of your computer, whose addresses can contain a password, do not reach the sandbox either.
- Each broker talks to **one** host and accepts only the requests that agents need. The agent cannot use your key to read stored files or manage your account.
- The provider's host is removed from the allowlist, so the agent cannot send your code to someone else's account there.

`agentopo.yaml` can only *name* a provider. Which key goes to which host is defined in the built-in catalog or in your own `~/.agentopo/providers/`. If a project could define that, it could send your key to itself.

## SSH

`agentopo open` lets apps on your computer into the sandbox through [SSH](glossary.md#ssh):

```mermaid
flowchart LR
    app["App or editor"] -->|"127.0.0.1, key of the project"| gate["agentopo"]
    gate -->|"through the container engine"| sshd["SSH server,<br/>one for each connection"]
    subgraph box["Sandbox"]
        sshd --> agent["Agent and files"]
    end
```

- The address `127.0.0.1` can be reached from your own computer only.
- The sandbox opens no port. Each connection is passed through the container engine.
- Only the project's key is accepted, never a password. The private half stays on your computer, readable only by you.

A [background process](glossary.md#background-process) keeps the sandbox open after you close the terminal. It starts when it is needed, has no more rights than you, and ends when it has had nothing to do for a while. Other programs control it through a private [socket](glossary.md#unix-socket) that only you can open.

**Turn agent forwarding off for this connection.** With `ForwardAgent yes` in your SSH settings, the sandbox could log in elsewhere with *your* keys. The `ssh` command that `agentopo open` prints turns it off with `-a`. In `~/.ssh/config`, use `ForwardAgent no` for the sandbox.

**The app itself can be a way out.** An editor that trusts the remote side may do things on your computer that the sandbox asks for. Microsoft [warns](https://marketplace.visualstudio.com/items?itemName=ms-vscode-remote.remote-ssh) about this for VS Code. `agentopo` cannot prevent it.

## Sessions

A closed session keeps two volumes: the project copy and the agent's home directory, with its login and conversation. `agentopo resume` builds everything else anew, so a resumed sandbox gets the same checks as a new one.

While a session is in use, it is locked, so two commands cannot change it at the same time.

**A session you no longer trust should not be resumed.** Whatever a tricked agent left in its home directory is still there. Start a new one with `agentopo run`.

## Installing agents

`agentopo run <name>` adds the agent to an image. Building an image happens *outside* the sandbox, so what runs there must be trusted:

- Install commands come only from the built-in catalog or from your own `~/.agentopo/agents/`, never from a project.
- The agent is installed in a separate, fixed image, and only the resulting folder is copied into yours. No code from the project's image runs during the build.
- From your own settings, only a few plain preferences such as the model name are copied, and `agentopo` lists them. Logins and commands are not.

**Next:** [5. Activity log](05-activity-log.md)
