# Handbook

A guided tour of `agentopo`. Read the chapters in order, or jump to the one you need. Each stands on its own and links the terms it uses to the [glossary](glossary.md).

| Chapter | Question it answers |
| :--- | :--- |
| [1. Getting started](01-getting-started.md) | How do I install it, run an agent, and get the result? |
| [2. Threat model](02-threat-model.md) | What can go wrong with an AI agent, and what does `agentopo` do about it? |
| [3. Isolation](03-isolation.md) | How does the sandbox keep the agent in? |
| [4. Boundaries](04-boundaries.md) | How do files, network, keys, and SSH cross into and out of the sandbox? |
| [5. Activity log](05-activity-log.md) | What is recorded, how do I read it, and how far can I trust it? |
| [6. Examples and comparison](06-examples.md) | What happens in a real attack? How does it compare with other sandboxes? |
| [7. Limits](07-limits.md) | What does it not protect against, and what is missing? |
| [Glossary](glossary.md) | What does this word mean? |

For the structure of the program, see [architecture.md](../architecture.md). For the technology behind it, see [techstack.md](../techstack.md).

## If you have only five minutes

1. An AI agent can be tricked by text that it reads. Asking it to behave is not protection.
2. `agentopo` puts the agent in a [sandbox](glossary.md#sandbox) with its own [kernel](glossary.md#kernel) and a **copy** of your project. Secrets are left out of the copy.
3. The sandbox has no way to the internet except a [proxy](glossary.md#egress-proxy) that allows only the hosts you listed.
4. A program outside the sandbox records every file that the agent opens and every connection that it tries.
5. When the agent is done, you look at its changes and decide which ones reach your project.
