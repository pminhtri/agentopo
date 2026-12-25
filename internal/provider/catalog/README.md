# Model providers

One file for each provider whose API key can stay on the host. `openai.yaml` is what `credentials: [openai]` in `agentopo.yaml` refers to.

Your own providers go into `~/.agentopo/providers/<name>.yaml`, in the same format. A file there replaces a built-in one with the same name.

| Field | Meaning |
| :--- | :--- |
| `key_env` | Variable on the host that holds the real key |
| `host` | The only server that receives the key |
| `header` | Request header that carries the key |
| `scheme` | Word before the key in that header, such as `Bearer`. Optional |
| `allow` | Requests that agents need, such as `POST /v1/responses`. `*` stands for one name. List no more than necessary: the same key also reaches other data |
| `drop_headers`, `drop_query` | Headers and query parameters that would choose another account. Optional |
| `refuse_keys` | Key prefixes that must not be used, with the reason. Optional |
| `env` | Variables that lead agents to the broker. `{{base_url}}` and `{{placeholder}}` are filled in |
| `env_defaults` | The same, but `env` in `agentopo.yaml` may replace them. Optional |

Test a built-in provider with a real agent before adding it.
