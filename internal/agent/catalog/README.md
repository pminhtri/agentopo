# Agents

One file for each agent. `claude.yaml` is what `agentopo run claude` installs and starts.

Your own agents go into `~/.agentopo/agents/<name>.yaml`, in the same format. A file there replaces a built-in one with the same name.

| Field | Meaning |
| :--- | :--- |
| `command` | What runs in the sandbox. Your own arguments follow |
| `resume` | Arguments that continue the last conversation, for `agentopo resume`. Optional |
| `version_command` | Prints the version on the host, so that the sandbox gets the same one. Optional |
| `builder` | Image in which `install` runs, **outside any sandbox**. Pin it by digest |
| `install` | Shell commands, one per line, that put the agent below `$PREFIX`, with programs in `$PREFIX/bin`. `{{version}}` is the version on the host, or `latest` |
| `env` | Variables for the sandbox. `env` in `agentopo.yaml` may replace them. Optional |
| `provider` | File in the [provider catalog](../../provider/catalog/README.md) whose key this agent uses. Optional |
| `hosts` | What the agent must reach when it logs in by itself, without a brokered key. Optional |
| `brokered_files` | Files in the home directory for use with a brokered key. `{{base_url}}` is filled in. Optional |
| `settings` | JSON files in your home directory and the top-level keys that may be copied from them. List only plain preferences, never a key that can hold a secret, a command, or a path. Optional |
| `instructions` | Project files that the agent obeys, as patterns like those of `fs.deny_read`. `agentopo diff` and `apply` point out changes to them. Optional |

Only `$PREFIX` is copied into the project's image, so everything the agent needs must be in there.

To add a built-in agent, also add it to `liveAgents` in `internal/sandbox/live_agent_test.go` and test it.
