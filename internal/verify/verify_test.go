package verify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublishedByNonProxy(t *testing.T) {
	ok := "proxy 0.0.0.0:443->443/tcp\ndatabase 3306/tcp\ncache 6379/tcp\n"
	if got := PublishedByNonProxy(ok); got != "" {
		t.Fatal(got)
	}
	bad := "proxy 0.0.0.0:443->443/tcp\ndatabase 0.0.0.0:3306->3306/tcp\n"
	if got := PublishedByNonProxy(bad); got == "" {
		t.Fatal("a public database port went unnoticed")
	}
}

// The console's API address is built into its script, so that's where the check looks.
func TestConsoleBuiltFor(t *testing.T) {
	script := "define('@fleetbase/console/config/environment',{API:{host:'https://api.fleet.example.com'}})"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/assets/@fleetbase/console-0123abcd.js" {
			_, _ = w.Write([]byte(strings.Repeat(" ", 2<<20) + script))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	page := `<html><script src="/assets/@fleetbase/console-0123abcd.js"></script></html>`
	if err := consoleBuiltFor(context.Background(), srv.Client(), srv.URL, page, "api.fleet.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := consoleBuiltFor(context.Background(), srv.Client(), srv.URL, page, "api.other.example.com"); err == nil {
		t.Fatal("a console built for another address passed")
	}
	if err := consoleBuiltFor(context.Background(), srv.Client(), srv.URL, "<html></html>", "api.fleet.example.com"); err == nil {
		t.Fatal("a page without the console's script passed")
	}
}
