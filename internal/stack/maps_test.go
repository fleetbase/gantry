package stack

import (
	"testing"

	"github.com/fleetbase/gantry/internal/config"
)

func TestMapsEnv(t *testing.T) {
	g := Secrets{"app_key": "k", "socket_key": "s", "database_password": "d"}

	t.Run("hosted routing sets no OSRM and passes the Google key", func(t *testing.T) {
		c := config.Defaults("fleet.example.com")
		c.Maps.Mode = "google"
		env := appEnv(c, g, Secrets{"maps_google_key": "AIza-test"})
		if _, ok := env["OSRM_HOST"]; ok {
			t.Fatal("OSRM_HOST is set")
		}
		if env["GOOGLE_MAPS_API_KEY"] != "AIza-test" {
			t.Fatalf("google key: %q", env["GOOGLE_MAPS_API_KEY"])
		}
		for _, k := range []string{"VALHALLA_HOST", "VROOM_HOST", "VALHALLA_API_KEY", "VROOM_API_KEY"} {
			if _, ok := env[k]; ok {
				t.Fatalf("%s is set for hosted routing", k)
			}
		}
	})

	t.Run("own servers point Valhalla and VROOM there", func(t *testing.T) {
		c := config.Defaults("fleet.example.com")
		c.Maps = config.Maps{Mode: "google", Service: "own", Valhalla: "https://valhalla.internal", Vroom: "https://vroom.internal"}
		env := appEnv(c, g, Secrets{"maps_google_key": "AIza-test", "valhalla_key": "vk", "vroom_key": "rk"})
		want := map[string]string{"VALHALLA_HOST": "https://valhalla.internal", "VALHALLA_API_KEY": "vk", "VROOM_HOST": "https://vroom.internal", "VROOM_API_KEY": "rk"}
		for k, v := range want {
			if env[k] != v {
				t.Fatalf("%s = %q, want %q", k, env[k], v)
			}
		}
	})

	t.Run("an older own-servers config keeps its OSRM address", func(t *testing.T) {
		c := config.Defaults("fleet.example.com")
		c.Maps = config.Maps{Mode: "own", Routing: "https://osrm.internal"}
		if env := appEnv(c, g, Secrets{}); env["OSRM_HOST"] != "https://osrm.internal" {
			t.Fatalf("OSRM_HOST = %q", env["OSRM_HOST"])
		}
	})
}

func TestOwnRoutingNeedsBothServers(t *testing.T) {
	c := config.Defaults("fleet.example.com")
	c.Maps = config.Maps{Mode: "google", Service: "own", Valhalla: "https://valhalla.internal"}
	if err := c.Validate(); err == nil {
		t.Fatal("own routing without a VROOM server was accepted")
	}
	c.Maps.Vroom = "https://vroom.internal"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
