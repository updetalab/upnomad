package nomad

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/nomad/api"
)

const (
	caddyManagedBegin = "# BEGIN UPNOMAD MANAGED ROUTES - DO NOT EDIT"
	caddyManagedEnd   = "# END UPNOMAD MANAGED ROUTES"
)

// CertCheck reports expiration and CA signature health for one mTLS certificate file.
type CertCheck struct {
	Name          string    `json:"name"`
	Path          string    `json:"path"`
	Subject       string    `json:"subject"`
	NotAfter      time.Time `json:"not_after"`
	DaysRemaining int       `json:"days_remaining"`
	Status        string    `json:"status"` // "pass" | "warn" | "fail"
	Detail        string    `json:"detail"`
}

// QuorumCheck reports Nomad control-plane leadership, member health, and Raft voters.
type QuorumCheck struct {
	Leader       string `json:"leader"`
	MembersAlive int    `json:"members_alive"`
	MembersTotal int    `json:"members_total"`
	RaftVoters   int    `json:"raft_voters"`
	Status       string `json:"status"` // "pass" | "warn" | "fail"
	Detail       string `json:"detail"`
}

// NodeHealthCheck reports worker status, memory pressure, and disk usage headroom.
type NodeHealthCheck struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Address       string  `json:"address"`
	NodeStatus    string  `json:"node_status"`
	MemUsedPct    float64 `json:"mem_used_pct"`
	DiskUsedPct   float64 `json:"disk_used_pct"`
	UptimeSeconds uint64  `json:"uptime_seconds"`
	Status        string  `json:"status"` // "pass" | "warn" | "fail"
	Detail        string  `json:"detail"`
}

// DoctorReport aggregates all `un doctor` cluster health checks.
type DoctorReport struct {
	Context string            `json:"context"`
	Healthy bool              `json:"healthy"`
	Certs   []CertCheck       `json:"certs,omitempty"`
	Quorum  *QuorumCheck      `json:"quorum,omitempty"`
	Nodes   []NodeHealthCheck `json:"nodes,omitempty"`
	Ingress []IngressRoute    `json:"ingress,omitempty"`
	Errors  []string          `json:"errors,omitempty"`
}

// InspectClusterCerts scans cluster PKI PEM certificates and flags expired/expiring certs.
func InspectClusterCerts(pkiDir string, warnDays int) []CertCheck {
	if strings.TrimSpace(pkiDir) == "" {
		return nil
	}
	if warnDays <= 0 {
		warnDays = 30
	}

	var certFiles []string
	for _, rel := range []string{"ca.pem", "server.pem"} {
		p := filepath.Join(pkiDir, rel)
		if _, err := os.Stat(p); err == nil {
			certFiles = append(certFiles, p)
		}
	}
	if workerMatches, err := filepath.Glob(filepath.Join(pkiDir, "workers", "*", "client.pem")); err == nil {
		sort.Strings(workerMatches)
		certFiles = append(certFiles, workerMatches...)
	}

	var caCert *x509.Certificate
	if rawCA, err := os.ReadFile(filepath.Join(pkiDir, "ca.pem")); err == nil {
		if blk, _ := pem.Decode(rawCA); blk != nil {
			caCert, _ = x509.ParseCertificate(blk.Bytes)
		}
	}

	now := time.Now()
	var checks []CertCheck
	for _, path := range certFiles {
		rel, _ := filepath.Rel(pkiDir, path)
		raw, err := os.ReadFile(path)
		if err != nil {
			checks = append(checks, CertCheck{
				Name:   rel,
				Path:   path,
				Status: "fail",
				Detail: fmt.Sprintf("read cert: %v", err),
			})
			continue
		}
		blk, _ := pem.Decode(raw)
		if blk == nil {
			checks = append(checks, CertCheck{
				Name:   rel,
				Path:   path,
				Status: "fail",
				Detail: "invalid PEM certificate",
			})
			continue
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			checks = append(checks, CertCheck{
				Name:   rel,
				Path:   path,
				Status: "fail",
				Detail: fmt.Sprintf("parse x509: %v", err),
			})
			continue
		}
		days := int(cert.NotAfter.Sub(now).Hours() / 24)
		status := "pass"
		detail := fmt.Sprintf("valid (%d days left)", days)
		if now.After(cert.NotAfter) {
			status = "fail"
			detail = fmt.Sprintf("EXPIRED on %s", cert.NotAfter.Format("2006-01-02"))
		} else if now.Before(cert.NotBefore) {
			status = "fail"
			detail = fmt.Sprintf("not valid until %s", cert.NotBefore.Format("2006-01-02"))
		} else if days <= warnDays {
			status = "warn"
			detail = fmt.Sprintf("expires soon (%d days left, threshold=%d)", days, warnDays)
		}
		if status == "pass" && caCert != nil && !cert.IsCA {
			if sigErr := cert.CheckSignatureFrom(caCert); sigErr != nil {
				status = "fail"
				detail = fmt.Sprintf("CA signature mismatch: %v", sigErr)
			}
		}
		checks = append(checks, CertCheck{
			Name:          rel,
			Path:          path,
			Subject:       cert.Subject.CommonName,
			NotAfter:      cert.NotAfter,
			DaysRemaining: days,
			Status:        status,
			Detail:        detail,
		})
	}
	return checks
}

// RunDoctorChecks audits Nomad quorum, node headroom, ingress routes, and local mTLS certs.
func RunDoctorChecks(client *api.Client, ctxName, pkiDir string, warnDays int) (*DoctorReport, error) {
	report := &DoctorReport{
		Context: ctxName,
		Certs:   InspectClusterCerts(pkiDir, warnDays),
	}

	for _, c := range report.Certs {
		if c.Status == "fail" {
			report.Errors = append(report.Errors, fmt.Sprintf("cert %s: %s", c.Name, c.Detail))
		}
	}

	leader, lErr := client.Status().Leader()
	members, mErr := client.Agent().Members()
	raftCfg, rErr := client.Operator().RaftGetConfiguration(nil)

	qc := &QuorumCheck{Leader: leader, Status: "pass"}
	if lErr != nil || strings.TrimSpace(leader) == "" {
		qc.Status = "fail"
		qc.Detail = "no elected Nomad leader"
		if lErr != nil {
			qc.Detail = fmt.Sprintf("leader query failed: %v", lErr)
		}
		report.Errors = append(report.Errors, "quorum: "+qc.Detail)
	}
	if mErr == nil && members != nil {
		qc.MembersTotal = len(members.Members)
		for _, m := range members.Members {
			if m.Status == "alive" {
				qc.MembersAlive++
			}
		}
		if qc.MembersAlive < qc.MembersTotal && qc.Status == "pass" {
			qc.Status = "warn"
			qc.Detail = fmt.Sprintf("%d/%d server members alive", qc.MembersAlive, qc.MembersTotal)
		}
	}
	if rErr == nil && raftCfg != nil {
		for _, s := range raftCfg.Servers {
			if s != nil && s.Voter {
				qc.RaftVoters++
			}
		}
	}
	votersDesc := fmt.Sprintf("voters=%d", qc.RaftVoters)
	if rErr != nil {
		votersDesc = "voters=n/a"
	}
	if qc.Detail == "" {
		qc.Detail = fmt.Sprintf("leader=%s, members=%d/%d alive, %s", valueOrDefault(qc.Leader, "-"), qc.MembersAlive, qc.MembersTotal, votersDesc)
	}
	report.Quorum = qc

	nodes, _, nErr := client.Nodes().List(nil)
	if nErr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("list nodes: %v", nErr))
	} else {
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
		for _, n := range nodes {
			if n == nil {
				continue
			}
			nc := NodeHealthCheck{
				ID:         shortAllocID(n.ID),
				Name:       n.Name,
				Address:    n.Address,
				NodeStatus: n.Status,
				Status:     "pass",
			}
			if n.Status != "ready" {
				nc.Status = "fail"
				nc.Detail = fmt.Sprintf("node status=%s", n.Status)
				report.Errors = append(report.Errors, fmt.Sprintf("node %s: %s", n.Name, nc.Detail))
			} else if stats, sErr := client.Nodes().Stats(n.ID, nil); sErr == nil && stats != nil {
				nc.UptimeSeconds = stats.Uptime
				if stats.Memory != nil && stats.Memory.Total > 0 {
					nc.MemUsedPct = float64(stats.Memory.Used) * 100 / float64(stats.Memory.Total)
				}
				diskMount := ""
				if stats.AllocDirStats != nil && stats.AllocDirStats.Size > 0 {
					nc.DiskUsedPct = stats.AllocDirStats.UsedPercent
					diskMount = stats.AllocDirStats.Mountpoint
				}
				for _, d := range stats.DiskStats {
					if d == nil || isVirtualDiskMount(d.Device, d.Mountpoint) {
						continue
					}
					if d.UsedPercent > nc.DiskUsedPct {
						nc.DiskUsedPct = d.UsedPercent
						diskMount = d.Mountpoint
					}
				}
				diskInfo := fmt.Sprintf("disk=%.1f%%", nc.DiskUsedPct)
				if diskMount != "" {
					diskInfo = fmt.Sprintf("disk=%.1f%% (%s)", nc.DiskUsedPct, diskMount)
				}
				switch {
				case nc.MemUsedPct >= 95 || nc.DiskUsedPct >= 90:
					nc.Status = "fail"
					nc.Detail = fmt.Sprintf("critical resource pressure (mem=%.1f%%, %s)", nc.MemUsedPct, diskInfo)
					report.Errors = append(report.Errors, fmt.Sprintf("node %s: %s", n.Name, nc.Detail))
				case nc.MemUsedPct >= 85 || nc.DiskUsedPct >= 80:
					nc.Status = "warn"
					nc.Detail = fmt.Sprintf("elevated resource usage (mem=%.1f%%, %s)", nc.MemUsedPct, diskInfo)
				default:
					nc.Detail = fmt.Sprintf("ready (mem=%.1f%%, %s)", nc.MemUsedPct, diskInfo)
				}
			} else {
				nc.Detail = "ready (host stats unavailable)"
			}
			report.Nodes = append(report.Nodes, nc)
		}
	}

	routes, _ := DiscoverIngressRoutes(client, "")
	report.Ingress = routes
	for _, r := range routes {
		if r.Status != "running" || r.Upstream == "" {
			report.Errors = append(report.Errors, fmt.Sprintf("ingress %s (%s): status=%s upstream=%q", r.Domain, r.JobID, r.Status, r.Upstream))
		}
	}

	report.Healthy = len(report.Errors) == 0
	return report, nil
}

// MergeCaddyfileBlock inserts or replaces the upnomad-managed route block inside an existing Caddyfile.
func MergeCaddyfileBlock(existing, snippet string) string {
	block := fmt.Sprintf("%s\n%s\n%s\n", caddyManagedBegin, strings.TrimSpace(snippet), caddyManagedEnd)

	startIdx := strings.Index(existing, caddyManagedBegin)
	endIdx := strings.Index(existing, caddyManagedEnd)
	if startIdx >= 0 && endIdx > startIdx {
		afterEnd := endIdx + len(caddyManagedEnd)
		for afterEnd < len(existing) && existing[afterEnd] == '\n' {
			afterEnd++
		}
		prefix := strings.TrimRight(existing[:startIdx], "\n")
		suffix := strings.TrimLeft(existing[afterEnd:], "\n")
		var b strings.Builder
		if prefix != "" {
			b.WriteString(prefix)
			b.WriteString("\n\n")
		}
		b.WriteString(block)
		if suffix != "" {
			b.WriteString("\n")
			b.WriteString(suffix)
			if !strings.HasSuffix(suffix, "\n") {
				b.WriteString("\n")
			}
		}
		return b.String()
	}

	trimmed := strings.TrimRight(existing, "\n")
	if trimmed == "" {
		return block
	}
	return trimmed + "\n\n" + block
}

func isVirtualDiskMount(device, mountpoint string) bool {
	if strings.HasPrefix(device, "/dev/loop") {
		return true
	}
	for _, pfx := range []string{"/snap", "/dev", "/sys", "/proc", "/run", "/boot/efi"} {
		if mountpoint == pfx || strings.HasPrefix(mountpoint, pfx+"/") {
			return true
		}
	}
	return false
}
