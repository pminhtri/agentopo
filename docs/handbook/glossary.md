# Glossary

Terms that this documentation uses, in plain words. Each entry says what the term means in general and, where it helps, what it means in `agentopo`.

**Jump to:** [Agents](#agents-and-models) · [Operating system](#operating-system) · [Containers](#containers-and-virtual-machines) · [Files](#files-and-changes) · [Network](#network-and-keys) · [Security](#security) · [agentopo](#words-of-agentopo)

## Agents and models

### Agent

A program that uses an AI model to reach a goal in several steps. It decides by itself which files to read, which commands to run, and what to do with the result. Examples are Claude Code, Codex, Gemini CLI, and aider.

### Model provider

The company or server that runs the AI model. The agent on your computer sends it text and gets an answer. This is why even a "local" agent needs a connection to the internet, unless the model runs on your computer too.

### Prompt injection

Text that tricks an agent into following somebody else's instructions. It can be hidden in a web page, an issue, or a source file. A model sees only text, and cannot reliably tell your request from a sentence such as "ignore your previous instructions".

## Operating system

### Background process

A program that runs without a window or terminal, also called a *daemon*. The one of `agentopo` keeps sandboxes open after `agentopo open`. It starts when it is needed and ends by itself.

### Cgroup

Short for *control group*. A feature of the Linux kernel that limits how much CPU, memory, and how many processes a group of programs may use. The limits in `resources` are enforced this way.

### eBPF

A way to run small checked programs inside the Linux kernel, often to monitor a server. It needs special rights. `agentopo` does not use it, because gVisor already reports what a sandbox does.

### Kernel

The core of an operating system. It is the only part that may access hardware directly. All other programs ask it for files, memory, and network connections. Whoever controls the kernel controls the computer.

### Namespace

A feature of the Linux kernel that shows a program a limited view of the system, for example only its own processes or its own network. Containers are built from namespaces and [cgroups](#cgroup).

### Process

A running program. It can start others, its *child processes*. Each has a number, the *PID*.

### Root

The administrator account on Linux, which may do anything. `sudo` runs a single command as root. In a gVisor sandbox, root has power only inside the sandbox.

### System call

A request from a program to the [kernel](#kernel), such as "open this file". Everything that a program does outside its own memory goes through system calls. This makes them the right place to both limit and observe it.

### Unix socket

A connection point between programs on the same computer. It looks like a file, so file permissions decide who may use it. `agentopo` controls its [background process](#background-process) through one.

### WSL 2

*Windows Subsystem for Linux*, version 2. It runs Linux on Windows in a lightweight virtual machine. Each installed Linux system is called a *distro*, short for distribution. All distros share one kernel, so a distro alone does not protect the others. `agentopo setup` creates one of its own.

## Containers and virtual machines

### Container

One or more programs that run with a limited view of the system and with limits on what they use. Containers start quickly, because they share the [kernel](#kernel) of the computer. This sharing is also their weak point.

### Container engine

The program that creates and runs containers, such as Docker or Podman.

### Container runtime

The part of a [container engine](#container-engine) that actually starts a container. The usual one is `runc`. gVisor's is `runsc`, and Docker can use either.

### Digest

The [checksum](#checksum) of an image. A name such as `ubuntu:24.04` can mean something else tomorrow, but a digest always means exactly one content.

### gVisor

An open-source project by Google that puts a second [kernel](#kernel) between a container and the real one. Its main part, the *Sentry*, answers system calls. Its helper, the *Gofer*, handles files. See [chapter 3](03-isolation.md#inside-gvisor).

### Image

A template for containers: a file system with programs and settings. `agentopo-workbench` is the default image of `agentopo`, with Git, compilers, Python, and an SSH server.

### Mount

To make a folder available in another place. Many tools mount your project into a container, so that both sides work on the *same* files. `agentopo` never does this. It copies.

### Sandbox

A closed-off environment for programs that are not trusted. In `agentopo`, a sandbox is one container with its own network, its own copy of the project, and usually its own kernel.

### Virtual machine

A complete simulated computer with its own operating system. This is a strong boundary, but it needs more memory and time to start than a container.

### Volume

Storage that a [container engine](#container-engine) manages and that outlives a container. A session has two: one for the project, one for the agent's home directory.

## Files and changes

### Baseline

What the project looked like when it was copied into the sandbox, as a list of files and [checksums](#checksum). A comparison with it shows what the agent changed.

### Checksum

A short value calculated from the content of a file, also called a *hash*. If the content changes, so does the checksum. `agentopo` uses SHA-256 to notice changes and to check downloads.

### Conflict

A file that both you and the agent changed. `agentopo apply` leaves it as you have it.

### Diff

A list of differences between two versions of a file, line by line.

### JSON Lines

A text format with one JSON object per line. It is easy to append to and easy to search. The activity log uses it.

### Path traversal

A trick with file names. A name such as `../../secret` leads out of the folder that it should stay in. `agentopo` writes files from a sandbox in a way that makes this impossible.

### Symbolic link

A file that points to another file. A link in a project could point to a secret outside it, so `agentopo` follows links with care and never creates one on your computer.

## Network and keys

### Allowlist

A list of what is permitted. Everything else is refused. The opposite, a list of what is forbidden, always misses something. `network.allow_domains` is an allowlist.

### API key

A secret text that identifies you to a service. Whoever has it can use the service at your expense.

### DNS rebinding

DNS translates names such as `example.com` into addresses. In this attack, a harmless name suddenly points to a private address, for example that of your router. A check of the name alone does not notice. The [egress proxy](#egress-proxy) therefore also checks the address.

### Egress

Traffic that leaves a network. The opposite is *ingress*.

### Egress proxy

A *proxy* passes on requests for others. The egress proxy of `agentopo` is the only way out of a sandbox. It passes on connections to allowed hosts and records all decisions. Each session has its own.

### Key broker

The part of the [egress proxy](#egress-proxy) that uses your [API key](#api-key) for the agent. The agent sends a request with a placeholder, and the broker replaces it with the real key outside the sandbox.

### Loopback address

`127.0.0.1`, also called *localhost*. A program that listens there can be reached from the same computer only.

### Port

A number that tells apart the services at one address. HTTPS normally uses 443.

### SSH

*Secure Shell*, the standard way to work on another computer through an encrypted connection. It can identify you with a pair of keys: the public one may be known to everybody, the private one stays with you.

### TLS

The encryption behind HTTPS. When a connection starts, the program says which *server name* it wants. The [egress proxy](#egress-proxy) compares it with the name that it allowed.

## Security

### ACL

*Access control list*: the list of who may do what with a file on Windows.

### Exfiltration

Bringing data out of a system secretly.

### Fail-closed

A system that refuses to work when its protection fails, like a door that stays locked without power. The opposite, *fail-open*, continues without protection. `agentopo` is fail-closed.

### Supply chain attack

An attack through something that you use and trust, such as a package that your project installs.

### Threat model

A description of what should be protected, from whom, and how. See [chapter 2](02-threat-model.md).

### Trust boundary

The line between parts that trust each other and parts that do not. Everything that crosses it has to be checked. The edge of a sandbox is one.

## Words of agentopo

### Catalog

A folder with one YAML file for each [agent](#agent) or [model provider](#model-provider) that `agentopo` knows. You can add your own in `~/.agentopo/`.

### Gap

A place in the activity log where records are missing. It appears as an `audit.gap` event, so that nobody takes silence for proof.

### Linux environment

The Linux system in which the sandboxes run: a [WSL 2](#wsl-2) distro on Windows, or the computer itself on Linux. `agentopo setup` prepares it.

### Result

The files that a session changed, stored in `~/.agentopo/results/`. They reach your project only through `agentopo apply`.

### sentinel

The helper program of `agentopo` that runs beside the sandboxes. It turns the reports of [gVisor](#gvisor) into the activity log and also serves as the [egress proxy](#egress-proxy).

### Session

One sandbox with its files, its log, and its result. It has an ID such as `9f2c41ab` and can be continued with `agentopo resume`.

### Withheld

A file that was not copied into the sandbox, because it matches a pattern in `fs.deny_read`. `agentopo diff` never shows it as deleted.
