# `upnomad` (`un`) Documentation

Welcome to the `upnomad` documentation. `upnomad` is a standalone Go CLI that simplifies provisioning and operating **HashiCorp Nomad** clusters and **dedicated PostgreSQL VPS hosts** over SSH, mTLS, and optional Tailscale mesh.

## Guides

- **[Files & State Reference](files-and-state.md)** — Exact layout of `~/.config/un/` (`contexts.yaml`, `vms.yaml`, `db_hosts.yaml`, `clusters/<ctx>/`) and all files created on remote VPSes.
- **[CLI Command Reference](cli-reference.md)** — Complete usage for `un vm`, `un master`, `un worker`, `un machine`, `un cluster`, `un db`, `un context`, `un status`, and `un ls`.

## Mental Model (Command Separation)

| Command Group | Scope | Backing State |
| :--- | :--- | :--- |
| `un vm` | Raw VPS/VM SSH inventory & pre-flight setup (`register`, `ls`, `rm`, `ssh`) | `~/.config/un/vms.yaml` |
| `un context` | Saved Nomad cluster profiles, credentials, and default keys (`create`, `use`, `ls`, `rm`) | `~/.config/un/contexts.yaml` |
| `un master` | Nomad control-plane servers (`init`, `ls`) | Nomad `/v1/agent/members` + `contexts.yaml` |
| `un worker` | Nomad worker nodes (`add`, `ls`, `drain`, `ready`, `rm`) | Nomad `/v1/nodes` + `vms.yaml` |
| `un machine` | Combined cluster view across Masters and Workers (`ls`) | Nomad `/v1/agent/members` + `/v1/nodes` |
| `un cluster` | Cluster-wide lifecycle (`destroy`) | `contexts.yaml` + `vms.yaml` + PKI |
| `un db` | Dedicated PostgreSQL + PgBouncer VPS hosts & databases | `~/.config/un/db_hosts.yaml` |
