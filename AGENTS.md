# AGENTS.md

Strict engineering guidelines for AI agents and contributors working on `agentopo`.

## 1. Project Context & Architecture

`agentopo` is a local-first security control plane, sandbox orchestrator, and observability toolkit for running untrusted AI agents inside isolated containers.

Two binaries live under `cmd/`:

- `cmd/agentopo`: Host CLI & control plane (Windows, macOS, Linux). Only `main.go`: signals, version, and exit status; commands live in `internal/cli`.
- `cmd/sentinel`: Static Linux helper (`CGO_ENABLED=0 GOOS=linux`, `amd64`/`arm64`) that runs **beside** gVisor sandboxes, never inside them, and streams their activity to the host.

### Current Status

Base-building phase. `agentopo run` uses gVisor by default, enforces `fs.deny_read` by leaving files out of the sandbox, and records activity (`fs.audit`). `network.allow_domains` and `network.allow_groups` are enforced by one egress proxy per session; `internal/hostgroup/catalog/` describes the built-in groups, and users add others in `~/.agentopo/host-groups/`. The same proxy brokers API keys for the providers named in `credentials`; `internal/provider/catalog/` describes the built-in ones, and users add others in `~/.agentopo/providers/`. `agentopo run <name>` installs an agent described in `internal/agent/catalog/` or in the user's `~/.agentopo/agents/`. `agentopo open` lets SSH clients on the same machine into a sandbox, which a background process (`internal/daemon`) keeps open. `agentopo resume` continues a session with its project files and the agent's home directory. `agentopo view` keeps a read-only copy of a running sandbox's files for editors. `agentopo diff` and `apply` review and copy the changes of a session. Metrics and the Web Portal do not exist. Treat these as planned work, not bugs, and never describe them as active protection. Update this section when that changes.

### Package Layout & Dependency Rules

- Keep packages **flat, cohesive, and domain-named** under `internal/` (`agent`, `audit`, `catalog`, `cli`, `config`, `daemon`, `egress`, `gateway`, `hostgroup`, `linuxenv`, `pathrule`, `provider`, `runtime`, `runtime/oci`, `sandbox`, `sentinel`, `textdiff`, `workspace`).
- **Never** create junk-drawer packages (`utils`, `common`, `helpers`, `shared`, `types`) or a premature `pkg/` directory.
- **Strict one-way DAG**: `cmd/agentopo` -> `cli` -> `sandbox` -> `{workspace, runtime/oci, linuxenv, sentinel, audit, agent, provider, gateway}`, and `{workspace, runtime/oci}` -> `runtime`. `config` and `pathrule` are the lowest layer and any package may import them. Lower packages must never know about upper layers.
- `cmd/sentinel` -> `sentinel` -> {`audit`, `egress`, `pathrule`}. `audit` and `pathrule` import no other `internal` package.
- `cli` -> `linuxenv` -> `{workspace, sentinel, runtime}`. `linuxenv` installs the environment for gVisor sandboxes and embeds the `sentinel` binaries; it never runs sandboxes for users.
- `cli` -> `daemon` -> `{sandbox, gateway, runtime, config}`. `daemon` keeps sessions open and passes requests on; it holds no sandbox logic.
- `catalog` imports no other `internal` package. It reads folders with one YAML file for each name.
- `cli` -> `textdiff`, which imports no other `internal` package and only compares two texts.
- `agent` -> `catalog`. `agent` holds what is specific to one agent, as data.
- `provider` -> `{catalog, egress}`. `provider` holds what is specific to a model provider or its agents, as data.
- `sandbox` -> `hostgroup` -> `{catalog, egress}`. `hostgroup` names the hosts of common tasks, as data.
- `gateway` imports no other `internal` package. It owns the SSH keys and port of each project.
- `egress` imports no other `internal` package and knows nothing about containers, so every isolation backend can reuse it.
- `cli` may use types from lower packages but must reach container runtimes only through `sandbox` (`Open`, `SelectBackend`, `Manager`). It may read event logs through `audit`.
- Keep `cli` thin: flag binding, terminal I/O, and exit codes only. `commands.go` holds command definitions; put everything else in a file named after its purpose (`run.go`, `output.go`). Business logic belongs in `sandbox` or lower so CLI and Web Portal share one code path.
- Prefer **composition and small consumer-side interfaces** ("accept interfaces, return structs"), such as `sandbox.Runtime`. Do not split 30-line wrappers into separate subpackages unless implementations genuinely diverge.
- **No `init()` functions** and no mutable package-level state. Wire dependencies explicitly via constructors and functional options (`type Option func(*T)`).

### Staying Vendor-Neutral

`agentopo` must work with any AI agent. Never name a vendor, model, agent, host, or key format in Go code; put it in a file of its own in `internal/agent/catalog/`, `internal/provider/catalog/`, or `internal/hostgroup/catalog/`. Only live tests may name real agents. Unit tests define their own example provider. Documentation and templates treat all providers alike.

### Adding a Model Provider

Add `internal/provider/catalog/<name>.yaml` and test it with a real agent. The README in that folder explains the fields. List only the requests that the agent needs. If the format cannot express something, extend it for every provider.

### Adding an Agent

Add `internal/agent/catalog/<name>.yaml` and an entry in `liveAgents` in `internal/sandbox/live_agent_test.go`. The README in that folder explains the fields. Pin the builder image by digest. Everything that the agent needs goes below `$PREFIX`, because only that folder is copied into the project's image.

### Adding a Container Runtime

For a Docker-compatible CLI, add its constant to `config.RuntimeBackends()` and a `Dialect` to `oci.Dialects()` in the same auto-detection order, then update the `--runtime` help text and `templates/agentopo.yaml`. Do not add per-engine `switch` statements; express differences as `Dialect` fields. Other backends implement `sandbox.Runtime` and are wired in `sandbox.Open`.

## 2. Build, Lint & Test Commands

Task names follow `object:verb` in `taskfile.yaml`. Developer tools are isolated in `tools/go.mod` so the root `go.mod` stays minimal.

- `task fmt` — Format code with `gofumpt` and `goimports`.
- `task lint` — Run `golangci-lint` v2 (`.golangci.yaml`).
- `task test` — Run all unit tests (`go test ./...`).
- `task check` — Run `lint` + `test` (**must pass with 0 issues before finishing any change**).
- `task dev:test` — Run all tests on Linux with the race detector in a container (`dev/Containerfile`). Required when changing concurrency, signals, symlinks, or file permissions, because some of those tests skip on Windows.
- `task build` — Cross-compile `sentinel` into `internal/linuxenv/dist` (`sentinel:build`) and build the host binary that embeds it (`app:build`). A plain `go build` works too, but its `agentopo setup` reports that sentinel is missing.
- Live tests change real systems and are skipped by default: `AGENTOPO_TEST_ENGINE` (`runtime/oci`), `AGENTOPO_TEST_WSL` and `AGENTOPO_TEST_HOST` (`linuxenv`, `sandbox`, `daemon`). Run the matching one when changing those packages. Never set `AGENTOPO_TEST_HOST` on a machine you want to keep. `dev/setup.Containerfile` builds a disposable one. When changing how sandboxes end, also try sleep, logoff, and restart by hand with two open sandboxes.

When calling a tool directly from PowerShell, quote the flag: `go tool '-modfile=tools/go.mod' golangci-lint run ./...`.

## 3. Modern Go & Testing

Target the Go version in `go.mod` (`go 1.27+`) and its modern standard library (`slices`, `maps`, `min`/`max`, `for i := range n`, `strings.Cut`, `SplitSeq`). The linters catch many legacy forms; these they do **not** reliably catch:

- Use `errors.AsType[T](err)` instead of `var target T; errors.As(err, &target)`.
- Use `errors.Is(err, fs.ErrNotExist)`, never `os.IsNotExist`.
- Wrap errors with `%w` (multiple `%w` verbs when combining), and never pass a possibly nil error to `%w`.
- Check Go doc deprecations (`Deprecated:`) on third-party and stdlib calls and migrate immediately.

Testing:

- **Every bug fix ships with a regression test** that fails on the old code.
- Write black-box tests (`package <pkg>_test`). Drive commands through `cli.NewRootCmd` with fake `cli.Dependencies`. Exception: tests in `cmd/` use `package main`.
- Use `t.Parallel()`, except in tests that call `t.Setenv()` or `t.Chdir()`, which cannot run in parallel.
- Use `t.Context()` and `t.TempDir()`; never touch the real `~/.agentopo` (use `sandbox.WithStateDir`).
- Inject small interfaces (`oci.Runner`, `sandbox.Runtime`, `io.Reader`) instead of heavy mock frameworks.

## 4. Code Quality Constraints

`.golangci.yaml` is the source of truth for size limits, naming, and style; generated code must satisfy it on the first pass. Beyond the linters:

- **Output**: In `cli`, write through `cmd.OutOrStdout()` / `cmd.ErrOrStderr()` and read through `cmd.InOrStdin()` so commands stay testable. Agent output goes to stdout; `agentopo` messages during `run` go to stderr. In other packages, return structured data/errors, write to an injected `io.Writer`, or log via `log/slog` with `snake_case` keys.
- **Context**: Pass `ctx context.Context` as the first parameter; never store it in structs.
- **Control flow**: Use early returns, and include `default:` in enum `switch` statements.
- **Single source of truth**: Normalize engine output once (`mapContainerState`, `decodeObjects`) and reuse it; never compare raw engine state strings elsewhere.
- **No blind suppressions**: Fix warnings at the root cause. Use `//nolint:<specific-linter> // concise reason` only when an exception is deliberate and unavoidable.

## 5. Security Mandates

`agentopo` enforces the security boundary around untrusted AI agents. Every change must uphold **fail-closed** defaults:

- **Input & Argument Hardening**: Treat `agentopo.yaml`, CLI arguments, environment variables, container inspect data, and workspace files as untrusted. Reject leading `-` on image/identifiers (flag injection), refuse NUL characters in every argument (`xargs -0` would split there), and validate env keys (`^[A-Za-z_][A-Za-z0-9_]*$`).
- **Session IDs & Deletion**: Validate every session ID with `runtime.ParseSessionID` before use. Only `internal/workspace` may build or delete result and view directories, and only `internal/audit` may do so for audit logs. Never derive a recursive delete path from unvalidated input.
- **Ambiguous Failures**: Report `runtime.ErrNotFound` only when the engine explicitly says the container is missing. On any other error, stop and delete nothing; the session may still be running or belong to another runtime.
- **Filesystem Safety**: Never mount a host folder into a sandbox, and never sync one with it; the workspace goes in as a copy and comes back only through `apply`. A view (`internal/workspace/view.go`) goes one way, out, and nothing may read it back. It leaves out files that can start something when a folder is opened; mark such entries with `on_open` in `risks.yaml`. Use least-privilege permissions (`0o600` for files, `0o750` for directories). A project's `workspace.host` must stay inside the current folder (`workspace.Confine`); only the user's own flag may leave it. `filepath.EvalSymlinks` does not follow Windows junctions, so use the resolver in `internal/workspace`. When reading through a symlink, check the fully resolved path against the workspace root; a lexical check alone misses link chains. An archive that comes back from a sandbox is hostile: write it only through `os.Root`, never create its links or devices on the host, and bound its size and entry count.
- **Resumed Sessions**: Only the workspace and home volumes outlive a container; build everything else anew, with the same checks as for a new sandbox. Never let an engine create a missing volume, because an empty workspace looks like deleted files. A failed resume must delete nothing. Hold the session's lock (`internal/sandbox/saved.go`) from the first look until its files are kept or deleted, and let only the function that took the lock release it. Refuse a session of another backend, because its engine answers "not found". Write the record before the agent starts, and never put a key in it. After `apply`, update the baseline.
- **Abandoned Sandboxes**: A sandbox must stop by itself when the `agentopo` process that runs it is gone: `sentinel` ends recorded ones, and a guard process (`internal/sandbox/guard.go`) the others. Helper processes such as `wsl.exe` outlive a killed parent, so each one must end when its input closes. Test this by killing a real process, never a helper. Its changes must stay available.
- **Applying Changes**: Only `workspace.StoredResult.Apply` writes to the user's project, and only what a review showed as pending. Compare checksums again right before each write, never overwrite what the user changed, keep the previous version, and undo everything on an error. Refuse `.git` under any spelling, links, short Windows names, and the state directory. Add files that can run code later to `internal/workspace/risks.yaml`, or to `instructions` of an agent. Escape file names and content before showing them.
- **Egress**: Allow only exact hostnames on port 443, dial the vetted public address rather than the name, and require the TLS server name to match. Never add wildcard domains or a bypass for private addresses. The one exception is `--allow-all-domains`: the user gives it on the command line for one run, no file may hold it, a session never remembers it, and private addresses stay closed. Host groups hold exact names, and never hosts where anybody can rent storage. Record a decision before any data leaves, and refuse the connection when that fails. The proxy container is the only one that joins a network with a way out: keep IP forwarding off in it, and make it listen on the session network only.
- **Container Ownership & Quotas**: Enforce `--cpus`, `--memory`, `--memory-swap`, `--pids-limit`, and, for plain containers, `--security-opt no-new-privileges:true` (gVisor sandboxes omit it so `sudo` works). Read back that the container uses the requested runtime, and never fall back to another one silently. Also refuse a container that has a bind mount, device, capability, shared namespace, or network that agentopo did not ask for, because engines add them from their own configuration files. Name every proxy variable in `--env`, because engines otherwise copy those of the host, and use no log driver. Limit volumes with `resources.disk`; only where the storage cannot do that, and never in the WSL environment, may a volume have no limit. Every quota must be finite and greater than zero, because engines may treat `0`, `NaN`, or vanishingly small values as unlimited. Read the limits back after creating a container, because engines may drop one with only a warning. Default network egress to `none` or a per-session `--internal` network, and verify before attaching that it is internal **and has no gateway**: `--internal` alone leaves the engine's machine reachable. Verify label `agentopo.managed=true` before starting, stopping, or removing any container.
- **Cancellation-Safe Cleanup**: In `defer` cleanup paths, derive a bounded context from `context.WithoutCancel(ctx)` with `context.WithTimeout` so `SIGINT`/`Ctrl+C` never leaks running containers or volumes. Never remove a sandbox whose changes could not be saved.
- **Environment Setup**: Pin every download by checksum, or by archive signature and snapshot for apt. In the WSL distro, the engine may store its files only on its own size-limited file system. Change or delete a WSL distro, Docker runtime, or directory only after its marker proves that agentopo made it. Never run `wsl --shutdown`.
- **Monitoring**: Announce a sandbox to `sentinel` before starting it, and stop it when monitoring is lost, including when the event stream ends while the sandbox still runs.
- **Brokered Keys**: A key travels only from the host's environment through the proxy's standard input into its memory. For a session in the background, it first passes through the control socket. Never put one in arguments, container settings, files, events, or error messages. A broker serves one fixed host, only the routes an agent needs, and drops every credential header from the sandbox. Remove the brokered host from the allowlist, so the agent cannot use a key of its own. `agentopo.yaml` may only name providers: a project that could pair a key with a host could steal the key. Add a built-in provider only after testing its real agent.
- **Background Process**: Whoever reaches the control socket controls every sandbox and receives keys. Protect its folder (`gateway.Protect`) before listening, and refuse to run when that fails. Never run it elevated, never give it the terminal's environment, and never log or repeat a request body. Only the holder of its lock deletes an old socket. It must not end while a session is open, except on request, and a session whose client leaves before it is ready must close.
- **SSH Access**: Listen on `127.0.0.1` only, and never publish a container port. Each connection gets its own SSH server through the engine's `exec`. Accept only the project's key, never a password. The client's private key stays on the host, readable only by the user; on Windows that takes an ACL, because file modes do nothing. Never copy a user's login into a sandbox.
- **Project Settings**: A project's file may make its sandbox stricter, but every setting that weakens it is a `Concession` in `internal/sandbox/approval.go` and needs the user's consent. When you add a setting to `config.Config`, decide whether it belongs there. Only the user's own flag may replace the question, and it is never remembered.
- **Agent Installation**: Install commands run outside gVisor, so they come only from the built-in catalog or the user's own file, never from a project. Never run code from the project's image in that build, including its `ONBUILD` instructions, which engines run without being asked. Copy only listed, plain preferences from the user's home directory, never logins, commands, or whole files. Tell the user which hosts an agent adds to a session.
- **Audit Data**: Paths and process names come from the sandbox. Validate them, never treat them as proof, and report every lost event as `audit.gap`.
- **Secrets & Cryptography**: Never log secrets or pass host credentials into sandboxes unbrokered. Use `crypto/rand` for IDs and tokens.

## 6. Wording

Use formal, descriptive names in code, tests, and sample data. Avoid tutorial placeholders (`hello`, `foo`, `bar`, `evil`): write `notes.txt`, `LOG_LEVEL`, `hostile.test`.

`docs/` is for readers who do not know the project. Describe what exists today, explain each term in `docs/handbook/glossary.md`, and list missing features only in `docs/handbook/07-limits.md`. Plans, decisions with dates, and measurements of one machine belong in `notes/`, which Git ignores. Update `docs/architecture.md` when a package or a dependency between packages changes.

## 7. Comment Policy (Minimal & High-Signal)

Write code clear enough that comments are rarely needed:

- **Never comment the obvious**: Do not narrate *what* the next line does (no `// check error`, `// parse yaml`, `// loop through items`, or ASCII banner dividers).
- **Comment *why*, not *what***: Add comments only for non-obvious invariants, security rationales, protocol quirks (e.g., Docker vs Podman state differences), or concurrency subtleties.
- **Keep comments ultra-concise**: One short sentence for exported Go doc comments (`// Manager coordinates sandbox lifecycle.`). Omit comments on unexported helpers whose names already express intent.
