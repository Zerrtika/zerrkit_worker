# ZerrKit Docker worker

A small agent for [ZerrKit](https://github.com/Zerrtika/ZerrKit) nodes.

**A node is a remote Docker host, not another panel.** The worker deploys and
manages Compose containers on the host where it runs. It exposes two signed HTTP
endpoints for on-demand actions and optionally consumes fixed jobs from the
panel's Redis/Valkey stream. It never runs Python plugin handlers — those stay
in `zerrkit/control_panel/worker.py` on the panel host.

Published images: `zerrtika/zerrkit_worker:0.1.1` and `:latest`.

## Install on a node

The node needs Docker with the Compose plugin. Run the worker with access to
the daemon socket (or point `DOCKER_HOST` at a TLS-protected daemon):

```
docker run -d --name zerrkit-worker --restart unless-stopped \
  -p 127.0.0.1:8787:8787 \
  -e ZKIT_WORKER_NODE_KEY=home_server \
  -e ZKIT_WORKER_TOKEN=<shared node secret> \
  -e ZKIT_WORKER_PANEL_URL=http://<panel-host>:8765 \
  -e ZKIT_WORKER_BIND=0.0.0.0:8787 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v zerrkit-worker-data:/app/runtime \
  zerrtika/zerrkit_worker:0.1.1
```

On Linux add `--add-host=host.docker.internal:host-gateway` to the panel container
if the worker must reach a panel on the host. To let other hosts call the worker,
publish its port on the node's private address instead of loopback; the shared
secret and a firewall must protect it. Mounting the Docker socket is
root-equivalent — never expose this worker to the public internet.

Build the binary locally with `go build -o dist/zerrkit_worker.exe .` (Windows)
or `go build -o dist/zerrkit_worker .` (macOS/Linux). `./zerrkit_worker --version`
prints the version.

## Register the node in the panel

In ZerrKit, open **Settings → Nodes** and add:

| Field | Value |
| --- | --- |
| Display name | any name you choose, e.g. `Home server` |
| Key | the same value as `ZKIT_WORKER_NODE_KEY` |
| Worker URL | `http://<node-address>:8787` |
| Shared secret | the same value as `ZKIT_WORKER_TOKEN` (16-256 characters) |

Use a different secret per node. The Reverse Proxy Toolkit's **Deploy to node**
selector and Docker Toolkit's **Deploy to node** buttons then target that host.
Browser requests only select the node key; the URL and secret come from the
panel's trusted registry.

### Docker Compose

[`docker-compose.example.yml`](docker-compose.example.yml) starts Valkey, a
panel and the worker as one stack. The panel enqueues jobs with
`ZKIT_SCHEDULER_TRANSPORT=worker`; the worker consumes them:

```
docker compose -f docker-compose.example.yml up -d
```

Change the passwords and node secret first. Scheduled jobs use a JSON config
such as `{"node": "home_server", "action": "up", "project": "my-stack",
"compose": "services: ..."}`. The main app also ships
[`docker-compose.worker.example.yml`](https://github.com/Zerrtika/ZerrKit/blob/main/docker-compose.worker.example.yml)
with PostgreSQL added.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/health` | Public health check; reports the reachable Docker version |
| POST | `/api/node/ping` | Signed node health check |
| POST | `/api/node/docker` | Signed Compose action |

Signed endpoints require `X-ZKIT-NODE-KEY` and, when a token is configured,
`X-ZKIT-NODE-TOKEN`. The deploy body is:

```json
{
  "action": "up|down|restart|stop|start|status|logs",
  "project": "my-stack",
  "compose": "services: ...",
  "env": "KEY=value\n",
  "files": {"extra/file.yml": "..."},
  "lines": 100
}
```

`compose`, `env` and `files` are optional on repeated actions; the worker keeps
each project under `ZKIT_WORKER_DATA_DIR/projects/<project>/`. Action names,
project names and file names are validated against fixed allowlists, file writes
stay inside that directory, and Docker runs with an argument list (never a
shell). Supported fixed actions map to `docker compose up -d --remove-orphans`,
`down`, `restart`, `stop`, `start`, `ps` and `logs --tail <lines>`.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `ZKIT_WORKER_NODE_KEY` | `local` | Node key used to filter jobs and authenticate calls |
| `ZKIT_WORKER_TOKEN` | empty | Shared node secret from Settings → Nodes |
| `ZKIT_WORKER_BIND` | `127.0.0.1:8787` | HTTP listen address; set `0.0.0.0:8787` in a container |
| `ZKIT_WORKER_DATA_DIR` | `runtime` | Root for Compose projects on this node |
| `ZKIT_WORKER_DOCKER` | `docker` | Docker CLI binary |
| `ZKIT_WORKER_TIMEOUT` | `180` | Seconds allowed for one Compose action |
| `ZKIT_WORKER_REDIS_URL` | empty | Optional broker for scheduled jobs; HTTP works without it |
| `ZKIT_WORKER_STREAM` | `zerrkit:jobs` | Job stream (must match the panel) |
| `ZKIT_WORKER_GROUP` | `zerrkit-workers-<node>` | Consumer group; one per node |
| `ZKIT_WORKER_PANEL_URL` | `http://127.0.0.1:8765` | Panel that receives job results |

## Security

- Keep the panel's authentication enabled and use a distinct secret per node.
- Bind the worker to a private interface or publish it on loopback; use `rediss://`
  for the broker when scheduled jobs are enabled.
- Mounting the Docker socket grants root-equivalent control of the node. Do not
  expose the worker or the socket to untrusted networks.
- Results are sent to the panel's `/api/nodes/result` with the same signed
  headers. The panel records them in its job run log.
