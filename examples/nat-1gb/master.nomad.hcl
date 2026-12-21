# Example Nomad Server (Master) configuration for a 1 GB / 1 Core NAT VPS
# Joined with Tailscale mesh (`100.64.0.10` placeholder).

datacenter = "lab"
region     = "global"
data_dir   = "/opt/nomad/data"
name       = "master-01"

bind_addr = "0.0.0.0"

advertise {
  http = "100.64.0.10:4646"
  rpc  = "100.64.0.10:4647"
  serf = "100.64.0.10:4648"
}

server {
  enabled          = true
  bootstrap_expect = 1
}

# Server-only on 1 GB RAM keeps overhead ~80-150 MB.
client {
  enabled = false
}

acl {
  enabled = true
}

tls {
  http = true
  rpc  = true

  ca_file   = "/etc/nomad.d/tls/ca.pem"
  cert_file = "/etc/nomad.d/tls/server.pem"
  key_file  = "/etc/nomad.d/tls/server-key.pem"

  verify_server_hostname = true
  verify_https_client    = false
}
