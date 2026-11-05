package config

import (
	"encoding/json"
	"testing"
)

func TestDefaultsAreValidAndTelemetryIsOff(t *testing.T) {
	c := Defaults("fleet.example.com")
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Telemetry.Enabled {
		t.Fatal("F07 says this defaults to off")
	}
}

func TestSnakeCaseFieldsSurviveJSONFromTheHostedApp(t *testing.T) {
	var c Config
	if err := json.Unmarshal([]byte(`{"domain":{"https_port":8443},"backups":{"keep_days":30},"email":{"from_name":"Parcel"}}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.Domain.HTTPSPort != 8443 || c.Backups.KeepDays != 30 || c.Email.FromName != "Parcel" {
		t.Fatalf("%+v", c)
	}
}

func TestValuesThatCouldBreakOutOfAFileAreRefused(t *testing.T) {
	for _, edit := range []func(*Config){
		func(c *Config) { c.Domain.Console = "fleet.example.com\nEVIL=1" },
		func(c *Config) { c.Domain.Console = "localhost" },
		func(c *Config) { c.Domain.Console = "1.2.3.4" },
		func(c *Config) { c.Domain.TLS = "none" },
		func(c *Config) { c.Storage.Bucket = "x y" },
		func(c *Config) { c.Maps.Routing = "http://x\n" },
		func(c *Config) { c.Email.Host = "$(reboot)" },
		func(c *Config) { c.Backups.At = "25:00" },
	} {
		c := Defaults("fleet.example.com")
		edit(&c)
		if c.Validate() == nil {
			t.Fatalf("%+v passed", c)
		}
	}
}
