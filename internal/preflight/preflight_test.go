package preflight

import (
	"errors"
	"testing"

	"github.com/fleetbase/gantry/internal/failure"
)

func healthy() Facts {
	return Facts{
		OSID: "ubuntu", OSVersion: "24.04", Arch: "amd64", Cores: 4, MemoryGB: 16, DiskGB: 160,
		DockerVersion: "27.4.0", ComposeVersion: "2.30.0",
		PortFree:  map[int]bool{80: true, 443: true},
		ServerIPs: []string{"203.0.113.24"},
		Resolved:  map[string][]string{"fleet.example.com": {"203.0.113.24"}},
		Outbound:  map[string]error{"github.com": nil},
	}
}

var opts = Options{Domains: []string{"fleet.example.com"}, Ports: []int{80, 443}}

func find(t *testing.T, r Report, id string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no check %s in %+v", id, r)
	return Check{}
}

func TestHealthyServerPasses(t *testing.T) {
	r := Evaluate(healthy(), opts)
	if r.Blocked() {
		t.Fatalf("%+v", r)
	}
	for _, c := range r.Checks {
		if c.Status != Pass {
			t.Fatalf("%+v", c)
		}
	}
}

func TestEachBlockerHasItsCodeAndAFix(t *testing.T) {
	cases := []struct {
		name string
		edit func(*Facts)
		id   string
		code failure.Code
	}{
		{"os", func(f *Facts) { f.OSID = "centos"; f.OSVersion = "7" }, "os", failure.OSUnsupported},
		{"arch", func(f *Facts) { f.Arch = "arm64" }, "arch", failure.ArchUnsupported},
		{"cpu", func(f *Facts) { f.Cores = 1 }, "cpu", failure.NotEnoughCPU},
		{"memory", func(f *Facts) { f.MemoryGB = 2 }, "memory", failure.NotEnoughMemory},
		{"disk", func(f *Facts) { f.DiskGB = 10 }, "disk", failure.NotEnoughDisk},
		{"old docker", func(f *Facts) { f.DockerVersion = "20.10.7" }, "docker", failure.DockerUnavailable},
		{"no compose", func(f *Facts) { f.ComposeVersion = "" }, "docker", failure.DockerUnavailable},
		{"port", func(f *Facts) { f.PortFree[80] = false }, "port-80", failure.PortInUse},
		{"outbound", func(f *Facts) { f.Outbound["github.com"] = errors.New("x") }, "outbound-github.com", failure.OutboundBlocked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := healthy()
			c.edit(&f)
			r := Evaluate(f, opts)
			got := find(t, r, c.id)
			if got.Status != Block || got.Code != c.code || got.Fix == "" || !r.Blocked() {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestDNSOnlyWarns(t *testing.T) {
	f := healthy()
	f.Resolved["fleet.example.com"] = []string{"198.51.100.1"}
	r := Evaluate(f, opts)
	if got := find(t, r, "dns-fleet.example.com"); got.Status != Warn || got.Code != failure.DNSNotPointing {
		t.Fatalf("%+v", got)
	}
	if r.Blocked() {
		t.Fatal("DNS can be fixed while we work, so it shouldn't block")
	}
}

func TestNoDockerIsFine(t *testing.T) {
	f := healthy()
	f.DockerVersion, f.ComposeVersion = "", ""
	if got := find(t, Evaluate(f, opts), "docker"); got.Status != Pass {
		t.Fatalf("%+v", got)
	}
}

func TestSmallButUsableServerWarns(t *testing.T) {
	f := healthy()
	f.Cores, f.MemoryGB, f.DiskGB = 2, 3.8, 30
	r := Evaluate(f, opts)
	if r.Blocked() {
		t.Fatalf("%+v", r)
	}
	for _, id := range []string{"cpu", "memory", "disk"} {
		if got := find(t, r, id); got.Status != Warn {
			t.Fatalf("%+v", got)
		}
	}
}

func TestParsers(t *testing.T) {
	id, v := parseOSRelease("NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"24.04\"\n")
	if id != "ubuntu" || v != "24.04" {
		t.Fatal(id, v)
	}
	if got := parseMemInfo("MemTotal:       16384000 kB\nMemFree: 1 kB\n"); got < 15.6 || got > 15.7 {
		t.Fatal(got)
	}
}
