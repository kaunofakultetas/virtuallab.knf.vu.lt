# virtuallab.knf.vu.lt

A virtual lab for practicing offensive security, red teaming, and penetration
testing. One Debian host runs the students' VMs on Incus, their network on
`labnet`, and the web application in one Compose stack.

## Layout

One Compose stack. Exactly two of its containers touch the outside world: the
endpoint is the only door in, the exit is the only door out. The VMs reach the
internet only through `labnet`'s egress proxy.

```
virtuallab.knf.vu.lt/
├── docker-compose.yml          the production stack
├── docker-compose.dev.yml      the development stack
├── runUpdateThisStack.sh       the production deploy
├── endpoint/                   INGRESS — Caddyfile + the image that bakes in vite/ and docs/
├── exit/                       EGRESS  — caddy-l4 SNI and port allowlist
├── backend/                    Node API: Incus, labnet policy, browser sessions
├── labnet/                     the lab network: a userspace switch on the VMs' taps (Go)
├── ssh-bridge/                 browser SSH terminals: websocket to SSH
├── vm-web-proxy/               web-template UIs on :8888
├── vite/                       React SPA, served from the endpoint image
├── docs/                       Docusaurus site, served from the endpoint image
├── fluentbit/                  optional log shipping to Loki
├── deploy/                     host files install.sh puts in place: units, nftables
├── install.sh                  a fresh Debian 13 host to a running lab
├── infra/                      template cleanup scripts; V1 migration helpers
├── scripts/                    operator scripts (lab-remote.sh, backup, templates)
├── virtual-lab-api-docs/       API collection
├── _DATA/                      runtime: PostgreSQL and deployment backups
└── _LOGS/                      runtime: endpoint access logs
```

Services and containers are all named `virtual-lab-*`. The exit also answers to
the short alias `exit`, which is the name the deployed `.env` uses.

## Setup

See the [install guide](./docs/content/setup/install.md).

## Development

The development stack reuses credentials and settings from `.env`.
Create an optional local override file only when your development endpoints
differ from the defaults:

```bash
cp .env.development.example .env.development
```

Then start PostgreSQL, the API with watch mode, and Vite with hot module reload:

```bash
docker compose -f docker-compose.dev.yml up
```

Open `http://localhost:5173`. Vite proxies `/api` to the backend, so browser
requests and cookies behave like the production same-origin setup. Source files
are bind-mounted; edits do not require image rebuilds.

Documentation is optional during normal application development:

```bash
docker compose -f docker-compose.dev.yml --profile docs up
```

Docusaurus is then available at `http://localhost:3001/docs/`. Stop the stack
with `Ctrl+C`; add `--remove-orphans` after topology changes, or run
`docker compose -f docker-compose.dev.yml down` separately.

## Production Deployment

A new host (Debian 13, nested virtualization, one empty disk for VMs) is set
up with one command; see the [install guide](docs/content/setup/install.md):

```bash
sudo ./install.sh --domain virtuallab.knf.vu.lt --pool-disk /dev/sdb --admin <vu id> --acme-email admin@knf.vu.lt
```

Updates deploy a committed, clean Git revision:

```bash
./runUpdateThisStack.sh
```

The script validates the Compose model, starts PostgreSQL if needed, writes a
compressed database backup under `_DATA/deployment-backups`, builds the backend,
endpoint and ssh-bridge images tagged with the current Git SHA, rebuilds labnet
(a host service) and restarts it only if its binary changed, then starts the
stack (the backend applies any new `backend/migrations/` on boot, each in its
own transaction) and waits for Compose health checks. It updates services in
place. Changes to the host files in `deploy/` are applied by running
`install.sh` again; the script warns when they differ.

If application startup fails, the previous backend and endpoint image IDs are
restored automatically when available. Database changes are not automatically
reversed; restore the backup named in the failure output after diagnosing the
failed schema or application revision.

For an explicitly disposable development environment whose checkout contains
operator overlays, `./runUpdateThisStack.sh --allow-dirty` performs the same
backup, health and rollback workflow with a uniquely tagged rehearsal image.
Never use that option for a production deployment.
