<p align="center">
  <img src="assets/logo.svg" alt="upnomad logo" width="72" height="72" />
</p>

# `upnomad` (`un`) — Uncloud-Style CLI & Provisioner for HashiCorp Nomad

`upnomad` (`github.com/updetalab/upnomad`, command CLI: `un`) adalah CLI tunggal berbasis Go untuk mengelola cluster **HashiCorp Nomad** dengan pengalaman pengguna (*developer experience*) ala Uncloud (`uc`): **tanpa boilerplate HCL berulang**, **auto SSH mTLS tunnel**, **context/project isolation**, **provisioner VPS bawaan**, hingga **backup & restore**.

> **Status Proyek:** Dalam tahap perencanaan & migrasi bertahap dari prototype CLI Python di repo internal Updeta ke binary Go generik yang bisa dipasang lewat `go install`.

---

## Mengapa `un`?

Nomad sangat tangguh untuk orkestrasi container lintas VPS, tetapi penggunaan sehari-hari sering terasa verbose (harus mengelola SSH tunnel manual, env `NOMAD_ADDR`/`NOMAD_TOKEN`/`NOMAD_CACERT`, alloc ID panjang saat cek log, serta file `.hcl` panjang).

`un` merangkum alur kerja itu menjadi perintah singkat:

```text
Laptop / CI (`un`)
   ├── baca ~/.config/un/contexts.yaml (context aktif: devops, xertif, halal, dll.)
   ├── buka SSH tunnel otomatis (bila API Nomad tidak diekspos publik)
   └── eksekusi via Nomad HTTP API + mTLS / CLI
         ├── VPS 1 (Nomad Server + Client)
         ├── VPS 2 (Nomad Client + Ingress Caddy)
         └── VPS N (Multi-region via Tailscale / WireGuard mesh)
```

---

## Getting Started (Target UX `v0.3+`)

### 1. Instalasi

```bash
go install github.com/updetalab/upnomad/cmd/un@latest
```

> Binary yang terpasang otomatis bernama `un` di `$(go env GOPATH)/bin/un`.

### 2a. Menghubungkan ke Cluster Nomad yang Sudah Ada

```bash
# Mode via SSH tunnel (API Nomad tetap tertutup di 127.0.0.1:4646)
un context create mycluster \
  --ssh ubuntu@203.0.113.10 \
  --ca-cert ~/.nomad/ca.pem \
  --token-file ~/.nomad/operator.token \
  --datacenter dc1 \
  --use

# Atau mode direct HTTPS (jika Nomad API sudah bisa diakses lewat VPN/Tailscale)
un context create staging \
  --address https://nomad.internal:4646 \
  --ca-cert ~/.nomad/ca.pem \
  --token-env NOMAD_TOKEN \
  --use
```

### 2b. Setup Cluster Baru dari Nol (Built-in SSH Provisioner)

```bash
# 1. Siapkan VPS pertama (fresh Ubuntu) sebagai Nomad Server + Docker + PKI mTLS
un cluster init root@203.0.113.10 --key ~/.ssh/id_ed25519 --mesh tailscale

# 2. Tambahkan VPS kedua sebagai worker node (Nomad Client)
un machine add ubuntu@203.0.113.11 --name vps-id1 --env prod --region jakarta --key ~/.ssh/id_ed25519
```

### 3. Deploy Aplikasi Pertama

```bash
cd my-app
un init --name web-api --port 3000        # membuat template ringkas un.yaml
un deploy --dry-run                       # cek nomad plan tanpa mengubah cluster
un deploy -y                              # render HCL & deploy dengan rolling update
```

### 4. Operasi Harian

```bash
un ls                                     # daftar job + replicas + node + endpoint domain
un ps                                     # daftar container/allocation aktif
un logs web-api -f                        # stream log tanpa cari alloc ID manual
un exec web-api -- /bin/sh                # masuk ke container berjalan
un scale web-api 2 -y                     # ubah jumlah replica
un rollback web-api -y                    # kembali ke versi sebelumnya
```

### 5. Membagi Workspace dengan `context`

```bash
un context create devops --project devops --prefix ops- --env shared
un context create app-a  --project app-a  --env prod
un context use app-a
un context                                # cek context yang sedang aktif sekarang
un ls                                     # hanya tampil job milik app-a
un -c devops ls                           # intip context devops tanpa pindah context aktif
```

---

## Future Release Plan (Step-by-Step: Dasar → Advance)

Pengembangan dilakukan bertahap dan diuji di folder lab terpisah sebelum dipakai untuk menggantikan tooling produksi.

### Milestone `v0.1` — Core Read, Auth & Context Management *(Dasar)*
Fokus: binary Go berjalan stabil dari folder mana saja, aman membaca cluster existing.
- [ ] Struktur modul Go (`github.com/updetalab/upnomad`, `cobra`, `hashicorp/nomad/api`, `gopkg.in/yaml.v3`).
- [ ] Manajemen context di `~/.config/un/contexts.yaml`:
  - `un context create / use / unset / ls / rm`
  - `un context` / `un context current [--short | --json]`
  - Dukungan global `-c / --context` dan env `UN_CONTEXT`.
- [ ] Koneksi fleksibel per-context:
  - Direct HTTPS endpoint (`--address`) **atau** Auto SSH tunnel sementara (tanpa port conflict & auto-cleanup).
  - Dukungan `ca_cert`, `token`, `token_file`, `token_env`.
- [ ] Operasi read & debug cluster:
  - `un ls [--project | --tag | --json]`
  - `un ps [job] [-a | --project | --tag | --json]`
  - `un inspect <job> [--json]`
  - `un logs <job> [-f | -n | --stderr | --task | --alloc]`
  - `un exec <job> [--task | --alloc] -- <cmd>`
  - `un machine ls` (baca live nodes via Nomad API) & `un tunnel [up|status|down]`.

### Milestone `v0.2` — Declarative Deploy (`un.yaml` → Nomad)
Fokus: menulis dan mendeploy aplikasi tanpa menyentuh HCL secara manual.
- [ ] `un init` (membuat `un.yaml` otomatis mewarisi default context aktif).
- [ ] Parser & validator `un.yaml` + compiler HCL standar Nomad (`meta.project`, constraint `env`/`region`/`node`, `spread`, `mesh` network, HTTP health check, rolling `update` dengan `auto_revert`).
- [ ] `un deploy [un.yaml | job.hcl]` dengan `--render-only`, `--dry-run`, `-y`.
- [ ] Dukungan lifecycle `prestart` task (migrasi DB sebelum container utama naik).
- [ ] Integrasi secret opsional: `env_vars`, `env_file` (`.env`), plus plugin opsional `bws` (Bitwarden Secrets Manager).
- [ ] Lifecycle job: `un scale`, `un restart`, `un rollback`, `un stop [--purge]`.
- [ ] Ingress helper: `un caddy status` & `un caddy snippet`.

### Milestone `v0.3` — Built-in SSH Provisioner *(Onboarding & Setup)*
Fokus: menambah server/VPS baru cukup dengan 1 perintah `un`, tanpa wajib menginstal Ansible/Python.
- [ ] SSH provisioner idempoten bawaan Go (`golang.org/x/crypto/ssh`):
  - Preflight check OS (Ubuntu/Debian), RAM, disk, akses `sudo`.
  - Instalasi Docker Engine & firewall dasar (UFW).
  - Integrasi mesh jaringan opsional (`--mesh tailscale` / `--mesh wireguard` / none).
- [ ] Generator PKI mTLS Nomad bawaan Go (`crypto/x509`, tanpa dependency `openssl` CLI eksternal).
- [ ] `un cluster init <ssh-target>` → bootstrap Nomad Server pertama + ACL bootstrap token + CA PKI + simpan context awal otomatis.
- [ ] `un machine add <ssh-target> [--env ...] [--region ...]` → install Nomad Client + push client cert + join ke server cluster.
- [ ] Dukungan hook eksternal opsional (`--post-script` atau `machine_hook` di context) untuk tim yang tetap ingin memasang agent tambahan (mis. monitoring Beszel/Dozzle atau custom firewall).

### Milestone `v0.4` — Maintenance & Cluster Health
Fokus: operasional harian yang aman saat server perlu reboot, scaling, atau audit berkala.
- [ ] `un machine drain <node>` & `un machine ready <node>` (evakuasi container aman sebelum maintenance VPS).
- [ ] `un machine rm <node>` (drain + deregister node dengan pengaman khusus untuk node stateful/storage).
- [ ] `un doctor` — pemeriksaan menyeluruh satu perintah:
  - Sisa masa berlaku sertifikat mTLS CA/server/client (`ca.pem`, `server.pem`, `client.pem`).
  - Kesehatan quorum server & konektivitas Tailscale mesh antar-node.
  - Penggunaan disk/memori/swap di setiap VPS + status health check `caddy-ingress`.
- [ ] `un caddy sync` — generate & apply konfigurasi routing ingress otomatis dari service tag `host=...`.

### Milestone `v0.5` — Backup, Restore & Production Polish *(Advance)*
Fokus: disaster recovery, ketahanan data, dan distribusi paket lintas platform.
- [ ] `un backup`:
  - Ambil Nomad Raft snapshot (`/v1/operator/snapshot`) yang berisi seluruh job, ACL policy, token, dan node state.
  - Kemas snapshot + arsip terenkripsi PKI certs & `contexts.yaml`.
  - Opsi backup persistent host volumes (tar.zst lokal atau integrasi `restic` ke S3/Garage).
- [ ] `un restore <bundle>`:
  - Pemulihan Nomad Raft snapshot & restore volume secara terpandu (dengan konfirmasi & `--dry-run`).
- [ ] Otomatisasi rilis binary multi-OS/arch (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`) via GitHub Actions + GoReleaser, sehingga user bisa instal lewat `go install` maupun download binary langsung.

---

## Struktur Modul Go (Rencana)

```text
github.com/updetalab/upnomad/
├── cmd/un/
│   └── main.go       # entrypoint (menghasilkan binary `un`)
├── internal/
│   ├── cli/          # Perintah cobra & formatting tabel/JSON
│   ├── config/       # ~/.config/un/contexts.yaml & parser un.yaml
│   ├── nomad/        # Nomad API client, HCL compiler, logs/exec/scale/revert
│   ├── provisioner/  # Built-in SSH runner, Docker/Nomad installer, crypto/x509 PKI
│   ├── backup/       # Raft snapshot, bundle PKI & volume backup/restore
│   └── tunnel/       # Auto SSH port-forwarder & health detector
├── docs/
├── go.mod
└── README.md
```

---

## Lisensi

Akan ditentukan sebelum rilis publik pertama (`MIT` / `Apache-2.0`).
