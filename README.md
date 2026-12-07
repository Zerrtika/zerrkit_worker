# ZerrKit Go worker

A small, stateless worker for [ZerrKit](https://github.com/Zerrtika/ZerrKit).
It consumes job ids from the shared Redis/Valkey stream and reports results back
to a panel through a fixed endpoint authenticated with the node key; when a
shared node token is configured it is sent as an additional header.

**Scope:** the Go worker deliberately does **not** execute Python plugin
handlers. Go cannot load the panel's trusted `pages.py` modules, so those jobs
must stay in `zerrkit/control_panel/worker.py`. This worker is for stateless jobs
(health checks, lightweight HTTP probes) and demonstrates the split-panel/worker
model for named nodes.

## Build

```
go build -o dist/zerrkit_worker.exe .     # Windows
go build -o dist/zerrkit_worker .         # macOS/Linux
```

## Docker

Published images: `zerrtika/zerrkit_worker:0.1.0` and `:latest`.

```
docker run --rm \
  -e ZKIT_WORKER_REDIS_URL=redis://host.docker.internal:6379/0 \
  -e ZKIT_WORKER_PANEL_URL=http://host.docker.internal:8765 \
  -e ZKIT_WORKER_NODE_KEY=my-node \
  -e ZKIT_WORKER_TOKEN=<shared node secret> \
  zerrtika/zerrkit_worker:0.1.0
```

On Linux add `--add-host=host.docker.internal:host-gateway` so the container can
reach the host. The image contains only the worker binary; it exposes no port and
needs a reachable broker and panel. To build locally:

```
docker build -t zerrkit_worker:local .
```

The published image is built from the matching commit on GitHub with OCI
metadata labels.

### Docker Compose

[`docker-compose.example.yml`](docker-compose.example.yml) starts Valkey, a
ZerrKit panel and the worker as one stack. The panel uses
`ZKIT_SCHEDULER_TRANSPORT=worker` (enqueue only) and the worker consumes the
shared stream:

```
docker compose -f docker-compose.example.yml up -d
```

Change the passwords and node secret first. Register a node in the panel at
**Settings → Nodes** with the same key and secret as `ZKIT_WORKER_NODE_KEY` and
`ZKIT_WORKER_TOKEN`, then give scheduled jobs a JSON config such as
`{"action": "noop", "node": "zerrkit-worker"}`. The main app repository also
ships a
[full stack example](https://github.com/Zerrtika/ZerrKit/blob/main/docker-compose.worker.example.yml)
with PostgreSQL, Valkey, the panel and this worker.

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

Supported fixed actions: `noop` and `http_check`. `http_check` accepts only
`http://` or `https://` URLs from the trusted job config and treats 2xx/3xx as
success. Unsupported actions are rejected, and messages for a different node are
acknowledged and skipped; no action name or URL from a browser becomes a command.

## Security

The worker always sends `X-ZKIT-NODE-KEY` and sends `X-ZKIT-NODE-TOKEN` only when
a shared token is configured. Keep the panel and worker on a private network,
keep panel authentication enabled (it is on by default in ZerrKit 0.1.0), and
use `rediss://` for the broker.
