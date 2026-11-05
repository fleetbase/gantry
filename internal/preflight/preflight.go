// Package preflight checks a server before anything is changed on it, with the codes and fixes
// shown on P01. It only reads: running it twice, or never installing, leaves no trace.
package preflight

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/sys"
)

// Status of a check.
type Status string

const (
	Pass  Status = "pass"
	Warn  Status = "warn"
	Block Status = "block"
)

// Check is one row on P01.
type Check struct {
	ID      string       `json:"id"`
	Status  Status       `json:"status"`
	Message string       `json:"message"`
	Code    failure.Code `json:"code,omitempty"`
	Fix     string       `json:"fix,omitempty"`
}

// Report is the whole list.
type Report struct {
	Checks []Check `json:"checks"`
}

// Blocked says whether anything stops the install.
func (r Report) Blocked() bool {
	for _, c := range r.Checks {
		if c.Status == Block {
			return true
		}
	}
	return false
}

// Minimums. Measured on amd64 in CI, the containers use about 1.2 GB once set up, and more during
// migrations. The application's memory also grows under load. A plan sold as 4 GB reports a little
// less, hence 3.5.
const (
	minCores    = 2
	goodCores   = 4
	minMemoryGB = 3.5
	goodMemory  = 7.5
	minDiskGB   = 20
	goodDiskGB  = 40
	minDocker   = 24
)

// Facts is what the checks look at, so tests can describe any server.
type Facts struct {
	OSID, OSVersion string
	Arch            string
	Cores           int
	MemoryGB        float64
	DiskGB          float64
	DockerVersion   string // empty when it isn't installed
	ComposeVersion  string
	PortFree        map[int]bool
	ServerIPs       []string
	Resolved        map[string][]string // address to the IPs it resolves to
	Outbound        map[string]error    // host to the result of reaching it
}

// Options says what to check for.
type Options struct {
	Domains []string // empty before F01 is answered
	Ports   []int
}

// Evaluate turns facts into P01's rows.
func Evaluate(f Facts, o Options) Report {
	var r Report
	add := func(c Check) { r.Checks = append(r.Checks, c) }

	supported := (f.OSID == "ubuntu" && (f.OSVersion == "22.04" || f.OSVersion == "24.04")) || (f.OSID == "debian" && strings.HasPrefix(f.OSVersion, "12"))
	if supported {
		add(Check{ID: "os", Status: Pass, Message: fmt.Sprintf("%s %s", f.OSID, f.OSVersion)})
	} else {
		add(Check{ID: "os", Status: Block, Code: failure.OSUnsupported, Message: fmt.Sprintf("%s %s isn't supported", f.OSID, f.OSVersion), Fix: "Use Ubuntu 22.04 or 24.04, or Debian 12."})
	}
	if f.Arch == "amd64" {
		add(Check{ID: "arch", Status: Pass, Message: "amd64"})
	} else {
		add(Check{ID: "arch", Status: Block, Code: failure.ArchUnsupported, Message: f.Arch + " isn't supported yet", Fix: "Use an amd64 server. arm64 is planned."})
	}

	switch {
	case f.Cores < minCores:
		add(Check{ID: "cpu", Status: Block, Code: failure.NotEnoughCPU, Message: fmt.Sprintf("%d CPU core", f.Cores), Fix: fmt.Sprintf("Use a server with at least %d cores.", minCores)})
	case f.Cores < goodCores:
		add(Check{ID: "cpu", Status: Warn, Code: failure.NotEnoughCPU, Message: fmt.Sprintf("%d CPU cores: fine to start, tight for a busy fleet", f.Cores), Fix: fmt.Sprintf("%d cores suit a busy fleet.", goodCores)})
	default:
		add(Check{ID: "cpu", Status: Pass, Message: fmt.Sprintf("%d CPU cores", f.Cores)})
	}

	switch {
	case f.MemoryGB < minMemoryGB:
		add(Check{ID: "memory", Status: Block, Code: failure.NotEnoughMemory, Message: fmt.Sprintf("%.1f GB of memory", f.MemoryGB), Fix: "Use a server with at least 4 GB of memory."})
	case f.MemoryGB < goodMemory:
		add(Check{ID: "memory", Status: Warn, Code: failure.NotEnoughMemory, Message: fmt.Sprintf("%.1f GB of memory: fine to start, tight for a busy fleet", f.MemoryGB), Fix: "8 GB suits a busy fleet."})
	default:
		add(Check{ID: "memory", Status: Pass, Message: fmt.Sprintf("%.1f GB of memory", f.MemoryGB)})
	}

	switch {
	case f.DiskGB < minDiskGB:
		add(Check{ID: "disk", Status: Block, Code: failure.NotEnoughDisk, Message: fmt.Sprintf("%.0f GB of disk free", f.DiskGB), Fix: fmt.Sprintf("Free up space or use a bigger disk: at least %d GB.", minDiskGB)})
	case f.DiskGB < goodDiskGB:
		add(Check{ID: "disk", Status: Warn, Code: failure.NotEnoughDisk, Message: fmt.Sprintf("%.0f GB of disk free: backups and uploads will fill this quickly", f.DiskGB), Fix: fmt.Sprintf("%d GB or more leaves room for backups.", goodDiskGB)})
	default:
		add(Check{ID: "disk", Status: Pass, Message: fmt.Sprintf("%.0f GB of disk free", f.DiskGB)})
	}

	switch {
	case f.DockerVersion == "":
		add(Check{ID: "docker", Status: Pass, Message: "Docker isn't installed. We'll install it from Docker's official repository."})
	case dockerMajor(f.DockerVersion) < minDocker:
		add(Check{ID: "docker", Status: Block, Code: failure.DockerUnavailable, Message: "Docker " + f.DockerVersion + " is too old", Fix: fmt.Sprintf("Upgrade to Docker %d or later, or remove it so we can install it.", minDocker)})
	case f.ComposeVersion == "":
		add(Check{ID: "docker", Status: Block, Code: failure.DockerUnavailable, Message: "Docker is installed without the compose plugin", Fix: "Install docker-compose-plugin."})
	default:
		add(Check{ID: "docker", Status: Pass, Message: "Docker " + f.DockerVersion})
	}

	for _, p := range o.Ports {
		if f.PortFree[p] {
			add(Check{ID: fmt.Sprintf("port-%d", p), Status: Pass, Message: fmt.Sprintf("Port %d is free", p)})
		} else {
			add(Check{ID: fmt.Sprintf("port-%d", p), Status: Block, Code: failure.PortInUse, Message: fmt.Sprintf("Something is already using port %d", p), Fix: fmt.Sprintf("Stop whatever is using port %d. To see what it is, run: sudo ss -ltnp 'sport = :%d'", p, p)})
		}
	}

	for _, d := range o.Domains {
		ips := f.Resolved[d]
		switch {
		case len(ips) == 0:
			add(Check{ID: "dns-" + d, Status: Warn, Code: failure.DNSNotPointing, Message: d + " doesn't resolve yet", Fix: "Add an A record pointing at this server. Changes can take a few minutes."})
		case !overlap(ips, f.ServerIPs) && len(f.ServerIPs) > 0:
			add(Check{ID: "dns-" + d, Status: Warn, Code: failure.DNSNotPointing, Message: fmt.Sprintf("%s points to %s, not this server", d, strings.Join(ips, ", ")), Fix: "Point the A record at " + strings.Join(f.ServerIPs, " or ") + "."})
		default:
			add(Check{ID: "dns-" + d, Status: Pass, Message: d + " points to this server"})
		}
	}

	for _, host := range sortedKeys(f.Outbound) {
		if err := f.Outbound[host]; err != nil {
			add(Check{ID: "outbound-" + host, Status: Block, Code: failure.OutboundBlocked, Message: "Can't reach " + host, Fix: "Allow outbound HTTPS to " + host + " in your firewall or proxy."})
		} else {
			add(Check{ID: "outbound-" + host, Status: Pass, Message: "Can reach " + host})
		}
	}
	return r
}

func sortedKeys(m map[string]error) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func overlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func dockerMajor(v string) int {
	major, _, _ := strings.Cut(strings.TrimPrefix(v, "v"), ".")
	n, _ := strconv.Atoi(major)
	return n
}

// Hosts every install must reach.
var outboundHosts = []string{"registry-1.docker.io", "github.com"}

// Gather reads the real machine.
func Gather(ctx context.Context, run sys.Runner, home string, o Options) Facts {
	f := Facts{Arch: runtime.GOARCH, Cores: runtime.NumCPU(), PortFree: map[int]bool{}, Resolved: map[string][]string{}, Outbound: map[string]error{}}
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		f.OSID, f.OSVersion = parseOSRelease(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		f.MemoryGB = parseMemInfo(string(b))
	}
	path := home
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		parent := parentDir(path)
		if parent == path {
			break
		}
		path = parent
	}
	if free, err := sys.FreeBytes(path); err == nil {
		f.DiskGB = float64(free) / (1 << 30)
	}
	if res, err := run.Run(ctx, sys.Cmd{Name: "docker", Args: []string{"version", "--format", "{{.Server.Version}}"}}); err == nil {
		f.DockerVersion = strings.TrimSpace(res.Stdout)
		if res, err := run.Run(ctx, sys.Cmd{Name: "docker", Args: []string{"compose", "version", "--short"}}); err == nil {
			f.ComposeVersion = strings.TrimSpace(res.Stdout)
		}
	}
	for _, p := range o.Ports {
		l, err := net.Listen("tcp", ":"+strconv.Itoa(p))
		f.PortFree[p] = err == nil
		if err == nil {
			l.Close()
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
				f.ServerIPs = append(f.ServerIPs, n.IP.String())
			}
		}
	}
	if ip := PublicIP(ctx); ip != "" {
		f.ServerIPs = append(f.ServerIPs, ip)
	}
	for _, d := range o.Domains {
		ips, _ := net.DefaultResolver.LookupHost(ctx, d)
		f.Resolved[d] = ips
	}
	for _, h := range outboundHosts {
		c, err := (&net.Dialer{Timeout: 8 * time.Second}).DialContext(ctx, "tcp", h+":443")
		if err == nil {
			c.Close()
		}
		f.Outbound[h] = err
	}
	return f
}

// PublicIP asks what address this server reaches the internet from. Empty when it can't find out.
func PublicIP(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://checkip.amazonaws.com", nil)
	if err != nil {
		return ""
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	b := make([]byte, 64)
	n, _ := res.Body.Read(b)
	ip := strings.TrimSpace(string(b[:n]))
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

func parentDir(p string) string {
	i := strings.LastIndexByte(strings.TrimRight(p, "/"), '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

func parseOSRelease(s string) (id, version string) {
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "ID":
			id = v
		case "VERSION_ID":
			version = v
		}
	}
	return id, version
}

func parseMemInfo(s string) float64 {
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, _ := strconv.ParseFloat(fields[1], 64)
			return kb / (1 << 20)
		}
	}
	return 0
}
