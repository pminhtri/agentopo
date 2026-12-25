# Host groups

One file for each group. `network.allow_groups: [npm]` in `agentopo.yaml` allows the hosts in `npm.yaml`.

Your own groups go into `~/.agentopo/host-groups/<name>.yaml`, in the same format. A file there replaces a built-in one with the same name.

| Field | Meaning |
| :--- | :--- |
| `hosts` | Exact host names. Wildcards are not possible |

Rules for a built-in group:

- Follow a real download first. Package servers often redirect to other hosts.
- Leave out hosts where anybody can rent storage, such as `storage.googleapis.com`. An agent could send files to its own account there. Say so in the file when something does not work because of it.
- Every group is a way out for data. Keep it as small as the task allows.
