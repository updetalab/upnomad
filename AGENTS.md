# AI Agent Operational & Development Guide (`upnomad` / `un`)

`upnomad` (`un`) is a single Go CLI binary (`github.com/updetalab/upnomad`) for bootstrapping, inspecting, deploying to, and operating HashiCorp Nomad clusters and dedicated PostgreSQL VPS hosts over SSH mTLS tunnels and mesh networks (Tailscale, Headscale, WireGuard).

This file provides structured, deterministic guidance for **AI agents** either **using `un` to operate infrastructure** or **modifying the `upnomad` codebase**.

---

## 1. Operating Rules for AI Agents Using `un`

1. **Always inspect before mutating:**
   - Use JSON output (`--json`) whenever available for reliable parsing:
     `un context ls --json`, `un vm ls --json`, `un master ls --json`, `un worker ls --json`, `un machine ls --json`, `un status --json`, `un ls --json`, `un ps --json`, `un inspect <job> --json`, `un doctor --json`, `un db ls --json`, `un db hosts --json`, `un tunnel ls --json`, `un caddy status --json`.
   - Prefer dry-runs before destructive or state-changing actions:
     `un master init ... --dry-run`, `un worker add ... --dry-run`, `un deploy --render-only`, `un deploy --dry-run`, `un caddy sync ... --dry-run`, `un backup --dry-run`, `un restore <bundle> --dry-run`.
2. **Protect secrets and credentials:**
   - Never pass `--show-secrets` on `un deploy --render-only` unless explicitly debugging locally in private.
   - Prefer `secrets_mode: nomad-var` in `un.yaml` (or `--secrets-mode nomad-var`) so `.env` / Bitwarden Secrets (`bws`) values are stored in Nomad Variables (`nomad/jobs/<job>`) and injected via `template` rather than embedded in HCL job history.
   - Never read or print `~/.config/un/clusters/*/token`, `*-key.pem`, `.nomad-tokens.yml`, or DB passwords into logs/answers.
3. **Non-interactive execution:**
   - Mutating commands prompt for confirmation unless `-y` / `--yes` is passed (`un deploy -y`, `un scale`, `un rollback -y`, `un stop -y`, `un worker drain -y`, `un worker rm -y`, `un cluster destroy -y`, `un caddy sync -y`, `un restore -y`, `un vm rm -y`, `un db rm -y`, `un db drop -y`).
   - Only pass `-y` after presenting/verifying the dry-run plan or receiving explicit user approval.
4. **Respect external IaC boundaries:**
   - If the active context points to an externally managed cluster (e.g., Ansible/OpenTofu), restrict default actions to read-only inspection (`status`, `ls`, `ps`, `inspect`, `logs`, `exec`, `doctor`, `vm sync`, `deploy --dry-run`) unless the user asks to mutate workloads.
5. **Context & isolation:**
   - Override context per command with `-c <name>` (never assume global `current` context matches the target directory; verify first with `un context current --short`).
   - Redirect config storage during tests/experiments using `UN_CONFIG_DIR=/tmp/un-test`.
6. **Non-blocking & interactive commands:**
   - `un logs <job> -f` and `un ui` block until SIGINT/Ctrl+C. Use `un logs <job> -n 100` (non-follow; auto-falls back to `stderr` if `stdout` is empty) or `un ui --no-open` in background only when explicitly needed.
   - `un exec` supports `--` before the remote command: `un exec <job> -- <cmd...>`.

---

## 2. Mental Model & State Files (`~/.config/un/`)

All YAML/state files in `~/.config/un/` carry `DO NOT EDIT manually` headers and are written atomically under `flock` (`internal/config/atomic.go`). Mutate them through `un` subcommands only.

| Command Group | Responsibility | State File / Backend |
| :--- | :--- | :--- |
| `un vm` | VPS SSH aliases, host probing via `sudo`, role & mesh IP sync | `~/.config/un/vms.yaml` |
| `un context` | Cluster connection profile, SSH target, CA, token, filters | `~/.config/un/contexts.yaml` |
| `un master` | Nomad Server bootstrap (`init`), HA peers (`join`), `preflight`, `enable-worker` | `~/.config/un/clusters/<ctx>/pki/` + Nomad |
| `un worker` | Nomad Client join (`add` with `--volume`), `drain`, `ready`, `rm` | Nomad `/v1/nodes` + `vms.yaml` |
| `un machine` | Unified read-only view of Masters + Workers | Nomad `/v1/agent/members` + `/v1/nodes` |
| `un deploy` / `init` | Compile `un.yaml` -> HCL2, manage Nomad Variables, wait on rollout | `un.yaml` + Nomad `/v1/jobs` |
| `un ls`/`ps`/`inspect`/`logs`/`exec`/`ui` | Workload debugging + local authenticated UI reverse proxy (`?ott=`) | Nomad HTTP API via SSH tunnel |
| `un doctor` | Audit mTLS cert expiry/CA sig, Raft quorum, node RAM/disk, ingress routes | PKI + Nomad `/v1/operator/*`, `/v1/client/stats` |
| `un caddy` | Inspect `host=` service routes, render snippets, merge/reload `/etc/caddy/Caddyfile` | Nomad tags + SSH to ingress VPS |
| `un db` | Dedicated PostgreSQL 17/18 (`--tls`) + PgBouncer + `rclone`/S3 backup hosts | `~/.config/un/db_hosts.yaml` + remote `/opt/upnomad/postgres/` |
| `un tunnel` | Persistent background SSH port forwards (`:6432`, `:5432`, `:4646`) | `~/.config/un/tunnels.yaml` + `.pid` |
| `un backup` / `restore` | Nomad Raft snapshot + AES-256-GCM PKI/config + optional SSH volume tarballs | `.tar.gz` / `.tar.gz.enc` + optional `rclone` |
| `un mcp` | Native Model Context Protocol (`mark3labs/mcp-go`) stdio server for `kilo-cli` & AI agents (`--read-only`) | In-process `internal/*` + BWS secret redaction |

---

## 3. Declarative `un.yaml` Schema (`internal/deploy/deploy.go`)

```yaml
name: web-api                    # required; ^[a-z0-9][a-z0-9-]{0,62}$
project: updeta                  # optional; sets meta.project (used by `un ls/ps --project`)
datacenter: lab                  # default: active context datacenter or "lab"
type: service                    # "service" (default) | "batch" | "system"
tags: [api, web]                 # added to meta.tags and Nomad service tags

image: ghcr.io/org/api:v1        # required
command: ["./server"]            # optional Docker entrypoint override
args: ["--port", "3000"]         # optional args
replicas: 1                      # default: 1
port: 3000                       # 0 disables network/service blocks
static_port: false               # true -> static = <port>; false -> to = <port>
network: mesh                    # "default" | "mesh" (host_network "mesh")
domains: [api.example.com]       # emits service tag "host=<domain>" with provider="nomad"

volumes:
  - name: uploads
    source: app-uploads          # Nomad host_volume name declared on worker
    type: host                   # "host" (default) | "csi"
    destination: /app/uploads    # required absolute container path
    read_only: false

resources:
  cpu: 250                       # MHz (default: 250)
  memory: 256                    # MB (default: 256)

placement:
  env: staging                   # constraint ${meta.env} = ...
  region: nat-lab                # constraint ${meta.region} = ...
  node: ""                       # constraint ${node.unique.name} = ...
  spread: node                   # "node" (${node.unique.id}) | "region" | "dc" | custom attr

health:
  path: /health                  # HTTP check path (skipped if empty or port == 0)
  interval: 10s
  timeout: 2s

update:
  max_parallel: 1
  min_healthy_time: 10s
  healthy_deadline: 3m
  auto_revert: true

prestart:                        # optional lifecycle hook (hook = "prestart")
  image: ""                      # defaults to main service image
  command: ["./migrate"]
  sidecar: false

secrets_mode: nomad-var          # "env" (default) | "nomad-var" (stores secrets in nomad/jobs/<name>)
env_vars:                        # tier 1 (plain non-secret config)
  PORT: "3000"
env_file: .env                   # tier 2 (string or list of .env files; marked secret)
bws:                             # tier 3 (Bitwarden Secrets CLI `bws`; marked secret)
  project_id: ""                 # defaults to BWS_PROJECT_ID
  secrets:
    DATABASE_URL: DB_URL_STG
```

---

## 4. Codebase Architecture (For Contributor Agents)

```text
cmd/un/main.go                  # CLI entrypoint (prints ERROR: ... to stderr, exits 1)
internal/
  backup/                       # Raft snapshot + AES-256-GCM bundle create/restore
  cli/                          # Cobra commands, arg validators, spinners, offline/flag tests
  config/                       # Atomic flock YAML stores (`contexts`, `vms`, `db_hosts`)
  db/                           # Postgres 17/18 + PgBouncer Compose templates, SQL/BWS/rclone ops
  deploy/                       # `un.yaml` parser, dotenv/BWS resolver, HCL2 compiler, scaffold
  mcpserver/                    # Native MCP stdio tool server (`un mcp`, read-only mode, BWS DSN sync)
  nomad/                        # Filtered queries, Logs/Exec, Plan/Deploy/Wait, doctor, Caddy sync
  pki/                          # Pure-Go ECDSA P-256 mTLS CA & leaf cert generation/inspection
  provisioner/                  # SSH bootstrap (`master init/join`, `worker add`, preflight, teardown)
  sshx/                         # OpenSSH CLI runner (`Run`, `RunBytes`, `RunInput`, `EnsureAccess`)
  tunnel/                       # Ephemeral & detached SSH tunnels + authenticated `un ui` HTTP proxy
```

### Verification Commands (Always run after Go edits)

```bash
go test -race -count=1 ./...
go vet ./...
go build -o bin/un ./cmd/un
```

Rules when editing Go code:
- Preserve generated file headers (`# Code generated by upnomad (un). DO NOT EDIT manually`).
- Write all local config/state updates through `config.WriteFileAtomicLocked`.
- Keep all CLI text, flags, errors, and docs in English.
- Update `docs/cli-reference.md` and `TODO.md` when adding or modifying user-facing flags/commands.
