<p align="center">
  <img src="assets/logo.svg" alt="upnomad logo" width="72" height="72" />
</p>

# `upnomad` (`un`) — Operate Your Nomad Stack with Ease

`upnomad` (`github.com/updetalab/upnomad`, CLI binary: `un`) is a single Go binary that wraps **HashiCorp Nomad** workflows into a clean, intuitive CLI: **no repetitive HCL boilerplate**, **automatic SSH mTLS tunnels**, **context/project isolation**, a **built-in VPS provisioner**, and **cluster backup & restore**.

> **Project Status:** Currently in early planning and gradual migration from an internal Python CLI prototype into a generic, standalone Go CLI installable via `go install`.

---

## Why `upnomad`?

HashiCorp Nomad is a rock-solid container orchestrator across multi-VPS setups, but day-to-day workflows can feel verbose (managing manual SSH tunnels, juggling `NOMAD_ADDR`/`NOMAD_TOKEN`/`NOMAD_CACERT` env vars, copying long allocation IDs to tail logs, and maintaining repetitive `.hcl` job files).

`upnomad` streamlines those workflows into ergonomic commands:

```text
Laptop / CI (`un`)
   ├── reads ~/.config/un/contexts.yaml (active context: devops, app-a, prod-eu, etc.)
   ├── opens an automatic SSH tunnel (if Nomad API is not directly reachable)
   └── talks to Nomad HTTP API + mTLS / CLI
         ├── VPS 1 (Nomad Server + Client)
         ├── VPS 2 (Nomad Client + Caddy Ingress)
         └── VPS N (Multi-region over Tailscale / WireGuard mesh)
```

---

## Getting Started (Target UX for `v0.3+`)

### 1. Installation

```bash
go install github.com/updetalab/upnomad/cmd/un@latest
```

> This installs the `un` binary into `$(go env GOPATH)/bin/un`.

### 2a. Connect to an Existing Nomad Cluster

```bash
# Via automatic SSH tunnel (keeps Nomad API closed on 127.0.0.1:4646)
un context create mycluster \
  --ssh ubuntu@203.0.113.10 \
  --ca-cert ~/.nomad/ca.pem \
  --token-file ~/.nomad/operator.token \
  --datacenter dc1 \
  --use

# Or direct HTTPS (when Nomad API is reachable over VPN/Tailscale)
un context create staging \
  --address https://nomad.internal:4646 \
  --ca-cert ~/.nomad/ca.pem \
  --token-env NOMAD_TOKEN \
  --use
```

### 2b. Bootstrap a New Cluster from Scratch (Built-in SSH Provisioner)

```bash
# 1. Provision the first VPS (fresh Ubuntu) as Nomad Server + mTLS PKI
#    (auto-injects .pub SSH key if needed and saves SSH key + Tailscale key to context)
un master init ubuntu@203.0.113.10:20187 -i ~/.ssh/id_ed25519 --name master-01

# Optional single-VPS / fallback mode (verifies >= 1800 MB RAM & CPU, pass --force to override):
un master init ubuntu@203.0.113.10:20187 -i ~/.ssh/id_ed25519 --with-worker --env staging --region id-jkt
# Or toggle worker scheduling later on an existing Master:
un master enable-worker --env staging
un master disable-worker -y

# 2. Join a second VPS (automatically inherits SSH key & Tailscale key from active context)
un worker add ubuntu@203.0.113.11:20188 --name worker-01 --env prod --region jakarta

# Optional: pre-register VM aliases in ~/.config/un/vms.yaml (auto-detects active roles & Tailscale IP)
un vm register worker-02 ubuntu@203.0.113.12:20189 --env staging
un vm sync                     # re-probe registered VMs if roles/IPs changed
un vm set worker-02 --region jakarta
un vm ls
un worker add worker-02

# Inspect / drain / remove nodes or tear down the cluster cleanly
un machine ls                  # combined view: Masters + Workers
un master ls                   # Nomad Masters only
un worker ls                   # Nomad Workers only
un worker drain worker-01 -y
un worker rm worker-01 -y
un cluster destroy -y
```

### 3. Deploy Your First Application

```bash
cd my-app
un init --name web-api --port 3000        # scaffold a concise un.yaml manifest
un deploy --dry-run                       # inspect nomad job plan without mutating the cluster
un deploy -y                              # render HCL & deploy with rolling update
```

### 4. Day-to-Day Operations

```bash
un ls                                     # list jobs, replicas, nodes, and domain endpoints
un ps                                     # list running containers/allocations
un logs web-api -f                        # stream logs without looking up alloc IDs
un exec web-api -- /bin/sh                # run a command inside a running container
un scale web-api 2 -y                     # scale task group replicas
un rollback web-api -y                    # revert to the previous job version
```

### 5. Manage Dedicated PostgreSQL VPS Hosts (`un db`)

```bash
# Bootstrap a dedicated Ubuntu/Debian VPS with Postgres 17 + PgBouncer + daily backup cron
un db init-node ubuntu@203.0.113.12 --name db-stg --env staging --mesh tailscale --default

# Create an isolated database + role + extensions (optional PgBouncer pooler DSN & BWS sync)
un db create myapp_stg --extensions pgvector,pg_trgm --pooler
un db ls
un db dsn myapp_stg --pooler --rotate-password
un db psql myapp_stg -q "SELECT version();"
un db backup myapp_stg
un db restore myapp_stg 20261223-020000/myapp_stg.dump --create --clean -y
```

### 6. Organize Workspaces with `context`

```bash
un context create devops --project devops --prefix ops- --env shared
un context create app-a  --project app-a  --env prod
un context use app-a
un context                                # inspect the currently active context
un ls                                     # shows only jobs belonging to app-a
un -c devops ls                           # inspect another context without switching
```

---

## Future Release Plan (Step-by-Step: Core to Advanced)

Features are built incrementally and validated in an isolated test environment before replacing existing production tooling.

### Milestone `v0.0.1` — Minimal NAT Bootstrap (Master + Worker) *(Current)*
Goal: prove end-to-end bootstrap on the worst-case hardware (**2x 1 GB RAM / 1 Core NAT VPS**) over custom SSH ports + Tailscale mesh + mTLS.
- [x] Reference configurations for 1 GB NAT Master and Worker ([examples/nat-1gb/](examples/nat-1gb)).
- [x] Built-in `crypto/x509` mTLS PKI generator (`ca.pem`, `server.pem`, and per-worker `client.pem`).
- [x] `un master init` (custom SSH `user@host:port`, 1 GB swap, optional `--mesh tailscale`, Nomad server-only + ACL bootstrap, auto-saved context).
- [x] `un worker add` (1 GB swap, Docker Engine, optional `--mesh tailscale`, Nomad client join outbound to Master `:4647`).
- [x] `un context` (`create`, `use`, `current`, `ls`, `unset`, `rm`) & `un status` / `un machine ls` / `un ls` over automatic SSH tunnel.
- [x] `un db` standalone PostgreSQL VPS provisioner & database lifecycle (`init-node`, `hosts`, `use`, `rm`, `ls`, `create`, `drop`, `dsn`, `psql`, `backup`, `backups`, `restore`).

### Milestone `v0.1` — Core Read, Auth & Context Management *(Foundations)*
Goal: standalone Go binary working from any directory, safely reading and debugging existing clusters.
- [ ] Go module structure (`github.com/updetalab/upnomad`, `cobra`, `hashicorp/nomad/api`, `gopkg.in/yaml.v3`).
- [ ] Context store in `~/.config/un/contexts.yaml`:
  - `un context create / use / unset / ls / rm`
  - `un context` / `un context current [--short | --json]`
  - Global `-c / --context` flag and `UN_CONTEXT` environment override.
- [ ] Flexible per-context connectivity:
  - Direct HTTPS endpoint (`--address`) **or** automatic ephemeral SSH tunnel (ephemeral local port + clean teardown).
  - Support for `ca_cert`, `token`, `token_file`, and `token_env`.
- [ ] Cluster inspection & debugging commands:
  - `un ls [--project | --tag | --json]`
  - `un ps [job] [-a | --project | --tag | --json]`
  - `un inspect <job> [--json]`
  - `un logs <job> [-f | -n | --stderr | --task | --alloc]`
  - `un exec <job> [--task | --alloc] -- <cmd>`
  - `un machine ls` (query live nodes via Nomad API) & `un tunnel [up|status|down]`.

### Milestone `v0.2` — Declarative Deploy (`un.yaml` → Nomad)
Goal: describe and deploy services without hand-authoring Nomad HCL.
- [ ] `un init` (scaffolds `un.yaml` inheriting defaults from the active context).
- [ ] `un.yaml` schema parser/validator and Nomad HCL compiler (`meta.project`, `env`/`region`/`node` constraints, `spread`, `mesh` host network, HTTP health checks, rolling `update` with `auto_revert`).
- [ ] `un deploy [un.yaml | job.hcl]` with `--render-only`, `--dry-run`, and `-y`.
- [ ] `prestart` lifecycle task support (e.g., database migrations before the main app starts).
- [ ] Pluggable runtime secrets: `env_vars`, `env_file` (`.env`), and optional `bws` (Bitwarden Secrets Manager) integration.
- [ ] Job lifecycle commands: `un scale`, `un restart`, `un rollback`, `un stop [--purge]`.
- [ ] Ingress helpers: `un caddy status` and `un caddy snippet`.

### Milestone `v0.3` — Built-in SSH Provisioner *(Onboarding & Setup)*
Goal: provision fresh VPS nodes and bootstrap a cluster with a single `un` command, without requiring Ansible or Python.
- [ ] Idempotent Go SSH provisioner (`golang.org/x/crypto/ssh`):
  - Preflight checks for OS (Ubuntu/Debian), RAM, disk, and `sudo` access.
  - Docker Engine installation and baseline UFW firewall setup.
  - Optional mesh networking integration (`--mesh tailscale` / `--mesh wireguard` / none).
- [ ] Built-in mTLS PKI generator using Go `crypto/x509` (no external `openssl` CLI dependency).
- [ ] `un cluster init <ssh-target>` — bootstraps the first Nomad Server, ACL bootstrap token, and mTLS CA, then saves the initial context automatically.
- [ ] `un machine add <ssh-target> [--env ...] [--region ...]` — installs Nomad Client, uploads client certs, and joins the cluster.
- [ ] Optional external hook support (`--post-script` or `machine_hook` in context) for custom monitoring/security agents (e.g., Beszel, Dozzle, custom firewall rules).

### Milestone `v0.4` — Maintenance & Cluster Health
Goal: safe day-to-day maintenance when rebooting, draining, or auditing cluster nodes.
- [ ] `un machine drain <node>` and `un machine ready <node>` for safe workload evacuation before server maintenance.
- [ ] `un machine rm <node>` (drain + deregister node with explicit safeguards for stateful/storage nodes).
- [ ] `un doctor` — one-command cluster health audit:
  - mTLS certificate expiration checks (`ca.pem`, server, and client certs).
  - Server quorum and cross-node mesh reachability.
  - Per-node disk/memory/swap headroom and ingress routing health checks.
- [ ] `un caddy sync` — automatically generate and apply ingress routes from `host=...` service tags.

### Milestone `v0.5` — Backup, Restore & Multi-Platform Release *(Advanced)*
Goal: disaster recovery, state durability, and zero-friction cross-platform distribution.
- [ ] `un backup`:
  - Capture Nomad Raft snapshots (`/v1/operator/snapshot`) containing jobs, ACL policies, tokens, and cluster state.
  - Bundle encrypted PKI certs and `contexts.yaml`.
  - Optional persistent host-volume backups (`tar.zst` archive or `restic` sync to S3-compatible storage).
- [ ] `un restore <bundle>`:
  - Guided Raft snapshot and volume restoration with verification and `--dry-run`.
- [ ] Automated cross-platform releases (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`) via GitHub Actions and GoReleaser for both `go install` and prebuilt binaries.

---

## Planned Go Package Layout

```text
github.com/updetalab/upnomad/
├── cmd/un/
│   └── main.go       # CLI entrypoint (builds the `un` binary)
├── internal/
│   ├── cli/          # Cobra commands and table/JSON formatters
│   ├── config/       # ~/.config/un/contexts.yaml, vms.yaml, db_hosts.yaml, and un.yaml parser
│   ├── db/           # Dedicated PostgreSQL + PgBouncer SSH provisioner & DB operations
│   ├── nomad/        # Nomad API client, HCL compiler, logs/exec/scale/revert
│   ├── provisioner/  # Built-in SSH runner, Docker/Nomad installer, crypto/x509 PKI
│   ├── backup/       # Raft snapshot, PKI bundle, and volume backup/restore
│   └── tunnel/       # Automatic SSH port-forwarder and reachability checks
├── docs/             # Architecture, files/state layout, and CLI reference (docs/README.md)
├── go.mod
└── README.md
```

---

## Credits & References

- **[HashiCorp Nomad](https://github.com/hashicorp/nomad)** — the rock-solid scheduler, orchestrator, and HTTP/mTLS API that `upnomad` builds on.
- **[Uncloud](https://github.com/psviderski/uncloud)** ([uncloud.run](https://uncloud.run)) — key inspiration for the streamlined CLI developer experience (`ls`, `ps`, `logs`, `exec`, `machine`, `context`, and concise service deployment UX).

---

## License

TBD prior to the first public release (`MIT` or `Apache-2.0`).
