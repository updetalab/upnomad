package provisioner

import "fmt"

// BaseSystemScript installs prerequisite packages and creates a swapfile if absent.
func BaseSystemScript(swapMB int) string {
	swapBlock := ""
	if swapMB > 0 {
		swapBlock = fmt.Sprintf(`
if ! grep -q '^/' /proc/swaps 2>/dev/null; then
  sudo fallocate -l %dM /swapfile 2>/dev/null || sudo dd if=/dev/zero of=/swapfile bs=1M count=%d status=none
  sudo chmod 600 /swapfile
  sudo mkswap /swapfile >/dev/null
  sudo swapon /swapfile
  if ! grep -q '/swapfile' /etc/fstab; then
    echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab >/dev/null
  fi
fi
`, swapMB, swapMB)
	}

	return fmt.Sprintf(`set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
sudo -n true
if ! command -v curl >/dev/null 2>&1 || ! command -v unzip >/dev/null 2>&1; then
  sudo apt-get update -qq
  sudo apt-get install -y -qq curl unzip ca-certificates
fi
%s`, swapBlock)
}

// TailscaleSetupScript installs Tailscale if missing, joins the tailnet, and prints the IPv4 mesh IP.
func TailscaleSetupScript(hostname, authKey string) string {
	return fmt.Sprintf(`set -euo pipefail
if ! command -v tailscale >/dev/null 2>&1; then
  curl -fsSL https://tailscale.com/install.sh | sudo sh >/dev/null
fi
sudo systemctl enable --now tailscaled >/dev/null 2>&1 || true
sudo tailscale up --authkey=%q --hostname=%q --accept-routes=false >/dev/null
for i in $(seq 1 15); do
  IP=$(tailscale ip -4 2>/dev/null | head -n1 || true)
  if [ -n "$IP" ]; then
    echo "$IP"
    exit 0
  fi
  sleep 1
done
echo "tailscale IPv4 did not become ready" >&2
exit 1
`, authKey, hostname)
}

// DockerInstallScript installs core Docker Engine packages (skipping heavy plugins unless withCompose is true).
func DockerInstallScript(withCompose bool) string {
	pkgs := "docker-ce docker-ce-cli containerd.io"
	checkCmd := "command -v docker >/dev/null 2>&1"
	if withCompose {
		pkgs += " docker-compose-plugin"
		checkCmd += " && docker compose version >/dev/null 2>&1"
	}
	return fmt.Sprintf(`set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
if ! (%s); then
  if [ -r /etc/os-release ]; then
    . /etc/os-release
  fi
  DISTRO="${ID:-ubuntu}"
  CODENAME="${VERSION_CODENAME:-$(lsb_release -cs)}"
  ARCH=$(dpkg --print-architecture)
  sudo install -m 0755 -d /etc/apt/keyrings
  if [ ! -f /etc/apt/keyrings/docker.asc ]; then
    sudo curl -fsSL "https://download.docker.com/linux/${DISTRO}/gpg" -o /etc/apt/keyrings/docker.asc
    sudo chmod a+r /etc/apt/keyrings/docker.asc
  fi
  if [ ! -f /etc/apt/sources.list.d/docker.list ]; then
    echo "deb [arch=${ARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/${DISTRO} ${CODENAME} stable" | sudo tee /etc/apt/sources.list.d/docker.list >/dev/null
    sudo apt-get update -qq
  fi
  sudo apt-get install -y -qq %s
fi
sudo systemctl enable --now docker >/dev/null 2>&1 || true
`, checkCmd, pkgs)
}

// UninstallNomadScript stops Nomad and removes its systemd unit, binary, config, and data directory.
func UninstallNomadScript() string {
	return `set -euo pipefail
sudo systemctl disable --now nomad >/dev/null 2>&1 || true
sudo rm -f /etc/systemd/system/nomad.service /usr/local/bin/nomad
sudo rm -rf /etc/nomad.d /opt/nomad
sudo systemctl daemon-reload >/dev/null 2>&1 || true
`
}

// TailscaleLogoutScript disconnects the node from Tailscale cleanly if installed.
func TailscaleLogoutScript() string {
	return `set -euo pipefail
if command -v tailscale >/dev/null 2>&1; then
  sudo tailscale logout >/dev/null 2>&1 || true
fi
`
}

// NomadInstallScript installs the specified HashiCorp Nomad binary into /usr/local/bin/nomad.
func NomadInstallScript(version string) string {
	return fmt.Sprintf(`set -euo pipefail
VER=%q
CUR=""
if command -v nomad >/dev/null 2>&1; then
  CUR=$(nomad version | awk 'NR==1 { gsub(/^v/, "", $2); print $2 }')
fi
if [ "$CUR" != "$VER" ]; then
  ARCH=$(dpkg --print-architecture)
  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT
  curl -fsSL "https://releases.hashicorp.com/nomad/${VER}/nomad_${VER}_linux_${ARCH}.zip" -o "$TMP/nomad.zip"
  unzip -qo "$TMP/nomad.zip" -d "$TMP"
  sudo install -m 755 "$TMP/nomad" /usr/local/bin/nomad
fi
sudo install -d -m 755 /opt/nomad/data /etc/nomad.d /etc/nomad.d/tls
`, version)
}

// SystemdAndFirewallScript configures nomad.service and baseline UFW firewall rules.
func SystemdAndFirewallScript(sshPort int, extraFirewallCmd string) string {
	if sshPort <= 0 {
		sshPort = 22
	}
	return fmt.Sprintf(`set -euo pipefail
cat <<'EOF' | sudo tee /etc/systemd/system/nomad.service >/dev/null
[Unit]
Description=Nomad Agent
Documentation=https://developer.hashicorp.com/nomad/docs
Wants=network-online.target
After=network-online.target

[Service]
ExecReload=/bin/kill -HUP $MAINPID
ExecStart=/usr/local/bin/nomad agent -config=/etc/nomad.d/nomad.hcl
KillMode=process
KillSignal=SIGINT
LimitNOFILE=65536
LimitNPROC=infinity
Restart=on-failure
RestartSec=2
TasksMax=infinity

[Install]
WantedBy=multi-user.target
EOF
if command -v ufw >/dev/null 2>&1; then
  sudo ufw allow %d/tcp >/dev/null 2>&1 || true
  %s
fi
sudo systemctl daemon-reload
sudo systemctl enable --now nomad
sudo systemctl restart nomad
sleep 2
if ! sudo systemctl is-active --quiet nomad; then
  sudo journalctl -u nomad -n 25 --no-pager >&2 || true
  exit 1
fi
`, sshPort, extraFirewallCmd)
}
