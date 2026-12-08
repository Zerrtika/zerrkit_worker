# ZerrKit Docker worker

A small agent for [ZerrKit](https://github.com/Zerrtika/ZerrKit) nodes.

**A node is a remote Docker host, not another panel.** The worker's default
deployment is **one worker container**: no panel, database or broker is needed
on the node. It deploys a **single container** by default; Compose projects are
an explicit advanced mode. It exposes two signed HTTP endpoints for on-demand
actions and can optionally consume fixed jobs from a Redis/Valkey stream. It
never runs Python plugin handlers — those stay in `zerrkit/control_panel/worker.py`.

Published images: `zerrtika/zerrkit_worker:0.1.1` and `:latest`.

## Default deployment: one container

The node needs Docker with the Compose plugin (Compose is only needed for the
advanced mode). Give the worker access to the daemon socket:

```
docker run -d --name zerrkit-worker --restart unless-stopped \
  -p 8787:8787 \
  -e ZKIT_WORKER_NODE_KEY=home_server \
  -e ZKIT_WORKER_TOKEN=<shared node secret> \
  -e ZKIT_WORKER_PANEL_URL=http://<panel-host>:8765 \
  -e ZKIT_WORKER_BIND=0.0.0.0:8787 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v zerrkit-worker-data:/app/runtime \
  zerrtika/zerrkit_worker:0.1.1
```

The ZerrKit panel generates this exact command when you add a node (or you can
deploy it over SSH from a saved SSH Toolkit connection). On Linux add
`--add-host=host.docker.internal:host-gateway` when the panel runs on the host.
Publish the port on a private interface, not the public internet: **mounting the
Docker socket is root-equivalent** and the worker port is protected only by the
shared secret.

A minimal Compose file for the same one-container deployment is in
[`docker-compose.example.yml`](docker-compose.example.yml):

```
docker compose -f docker-compose.example.yml up -d
```

Change the node key and secret first. Redis/Valkey is **not** part of this
default; it is needed only if you want scheduled jobs from the panel's stream.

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

Use a different secret per node. Docker Toolkit can deploy a single container
to the node by key; Reverse Proxy Toolkit sends its generated Compose project
as an advanced deployment. Browser requests only select the node key; the URL
and secret come from the panel's trusted registry.

## Endpoints

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/health` | Public health check; reports the reachable Docker version |
| POST | `/api/node/ping` | Signed node health check |
| POST | `/api/node/docker` | Signed deploy action (single container by default) |

Signed endpoints require `X-ZKIT-NODE-KEY` and, when a token is configured,
`X-ZKIT-NODE-TOKEN`. The default (single-container) body is:

```json
{
  "action": "deploy|remove|start|stop|restart|status|logs",
  "name": "my-app",
  "image": "nginx:latest",
  "ports": ["8080:80"],
  "env_vars": {"TZ": "Europe/Berlin"},
  "volumes": ["/srv/app:/app:ro"],
  "network": "proxy",
  "restart": "unless-stopped",
  "lines": 100
}
```

`image` is required for `deploy`; the other actions need only `name`. Action
names, container names, image references, port mappings, environment keys and
volume paths are validated, and Docker runs with an argument list (never a
shell). `deploy` removes a container with the same name first, so redeploys are
idempotent.

### Advanced: Compose projects

Set `"mode": "compose"` to deploy a multi-service project:

```json
{
  "mode": "compose",
  "action": "up|down|restart|stop|start|status|logs",
  "project": "my-stack",
  "compose": "services: ...",
  "env": "KEY=value\n",
  "files": {"extra/file.yml": "..."},
  "lines": 100
}
```

Project files are written under `ZKIT_WORKER_DATA_DIR/projects/<project>/`.
For scheduled jobs the panel publishes the same body to the Redis stream;
`{"node": "<key>", "action": "deploy", "name": "my-app", "image": "..."}` is a
single-container job, while Compose actions (`up`, `down`, …) use the advanced
mode.

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `ZKIT_WORKER_NODE_KEY` | `local` | Node key used to filter jobs and authenticate calls |
| `ZKIT_WORKER_TOKEN` | empty | Shared node secret from Settings → Nodes |
| `ZKIT_WORKER_BIND` | `127.0.0.1:8787` | HTTP listen address; set `0.0.0.0:8787` in a container |
| `ZKIT_WORKER_DATA_DIR` | `runtime` | Root for Compose projects on this node |
| `ZKIT_WORKER_DOCKER` | `docker` | Docker CLI binary |
| `ZKIT_WORKER_TIMEOUT` | `180` | Seconds allowed for one action |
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
