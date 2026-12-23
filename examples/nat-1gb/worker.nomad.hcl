# Example Nomad Client (Worker) configuration for a 1 GB / 1 Core NAT VPS
# Connects outbound to Master (`100.64.0.10:4647`) over Tailscale mesh.

datacenter = "lab"
region     = "global"
data_dir   = "/opt/nomad/data"
name       = "worker-01"

bind_addr = "100.64.0.11"

advertise {
  http = "100.64.0.11:4646"
  rpc  = "100.64.0.11:4647"
  serf = "100.64.0.11:4648"
}

client {
  enabled           = true
  servers           = ["100.64.0.10:4647"]
  network_interface = "tailscale0"

  host_network "mesh" {
    interface = "tailscale0"
  }

  meta {
    env    = "staging"
    region = "nat-lab"
  }
}

plugin "docker" {
  config {
    allow_privileged = false
  }
}

acl {
  enabled = true
}

tls {
  http = true
  rpc  = true

  ca_file   = "/etc/nomad.d/tls/ca.pem"
  cert_file = "/etc/nomad.d/tls/client.pem"
  key_file  = "/etc/nomad.d/tls/client-key.pem"

  verify_server_hostname = true
  verify_https_client    = true
}
