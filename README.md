# ZerrKit Go worker

A small, stateless worker for [ZerrKit](https://github.com/Zerrtika/ZerrKit).
It consumes job ids from the shared Redis/Valkey stream and reports results back
to a panel through a fixed, token-authenticated endpoint.

**Scope:** the Go worker deliberately does **not** execute Python plugin
handlers. Go cannot load the panel's trusted `pages.py` modules, and
[`RESEARCH.md`](../RESEARCH.md) recommends IPC/RPC for this case. Use
`zerrkit/control_panel/worker.py` for plugin/scheduler jobs. The Go worker is
useful for stateless jobs (health checks, lightweight HTTP probes) and as a
demonstration of the multi-node split.

## Build

```
go build -o dist/zerrkit_worker.exe .     # Windows
go build -o dist/zerrkit_worker .         # macOS/Linux
```

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `ZKIT_WORKER_REDIS_URL` | `redis://127.0.0.1:6379/0` | Shared Redis/Valkey URL |
| `ZKIT_WORKER_STREAM` | `zerrkit:jobs` | Job stream (must match the panel) |
| `ZKIT_WORKER_GROUP` | `zerrkit-workers-<node>` | Consumer group; one per node |
| `ZKIT_WORKER_NODE_KEY` | `local` | Node key used to filter jobs and authenticate |
| `ZKIT_WORKER_PANEL_URL` | `http://127.0.0.1:8765` | Panel that receives results |
| `ZKIT_WORKER_TOKEN` | empty | Shared node secret from Settings → Nodes |

On the panel:

- configure the Redis/Valkey cache in Settings (or `ZKIT_CACHE_*`);
- set `ZKIT_SCHEDULER_TRANSPORT=stream` (or `worker` if no Python worker runs);
- add the same node key, panel URL and secret under **Settings → Nodes**;
- create a scheduled job whose JSON config includes
  `{"action": "noop", "node": "<node key>"}`.

Supported fixed actions: `noop` and `http_check` (with `{"url": "https://…"}`
in the job config). Unsupported actions are rejected; no action name ever
becomes a command.

## Security

The worker authenticates to the panel with `X-ZKIT-NODE-KEY` and
`X-ZKIT-NODE-TOKEN` headers. Keep the panel and worker on a private network,
enable panel authentication, and use `rediss://` for the broker.
