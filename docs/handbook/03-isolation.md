# 3. Isolation

This chapter explains what keeps the agent inside the sandbox, starting with a few basics about operating systems.

## The kernel, and why it matters

The [kernel](glossary.md#kernel) is the core of an operating system. It alone may access disks, memory, and the network. Every program has to ask it, with a [system call](glossary.md#system-call): *open this file*, *start this program*, *send this data*.

So the kernel decides what a program may do. Whoever finds a flaw in it can do anything. That is why the most important question about a sandbox is: **which kernel does the agent talk to?**

## Three kinds of sandboxes

```mermaid
flowchart TB
    subgraph c["Plain container"]
        ca["Agent"] --> ck["Real Linux kernel,<br/>shared with everything"]
    end
    subgraph g["gVisor"]
        ga["Agent"] --> gk["gVisor: a kernel of its own,<br/>running as a normal program"]
        gk -->|"few, simple requests"| gr["Real Linux kernel"]
    end
    subgraph v["Virtual machine"]
        va["Agent"] --> vk["Full Linux kernel of its own"]
        vk --> vh["Hypervisor and hardware"]
    end
```

- **A plain [container](glossary.md#container)** is a group of ordinary programs that the kernel shows a limited view of the system. It is fast. But the agent talks to the real kernel, so one flaw there is enough to break out.
- **[gVisor](glossary.md#gvisor)** puts a second kernel in between. It answers most system calls itself and passes on only a few simple ones. Being *root* in the sandbox means being root in gVisor, not on the computer.
- **A [virtual machine](glossary.md#virtual-machine)** simulates a whole computer. This is a strong boundary, but from outside, one sees a disk and a network, not which file a program opened.

`agentopo` uses gVisor, because the agent may be root *and* its activity is visible from outside. [techstack.md](../techstack.md#gvisor) compares the options.

You can choose a plain container with `isolation: container`, for example on macOS. `agentopo` then warns you: the kernel is shared, and file activity is not recorded.

## Inside gVisor

gVisor has two parts, so that a flaw in one does not open everything:

```mermaid
flowchart LR
    agent["Agent"] -->|"system call"| sentry["Sentry<br/>the kernel for this sandbox"]
    sentry -->|"please open this file"| gofer["Gofer<br/>handles files"]
    gofer --> real["Real kernel"]
    sentry -->|"copy of what happened"| sentinel["sentinel"]
```

- The **Sentry** plays the kernel for the agent. It also reports what happens to [sentinel](glossary.md#sentinel), which is the basis of the [activity log](05-activity-log.md).
- The **Gofer** prepares the files of the sandbox and hands them to the Sentry. The Sentry then works with these files directly, which is much faster, but it cannot open any others.

The price is speed. Each system call takes a longer way. Computing is not affected, but work with many files is: builds and package installations take roughly twice as long as in a plain container.

## Resource limits

An agent can also do harm by using everything up. [Cgroups](glossary.md#cgroup), a feature of the Linux kernel, limit each sandbox:

| Setting | Limits | Default |
| :--- | :--- | :--- |
| `resources.cpus` | Computing time | 2 processors |
| `resources.memory` | Memory, including swap | 4 GB |
| `resources.pids_limit` | Number of processes and threads | 1024 |
| `resources.disk` | The project copy and the agent's home directory, each | 20 GB |

The last one looks high because gVisor needs about two threads for each process of the agent. When a gVisor sandbox reaches it, the whole sandbox ends, not just one program.

**Disk space** needs more than cgroups, and the file system has to help:

| Where | Project copy and home directory | Everything else in the sandbox |
| :--- | :--- | :--- |
| gVisor on Windows | `resources.disk` | 20 GB |
| gVisor on Linux | `resources.disk` if Docker stores its files on XFS with project quotas, otherwise unlimited | 20 GB |
| Plain container | The same with Docker, unlimited with Podman | Unlimited |

Three places have no limit of their own: `/etc/hosts`, `/etc/resolv.conf`, and folders that an image declares as a `VOLUME`. So on Linux, an agent that wants to can still fill the disk.

On Windows, it cannot. All images and sandboxes together, including these places, can never take more than a fixed part of your disk: half of what was free when you ran `agentopo setup`, and at most 100 GB.

**Limits are checked, not assumed.** Container engines can ignore a limit and only print a warning. `agentopo` reads the limits for CPU, memory, and processes back after it created the container, and refuses to start the agent when one is missing. It also refuses when the engine added something that nobody asked for, such as a folder of your computer or a second network.

## The Linux environment on Windows

gVisor needs Linux. On Windows, `agentopo setup` creates a [WSL 2](glossary.md#wsl-2) distro for it, with a few precautions:

| Problem | Solution |
| :--- | :--- |
| WSL normally shows Windows drives in every distro | Turned off in this one, as well as starting Windows programs |
| All distros share one network | The container engine gets a network of its own |
| A sandbox could fill your drive | The container engine stores everything in one file system with a fixed maximum size |
| Windows stops a distro that seems idle | `agentopo` keeps it awake while a sandbox runs |
| The distro is **not** a security boundary: root in it could mount the Windows drives | The agent is never in the distro itself, only in gVisor inside it |

On Linux, `agentopo setup` adds gVisor to the existing Docker Engine and leaves its other settings alone. `setup remove` restores them.

**Next:** [4. Boundaries](04-boundaries.md)
