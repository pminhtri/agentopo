# 7. Limits

No sandbox is perfect. This chapter lists what `agentopo` does not do, so that you can judge whether it is enough for you.

`agentopo` is at an **early stage**. Its commands and file formats can still change.

## What no setting can change

- **An allowed host can receive your code.** The proxy checks *where* data goes, not *what* it is.
- **Applied changes run on your computer.** `agentopo` marks risky files, but it cannot recognize every bad line of code. Reading is up to you.
- **What the agent may see, it may use.** That includes a login that you enter in the sandbox, and a secret in a file that no `fs.deny_read` pattern matches.
- **A brokered key can still cost money.** The agent cannot see it, but it can use the model.
- **What the agent prints reaches your terminal unchanged.** Control characters can change what you see there, or in some terminals the clipboard. Check a command before you paste it.
- **Software has flaws.** A flaw in gVisor, WSL 2, or the virtual machine below it could let an agent out.

## What is limited today

| Area | Limit |
| :--- | :--- |
| macOS | Only plain containers: shared kernel, no record of file activity |
| Speed | Work with many small files is considerably slower |
| Disk | On Linux, and in plain containers, an agent can fill the disk. See [Resource limits](03-isolation.md#resource-limits) |
| Settings | `agentopo` asks before a project weakens its sandbox, but it cannot tell whether a host is trustworthy |
| Internet | HTTPS on port 443 only. Tools must respect the `HTTPS_PROXY` variable |
| Log | Renamed and deleted files appear without their path |
| Subscriptions | The key broker works with API keys, not with logins of a subscription |
| Images | An agent started by its name needs an image based on glibc, such as Debian or Ubuntu, not Alpine |
| Project copy | Changes that you make on your computer do not reach a running or resumed sandbox |
| Review | `agentopo view` shows the files of a running sandbox, but `diff` and `apply` work only after it has stopped. Workspaces above 4 GB are too large for `view` |
| Background process | If it is killed, all its sandboxes stop. Their work is kept |

## What has not been tested enough

- **ARM computers.** The program is built for them, but gVisor sandboxes were tested on x86-64 only.
- **Sleep, sign-out, and restart with an open sandbox.** Recovery was tested by ending the processes and the Linux environment, not with long sleep or a real restart. If a sandbox has stopped afterwards, `agentopo resume` continues it.
- **Editors.** Remote editing through SSH should work, but has not been tested with a particular editor. Read the [warning](04-boundaries.md#ssh) first.

Reports about these are welcome.

## Not there yet

These would be useful but do not exist, in no particular order:

- a graphical interface,
- metrics for Prometheus and Grafana,
- gVisor sandboxes on macOS,
- desktop apps with their own display inside the sandbox,
- comparing and applying changes while a sandbox is running.

**Back to:** [Handbook](README.md)
