# Technology stack

What `agentopo` is built with, and why. Terms in *italics* are explained in the [glossary](handbook/glossary.md). How the parts work together is in [architecture.md](architecture.md).

## At a glance

```mermaid
flowchart TB
    subgraph app["agentopo, one program for Windows, Linux, and macOS"]
        go["Go"]
        cobra["Cobra · command line"]
        yaml["YAML · settings and catalogs"]
        ssh["x/crypto/ssh · project keys"]
    end
    subgraph helper["sentinel, a static Linux program"]
        goS["Go"]
        proto["Protocol Buffers · gVisor's trace"]
        tls["crypto/tls and net/http · proxy and broker"]
    end
    subgraph system["Linux environment"]
        docker["Docker Engine"]
        gvisor["gVisor (runsc)"]
        slirp["slirp4netns · Windows only"]
    end
    subgraph base["Operating system"]
        wsl["WSL 2 · Windows"]
        linux["Linux"]
    end
    app --> system
    helper --> system
    app -. "contains" .-> helper
    docker --> gvisor
    system --> base
```

| Area | Choice | Instead of |
| :--- | :--- | :--- |
| Language | [Go](#go) | Rust, Python, TypeScript |
| Isolation | [gVisor](#gvisor) | Plain containers, virtual machines |
| Containers | [Docker Engine, or Podman](#docker-and-podman) | An own container runtime |
| Linux on Windows | [WSL 2](#wsl-2) | Hyper-V virtual machine |
| Monitoring | [gVisor's trace points](#monitoring-with-gvisor) | *eBPF*, a program in the sandbox |
| Remote access | [OpenSSH](#openssh) | An own protocol |
| Logs | [JSON Lines files](#json-lines-files) | A database |
| Settings | [YAML](#yaml) | JSON, TOML |

Exact versions are in the code, so this page cannot become outdated: [`go.mod`](../go.mod) for libraries, [`artifact.go`](../internal/linuxenv/artifact.go) for gVisor and Ubuntu, and [`tools/go.mod`](../tools/go.mod) for developer tools.

## System software

### gVisor

**What it is:** a *kernel* written in Go that runs as an ordinary program. A sandboxed program that wants to open a file asks gVisor, not the real Linux kernel. Its command is called `runsc`.

**Why:** the agent should be free to use `sudo`, and the monitor should be out of its reach. gVisor is the only option we found that offers both without special hardware support:

| | Agent may be root | Monitor out of reach | Runs inside WSL 2 and cloud machines |
| :--- | :--- | :--- | :--- |
| Plain container (`runc`) | Risky: it shares the real kernel | Only with privileged kernel programs | Yes |
| **gVisor** | **Yes** | **Yes, built in** | **Yes** |
| Virtual machine | Yes | Files are visible only to a program inside, which root can stop | Needs nested virtualization |

**What it costs:** programs that make many *system calls* become slower. Expect builds and package installations to take about twice as long as in a plain container, and tasks that touch very many small files considerably longer. Some software does not run on it. It exists for Linux only.

### Docker and Podman

**What they are:** *container engines*. They unpack images and start containers with limits, networks, and volumes.

**Why:** gVisor plugs into Docker as a *runtime*, so `agentopo` needs no container code of its own. gVisor sandboxes always use Docker. Plain containers can use Docker or Podman.

`agentopo` calls the engine's command-line program instead of its programming interface. That works for both engines and through WSL, and needs no large library. In return, output has to be checked with care, and `agentopo` reads every limit back after it created a container.

### WSL 2

**What it is:** the part of Windows that runs Linux in a lightweight virtual machine.

**Why:** gVisor needs Linux, and WSL 2 is available on every current Windows edition, including Home. `agentopo setup` creates its own *distro*, so your other distros and Docker Desktop are not affected. The distro has a separate network through `slirp4netns`, because all distros otherwise share one. Docker's files are on an XFS file system in a single file: its size limits all sandboxes together, and XFS can also limit each volume.

### Monitoring with gVisor

**What it is:** gVisor can report system calls to a program outside the sandbox, through a mechanism named `seccheck`.

**Why:** the agent cannot stop or change what it cannot reach. *eBPF*, the usual tool for this on servers, needs extra rights in the real kernel and depends on its version. With gVisor, isolation and monitoring come from the same place.

**What it costs:** gVisor does not report the path for renaming and deleting. `agentopo` marks such events and finds the final result by comparing files at the end.

### OpenSSH

**What it is:** the standard way to work on another computer from a terminal or an app.

**Why:** many desktop apps and editors can already use it, so they work in a sandbox without a plugin. `agentopo` listens on `127.0.0.1` only and starts a separate SSH server for each connection inside the sandbox. No port of the container is opened.

## The programs

### Go

**Why:** one file without dependencies runs on every system, which makes installation simple. `sentinel` is compiled as a *static* Linux program and embedded in `agentopo`, so there is nothing else to download. gVisor and Docker are written in Go as well, and the standard library already has what a proxy needs: TLS, HTTP, and safe file access.

Parts of the standard library with a security role:

| Package | Used for |
| :--- | :--- |
| `os.Root` | Writing files from a sandbox. It cannot leave a folder, whatever the file name says |
| `crypto/tls`, `net/http` | Egress proxy, key broker, and the socket of the background process |
| `crypto/rand` | Session IDs and ports |
| `embed` | Putting `sentinel`, templates, and catalogs into the program |

### Libraries

There are few, on purpose. Each one is code that you have to trust.

| Library | Used for |
| :--- | :--- |
| [`spf13/cobra`](https://github.com/spf13/cobra) | Commands and flags |
| [`go.yaml.in/yaml`](https://github.com/yaml/go-yaml) | `agentopo.yaml` and the catalogs, with unknown fields rejected |
| [`golang.org/x/crypto/ssh`](https://pkg.go.dev/golang.org/x/crypto/ssh) | SSH keys of a project |
| [`golang.org/x/crypto/x509roots`](https://pkg.go.dev/golang.org/x/crypto/x509roots/fallback) | Trusted certificates for the proxy, whose container has no others |
| [`golang.org/x/sys`](https://pkg.go.dev/golang.org/x/sys), [`x/term`](https://pkg.go.dev/golang.org/x/term) | Windows permissions, processes, and terminals |
| [`google.golang.org/protobuf`](https://pkg.go.dev/google.golang.org/protobuf) | Reading gVisor's trace |

### YAML

Settings are written by people and need comments, which JSON does not allow. The catalogs of agents and providers use the same format, so adding one takes a text file and no programming.

### JSON Lines files

The log is a text file with one JSON object per line. It can be written without a database, survives a crash up to the last complete line, and can be read by nearly every tool, for example `jq` or a log collector.

## Development

| Tool | Used for |
| :--- | :--- |
| [Task](https://taskfile.dev) | Commands such as `task build` and `task check` |
| [golangci-lint](https://golangci-lint.run) | Static checks, including `gosec` for security, and formatting with `gofumpt` |
| [air](https://github.com/air-verse/air) | Rebuilding while you edit |
| Podman or Docker | Running all tests on Linux with the race detector (`task dev:test`) |
| GitHub Actions | The same checks on Windows, Linux, and macOS for every change |

Developer tools have their own module in [`tools/`](../tools/), so they never become dependencies of the program.

## How downloads are secured

- **gVisor and Ubuntu** are fixed to one version with a checksum. A changed file is refused.
- **Packages in the distro** come from a snapshot of the Ubuntu archive with a fixed date, and `apt` checks their signatures.
- **Container images** that `agentopo` builds on are fixed by *digest*, not by a name that could later mean something else.
- **Go modules** are fixed by checksums in `go.sum`.

**Agents are the exception.** `agentopo run <name>` installs the version that you have on your computer, or the newest one. They run in the sandbox, and they are what it protects you from.
