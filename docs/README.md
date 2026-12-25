# Documentation

`agentopo` runs AI agents in a sandbox on your own computer, records what they do, and lets you review their changes before anything reaches your project.

New to words such as *sandbox*, *kernel*, or *egress*? The [glossary](handbook/glossary.md) explains every term that these pages use.

## Where to start

| You want to | Read |
| :--- | :--- |
| Install it and run an agent | [Getting started](handbook/01-getting-started.md) |
| Know what it protects you from, and what not | [Threat model](handbook/02-threat-model.md) and [Limits](handbook/07-limits.md) |
| Understand how it works | [Architecture](architecture.md), then the [handbook](handbook/README.md) |
| Know which technology is used, and why | [Technology stack](techstack.md) |
| Read or process the activity log | [Activity log](handbook/05-activity-log.md) |
| Change the code | [Architecture: code structure](architecture.md#code-structure) and [AGENTS.md](../AGENTS.md) |
| Add an agent or a model provider | [Agent catalog](../internal/agent/catalog/README.md), [provider catalog](../internal/provider/catalog/README.md) |

## What these pages contain

- **[architecture.md](architecture.md)**: the parts, how they are layered, and what happens during a session.
- **[techstack.md](techstack.md)**: the languages, libraries, and system software, with the reason for each.
- **[handbook/](handbook/README.md)**: a guided tour, from the first sandbox to the details of each boundary.

These pages describe what the program does today. What does not exist yet is listed in [Limits](handbook/07-limits.md#not-there-yet) and nowhere else.
