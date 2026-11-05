package verify

import "testing"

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
