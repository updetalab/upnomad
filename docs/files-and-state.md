# Files & State Reference

`upnomad` stores all local state under **`~/.config/un/`** (overrideable via the `UN_CONFIG_DIR` environment variable). Sensitive files are written with `0600` file permissions and `0700` directory permissions.

---

## 1. Local Files (`~/.config/un/`)

```text
~/.config/un/
├── contexts.yaml                  # Cluster profiles, Nomad endpoints, SSH & Tailscale defaults
├── vms.yaml                       # Registered VPS/VM aliases, SSH targets, roles, and mesh IPs
├── db_hosts.yaml                  # Dedicated PostgreSQL + PgBouncer host endpoints
└── clusters/
    └── <context-name>/
        ├── token                  # Nomad ACL operator/management token (0600)
        └── pki/
            ├── ca.pem             # Cluster mTLS Certificate Authority (public cert)
            ├── ca-key.pem         # CA private key (0600, used to sign worker certs)
            ├── server.pem         # Nomad Master TLS certificate
            ├── server-key.pem     # Nomad Master TLS private key (0600)
            └── workers/
                └── <node-name>/
                    ├── client.pem      # Worker mTLS client certificate
                    └── client-key.pem  # Worker mTLS client private key (0600)
```

### `contexts.yaml`
Created/updated by `un context create` and `un master init`.

- `current`: active context name (empty when `all` is active).
- `contexts.<name>`:
  - `description`, `datacenter`
  - `project`, `prefix`, `env`, `region`, `tags` (workload filters/defaults)
  - `address` (direct Nomad HTTPS URL) **or** `ssh` (`user`, `host`, `port`, `key_path`) + `remote_port` for automatic SSH tunneling
  - `ca_cert`, `token` / `token_file` / `token_env`
  - `cluster_dir` (path to `~/.config/un/clusters/<name>`)
  - `mesh_ip` (Master Tailscale IPv4 when `--mesh tailscale` is used)
  - `db_host` (default host alias for `un db`)
  - `tailscale_key` (optional reusable `tskey-auth-...` saved `0600` so `un worker add` and `un db init-node` do not require re-entering `TS_AUTHKEY`)

### `vms.yaml`
Created/updated by `un vm register` and automatically updated by `un master init`, `un worker add`, and `un db init-node`.

- `vms.<alias>`:
  - `ssh` (`user`, `host`, `port`, `key_path`)
  - `role`: `stock` | `master` | `worker` | `db`
  - `context`: associated Nomad cluster context (if any)
  - `env`, `region`, `mesh_ip`

### `db_hosts.yaml`
Created/updated by `un db init-node` and `un db use`.

- `default`: default PostgreSQL host alias.
- `hosts.<name>`:
  - `ssh` (`user`, `host`, `port`, `key_path`)
  - `mesh` (`tailscale` | `none`), `mesh_ip`
  - `pg_port` (default `5432`), `pgbouncer_port` (default `6432`)
  - `env`, `base_dir` (default `/opt/upnomad/postgres`), `data_dir` (default `/opt/upnomad/volumes/postgres`)

---

## 2. Remote VPS Files (Nomad Nodes)

Provisioned by `un master init` and `un worker add` (and removed by `un machine rm` / `un cluster destroy`):

| Remote Path | Purpose |
| :--- | :--- |
| `/usr/local/bin/nomad` | HashiCorp Nomad binary |
| `/etc/systemd/system/nomad.service` | Systemd unit running `nomad agent -config=/etc/nomad.d/nomad.hcl` |
| `/etc/nomad.d/nomad.hcl` | Server or Client agent configuration |
| `/etc/nomad.d/tls/{ca.pem,server*.pem,client*.pem}` | mTLS certificates (`*-key.pem` mode `0600`) |
| `/opt/nomad/data` | Nomad Raft / client state directory |
| `/swapfile` | Optional 1 GB swapfile (registered in `/etc/fstab`) |

---

## 3. Remote VPS Files (Dedicated PostgreSQL Hosts)

Provisioned by `un db init-node`:

| Remote Path | Purpose |
| :--- | :--- |
| `/opt/upnomad/postgres/docker-compose.yml` | Postgres + PgBouncer Compose stack bound to `127.0.0.1` + Tailscale IP |
| `/opt/upnomad/postgres/.env` | `POSTGRES_USER`, `POSTGRES_PASSWORD`, `PGBOUNCER_AUTH_PASSWORD` (`0600`, preserved across re-runs) |
| `/opt/upnomad/postgres/.backup.env` | Optional S3/Garage/R2 endpoint & credentials for `rclone` (`0600`) |
| `/opt/upnomad/postgres/init/01-pgbouncer-auth.sql` | Idempotent `pgbouncer.get_auth()` SQL function so newly created roles work immediately via PgBouncer |
| `/opt/upnomad/postgres/bin/{backup.sh,restore.sh}` | `pg_dump -Fc` + `rclone` S3 sync & restore scripts |
| `/opt/upnomad/postgres/backups/` | Local compressed `.dump` backups + `globals.sql` (`0700`) |
| `/opt/upnomad/volumes/postgres` | Persistent PostgreSQL data directory (`0700`) |
| `/etc/cron.d/upnomad-postgres-backup` | Daily automated backup cron job (default `0 2 * * *`) |
