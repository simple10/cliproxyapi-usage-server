# CLIProxyAPI Usage Server Plugin

Usage tracking and estimated cost for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI). It breaks down usage by proxy client key, upstream credential, model, session, project, skill and subagent.

It has two parts:

- **`plugin/`.** A small CLIProxyAPI plugin written in Go. It writes each usage record to a local spool file and shows the dashboard inside the proxy's management panel. It can also show extra pages from other local services (`panels`, see SPEC §4.4). It only observes, never blocks requests, and makes no network calls on the request path.
- **`server/`.** A Python service. It reads the spool files into SQLite, prices tokens with [models.dev](https://models.dev), parses local agent transcripts (Claude Code first), and serves a JSON API and a dashboard. It can also run on its own, without the proxy.

Status: runs in production on a single VPS (phases 0–4 in [docs/SPEC.md](docs/SPEC.md)). See [deploy/RUNBOOK.md](deploy/RUNBOOK.md) for cutover and rollback.

## Layout

```
plugin/      Go plugin (c-shared library loaded by CLIProxyAPI)
server/      Python 3.15 service (Starlette + uvicorn, SQLite)
deploy/      server Dockerfile, compose example, cutover and rollback runbook
scripts/     plugin build, public-safety check
docs/        specification
reference/   local copies of reference scripts (gitignored, not published)
```

## Build the plugin

Build on Linux with the same libc and architecture as the proxy image. The official image is Debian 12 (glibc):

```sh
scripts/build-plugin.sh test   # go vet, go test -race, then build plugin/build/usage-server.so
```

It runs `CGO_ENABLED=1 go build -buildmode=c-shared` inside `golang:1.26-bookworm`. Set `REPO_URL` to put your repository URL in the plugin metadata.

The file name sets the plugin ID: `usage-server.so` gives `usage-server`.

## Build and run the server

```sh
cd server && uv sync && uv run pytest        # tests
docker build -f deploy/Dockerfile.server -t usage-server:dev .
```

The image runs `python -m usage_server.main` as a non-root user. See SPEC §5.2 for mounts and environment variables, and `deploy/docker-compose.example.yml` for a compose service.

## Deploy with airstack

[airstack](https://github.com/airstack/airstack) is an open-source fleet CLI for VPS machines. Its built-in `cliproxy` stack runs CLIProxyAPI and this usage server together. Add the stack to a machine file in your fleet repo:

```yaml
stacks:
  cliproxy:
    stack: airstack/cliproxy
    plugins:
      airstack/cliproxyapi:
        image: eceasy/cli-proxy-api:v8.1.8
        usageServer:
          version: 0.1.2                 # a release tag of this repo
          uid: 1000                      # a user that can read the transcripts
          gid: 1000
          transcriptsDir: /home/dev/.claude/projects
```

Then run `airstack deploy <machine>`. airstack:

- builds the plugin and the server image on the VPS from the release tag
- mounts the transcripts read-only and keeps the dashboard on loopback
- checks the proxy's `config.yaml` for the plugin block and the bridge token, and prints the exact steps when they are missing
- warns when the machine runs a newer version than your fleet config sets

To update, change `version` and deploy again. See [CLIPROXYAPI.md](https://github.com/airstack/airstack/blob/main/docs/CLIPROXYAPI.md) in the airstack repo for the details.
