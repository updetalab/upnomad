# CLI Command Reference

## Global Flags

- `-c, --context <name>`: override the active context for a single command (`all` clears filters).
- Environment overrides:
  - `UN_CONFIG_DIR`: override `~/.config/un`
  - `UN_CONTEXT`: override active context name
  - `UN_DB_HOST`: override default `un db` host
  - `TS_AUTHKEY`: Tailscale reusable pre-authorized auth key
  - `UN_SSH_STRICT_HOSTKEY`: enforce `StrictHostKeyChecking=yes` when set to `1`/`yes` (default: `accept-new`)
  - `NOMAD_ADDR`, `NOMAD_TOKEN`, `NOMAD_CACERT`: fallback Nomad connection vars when no context is active

---

## `un vm` — Raw VPS / VM Inventory & SSH Prep

```bash
# Register a VPS alias, auto-detect active roles (stock/master/worker/db), and verify SSH/sudo
un vm register worker01 ubuntu@203.0.113.11:20250 -i ~/.ssh/id_ed25519 --env staging

# Add, edit, or clear ENV and REGION inventory labels on a VM
un vm set master01 --env lab --region nat-lab
un vm set master01 --clear-env --clear-region

# Rename a saved VM alias in ~/.config/un/vms.yaml (does not change OS hostname)
un vm rename dua db-stg

# Re-probe registered VMs via SSH and sync ROLE / MESH_IP / ENV / REGION
un vm sync [worker01]

# List registered VMs (filterable by --role stock|master|worker|db; -v shows Nomad node & SSH key)
un vm ls [-v]
un vm ls --role stock --json

# Open an interactive SSH shell or run a one-shot command on a registered VM
un vm ssh worker01
un vm ssh worker01 -- uname -a

# Remove a VM alias from ~/.config/un/vms.yaml (does not touch the remote VPS)
un vm rm worker01 -y
```

> Note: When `-p` / `:PORT` is omitted, `un` leaves the port unset so OpenSSH honors `~/.ssh/config` host aliases. When `-i` is omitted, `un` inherits the active context's `ssh.key_path` (then falls back to `~/.ssh/id_ed25519` or `~/.ssh/id_rsa`).

---

## `un context` — Cluster & Project Contexts

```bash
un context                         # show active context and source
un context current --short         # print active context name only
un context ls [--json]             # list all saved contexts
un context create <name> [flags]   # create or update a context (--ssh, --address, --db-host, --tailscale-key, --use)
un context use <name>              # switch active context (`all` resets)
un context unset                   # reset active context to `all`
un context rm <name>               # delete a saved context
```

---

## `un master`, `un worker`, & `un machine` — Cluster Nodes

```bash
# Master (Nomad server) commands (`--mesh`: tailscale | headscale | wireguard | none)
un master preflight <user@host[:port]|vm_alias> [--mesh tailscale|wireguard] [--wg-iface wg0]
un master init <user@host[:port]|vm_alias> [-i key] [--name master-01] [--servers 1|3] [--datacenter lab] [--mesh tailscale|headscale|wireguard|none] [--login-server https://hs.example.com] [--wg-iface wg0] [--post-script hook.sh] [--skip-preflight] [--dry-run]
un master join <user@host[:port]|vm_alias> [--name master-02] [--servers 3] [--mesh ...] [--post-script hook.sh] [--dry-run]
un master init <target> --with-worker [--volume name=/host/path] [--env staging] [--region default] [--force]   # colocate Worker on Master (needs >= 1800 MB RAM unless --force)
un master enable-worker [--env staging] [--region default] [--force] [--dry-run]
un master disable-worker [-y] [--dry-run]
un master ls [-v] [--json]

# Worker (Nomad client) commands (target Nomad node name/ID; SSH resolved via vms.yaml)
un worker add <user@host[:port]|vm_alias> [--name worker-01] [--volume name=/host/path] [--mesh ...] [--login-server ...] [--wg-iface wg0] [--post-script hook.sh] [--skip-preflight] [--env staging] [--region nat-lab] [--force] [--dry-run]
un worker ls [-v] [--json]
un worker drain <node_name_or_id> [--deadline 2m] [-y]
un worker ready <node_name_or_id>
un worker rm <node_name_or_id> [--remove-vm] [-y]

# Combined view across Masters and Workers (-v includes SSH endpoints from vms.yaml)
un machine ls [-v] [--json]
```

---

## `un cluster`, `un status`, `un ls`, & Workload Debugging (`v0.1`)

```bash
un status [--json]                                         # show leader, server members, ready worker count, and job count
un ls [--project P] [--prefix X] [--tag T] [--json]        # list Nomad jobs (inherits project/prefix/tags from active context)
un ps [job] [-a] [--project P] [--prefix X] [--tag T]      # list running allocations (or all with -a)
un inspect <job> [--json]                                  # inspect job spec, extracted endpoints, task groups, deployment, and allocs
un logs <job> [-f] [-n 100] [--stderr] [--task T] [--alloc ID]
un exec <job> [--task T] [--alloc ID] [-t] -- <cmd...>     # execute a command inside a running job container
un ui [--port 14646] [--no-open]                           # open official Nomad Web UI via authenticated local HTTP proxy (?ott=)
un cluster destroy [--remove-vms] [-y]                     # uninstall Nomad on cluster VPSes (VMs revert to stock unless --remove-vms)
```

---

## `un init`, `un deploy`, Lifecycle & `un caddy` (`v0.2`)

```bash
un init [--name app] [--image img] [--port 80] [--domain app.example.com] [--file un.yaml] [--force]
un deploy [un.yaml | job.hcl] [--var-file vars.hcl] [--var key=val] [--render-only] [--show-secrets] [--dry-run] [--secrets-mode env|nomad-var] [--wait=true] [--wait-timeout 5m] [--bws-project-id UUID] [-y]
un scale <job> <count> [--group <name>]
un restart <job> [--alloc <id_or_prefix>] [--task <name>]
un rollback <job> [--version N] [-y]
un stop <job> [--purge] [-y]
un caddy status [--vm <alias>] [--json]
un caddy snippet [job | un.yaml] [--domain example.com --upstream 100.x:port]
un caddy sync [--vm <alias>] [--caddyfile /etc/caddy/Caddyfile] [--dry-run] [-y]
```

---

## `un doctor`, `un backup`, & `un restore` (`v0.4` – `v0.5`)

```bash
un doctor [--cert-warn-days 30] [--json]                   # audit certs, server quorum, node RAM/disk headroom, and ingress routes
un backup [--out cluster.tar.gz.enc] [--passphrase-env UN_BACKUP_PASSPHRASE] [--include-volumes] [--remote s3:bucket] [--dry-run] [--json]
un restore <bundle> [--passphrase-env UN_BACKUP_PASSPHRASE] [--skip-raft] [--skip-config] [--skip-volumes] [--dry-run] [-y]
```

---

## `un db` — Dedicated PostgreSQL VPS Hosts & Databases

```bash
un db hosts [--json]                                         # list registered DB hosts
un db use <host>                                             # set default DB host
un db rm <host> [-y]                                         # remove local DB host registration
un db init-node <user@host[:port]|vm_alias> [--tls] [flags]    # install Postgres (--pg-version 17|18, --pg-image, --tls ssl=on) + PgBouncer + cron backup
un db ls [--host <h>] [--json]                               # list databases on host
un db create <db_name> [--extensions pg_trgm,uuid-ossp] [--pooler] [--bws-key KEY] [--json]
un db drop <db_name> [--force] [--drop-user] [-y]
un db dsn <db_name> [--pooler] [--rotate-password] [--bws-key KEY] [--json]
un db psql [db_name] [-q "SELECT 1;"]
un db backup [db_name] [--local-only] [--json]
un db backups [--host <h>] [--json]
un db restore <db_name> <backup_file_or_s3_path> [--create] [--clean] [-y]
```

---

## `un tunnel` — Persistent Background SSH Tunnels (DB & Nomad)

```bash
un tunnel up db [db_host] [--port 16432] [--direct]   # background tunnel to PgBouncer (:6432) or Postgres (:5432)
un tunnel up nomad [context] [--port 14646]           # background tunnel to Nomad Web UI / HTTPS API (:4646)
un tunnel ls [--json]                                 # list tunnels and live PID/port health (`alive` | `stale`)
un tunnel rm <name> | --all | --stale                 # stop background tunnel and remove from tunnels.yaml
```

---

## `un mcp` — Model Context Protocol Stdio Server (`kilo-cli` / AI Agents)

```bash
un mcp                     # start MCP stdio server (cluster, workloads, db create/sync to BWS, deploy)
un mcp --read-only         # expose read-only inspection and deploy_plan tools only (or set UN_MCP_READ_ONLY=1)
```
