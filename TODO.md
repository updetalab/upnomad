# Roadmap & TODO (`upnomad`)

Features are built incrementally and validated in an isolated test environment before replacing existing production tooling.

## `v0.0.1` — Minimal NAT Bootstrap (Master + Worker) *(Validated)*
Goal: prove end-to-end bootstrap on worst-case hardware (**2x 1 GB RAM / 1 Core NAT VPS**) over custom SSH ports + Tailscale mesh + mTLS.

- [x] Reference configurations for 1 GB NAT Master and Worker ([examples/nat-1gb/](examples/nat-1gb)).
- [x] Built-in `crypto/x509` mTLS PKI generator (`ca.pem`, `server.pem`, and per-worker `client.pem`).
- [x] `un master init` (custom SSH `user@host:port`, 1 GB swap, optional `--mesh tailscale`, Nomad server-only + ACL bootstrap, auto-saved context, plus optional colocated worker via `--with-worker`, `un master enable-worker`, `un master disable-worker` with automatic >= 1800 MB RAM / CPU spec checks).
- [x] `un worker add` (1 GB swap, Docker Engine, optional `--mesh tailscale`, Nomad client join outbound to Master `:4647`).
- [x] `un context` (`create`, `use`, `current`, `ls`, `unset`, `rm`), `un status`, `un master ls`, `un worker ls`, combined `un machine ls` (Masters + Workers), and `un ls` over automatic SSH tunnel.
- [x] VM alias registry (`un vm register`, `ls`, `rm`, `ssh` in `~/.config/un/vms.yaml`), SSH key & Tailscale key inheritance from active context, `~/.ssh/config` port passthrough, auto-`.pub` injection (`--copy-id`), and fast core Docker Engine install.
- [x] Node & cluster teardown (`un worker drain`, `un worker ready`, `un worker rm`, `un cluster destroy`).
- [x] `un db` standalone dedicated PostgreSQL VPS provisioning & lifecycle (`init-node`, `hosts`, `use`, `rm`, `ls`, `create`, `drop`, `dsn`, `psql`, `backup`, `backups`, `restore`) with Tailscale/direct bind, PgBouncer (`auth_query`), S3/`rclone` backup sync, and optional BWS (`--bws-key`).
- [x] Validate end-to-end provisioning on 2x live 1 GB NAT VPSes.

---

## `v0.1` — Core Read, Auth & Context Filtering *(Foundations)*
Goal: full read-only & debugging suite from any directory.

- [ ] Extended `contexts.yaml` filtering (`--project`, `--prefix`, `--tag`) on `un ls` and `un ps`.
- [ ] `un ps [job] [-a | --project | --tag | --json]`
- [ ] `un inspect <job> [--json]`
- [ ] `un logs <job> [-f | -n | --stderr | --task | --alloc]`
- [ ] `un exec <job> [--task | --alloc] -- <cmd>`
- [ ] `un tunnel [up | status | down]` (persistent `:4646` helper for Nomad Web UI).

---

## `v0.2` — Declarative Deploy (`un.yaml` → Nomad)
Goal: describe and deploy services without hand-authoring Nomad HCL.

- [ ] `un init` (scaffolds `un.yaml` inheriting defaults from the active context).
- [ ] `un.yaml` schema parser/validator and Nomad HCL compiler (`meta.project`, `env`/`region`/`node` constraints, `spread`, `mesh` host network, HTTP health checks, rolling `update` with `auto_revert`).
- [ ] `un deploy [un.yaml | job.hcl]` with `--render-only`, `--dry-run`, and `-y`.
- [ ] `prestart` lifecycle task support (e.g., database migrations before the main app starts).
- [ ] Pluggable runtime secrets: `env_vars`, `env_file` (`.env`), and optional `bws` (Bitwarden Secrets Manager) integration.
- [ ] Job lifecycle commands: `un scale`, `un restart`, `un rollback`, `un stop [--purge]`.
- [ ] Ingress helpers: `un caddy status` and `un caddy snippet`.

---

## `v0.3` — Provisioner Polish & External Hooks *(Onboarding & Setup)*
Goal: generalize provisioning across non-NAT, NAT, and hybrid clusters with optional monitoring/firewall hooks.

- [ ] WireGuard / Headscale `--login-server` support alongside Tailscale.
- [ ] Optional external hook support (`--post-script` or `machine_hook` in context) for custom monitoring/security agents (e.g., Beszel, Dozzle, custom firewall rules).
- [ ] Built-in preflight check diagnostics inside `un master init` and `un worker add`.

---

## `v0.4` — Cluster Health & Ingress Automation
Goal: safe day-to-day auditing and automated ingress routing.

- [x] `un worker drain <node>` and `un worker ready <node>` for safe workload evacuation before server maintenance.
- [x] `un worker rm <node>` (drain + uninstall Nomad + purge node with explicit safeguards for stateful/storage nodes) & `un cluster destroy`.
- [ ] `un doctor` — one-command cluster health audit:
  - mTLS certificate expiration checks (`ca.pem`, server, and client certs).
  - Server quorum and cross-node mesh reachability.
  - Per-node disk/memory/swap headroom and ingress routing health checks.
- [ ] `un caddy sync` — automatically generate and apply ingress routes from `host=...` service tags.

---

## `v0.5` — Backup, Restore & Multi-Platform Release *(Advanced)*
Goal: disaster recovery, state durability, and zero-friction cross-platform distribution.

- [ ] `un backup`:
  - Capture Nomad Raft snapshots (`/v1/operator/snapshot`) containing jobs, ACL policies, tokens, and cluster state.
  - Bundle encrypted PKI certs and `contexts.yaml`.
  - Optional persistent host-volume backups (`tar.zst` archive or `restic` sync to S3-compatible storage).
- [ ] `un restore <bundle>`:
  - Guided Raft snapshot and volume restoration with verification and `--dry-run`.
- [ ] Automated cross-platform releases (`darwin/arm64`, `darwin/amd64`, `linux/arm64`, `linux/amd64`) via GitHub Actions and GoReleaser for both `go install` and prebuilt binaries.
