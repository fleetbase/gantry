package health

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

// F07 tells customers exactly what's sent. Adding a field here means updating that screen first.
func TestReportOnlyHasWhatF07Lists(t *testing.T) {
	var names []string
	rt := reflect.TypeOf(Report{})
	for i := 0; i < rt.NumField(); i++ {
		names = append(names, strings.Split(rt.Field(i).Tag.Get("json"), ",")[0])
	}
	sort.Strings(names)
	want := "cert_expires,disk_free_bytes,last_backup,last_backup_seconds,maintenance,memory_free_gb,run,run_status,services,version"
	if strings.Join(names, ",") != want {
		t.Fatalf("report fields changed: %v", names)
	}
}

func TestParseServices(t *testing.T) {
	got := ParseServices(`{"Service":"application","State":"running","Health":"healthy"}
{"Service":"console","State":"running","Health":""}
not json
`)
	if len(got) != 2 || got[0].Name != "application" || got[1].Health != "" {
		t.Fatalf("%+v", got)
	}
}

func TestHealthy(t *testing.T) {
	if (Report{}).Healthy() {
		t.Fatal("no services can't be healthy")
	}
	ok := Report{Services: []Service{{Name: "a", State: "running", Health: "healthy"}, {Name: "b", State: "running"}}}
	if !ok.Healthy() {
		t.Fatal()
	}
	if (Report{Services: []Service{{Name: "a", State: "running", Health: "unhealthy"}}}).Healthy() {
		t.Fatal()
	}
	if (Report{Services: []Service{{Name: "a", State: "exited"}}}).Healthy() {
		t.Fatal()
	}
}
