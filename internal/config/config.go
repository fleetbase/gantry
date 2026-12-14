// Package config is config.yml: what screens F01 to F07 produce. It holds no secrets and is safe
// to read. Secrets live in secrets/, and this file only says what they're for.
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/fleetbase/gantry/internal/sys"
)

// DefaultHome is the server folder.
const DefaultHome = "/opt/fleetbase"

// Config is config.yml.
type Config struct {
	Schema    int       `yaml:"schema" json:"schema"`
	Domain    Domain    `yaml:"domain" json:"domain"`
	Database  Database  `yaml:"database" json:"database"`
	Storage   Storage   `yaml:"storage" json:"storage"`
	Email     Email     `yaml:"email" json:"email"`
	Maps      Maps      `yaml:"maps" json:"maps"`
	Backups   Backups   `yaml:"backups" json:"backups"`
	Telemetry Telemetry `yaml:"telemetry" json:"telemetry"`
	Agent     Agent     `yaml:"agent" json:"agent"`
	Admin     *Admin    `yaml:"admin,omitempty" json:"admin,omitempty"`
}

// Admin is the first account, created at the end of the install so the sign-up page is never left
// open to whoever finds the server first. Its password is a sealed secret, admin_password, kept only
// until the account exists. Without an Admin, the first person to open the console signs up.
type Admin struct {
	Name         string `yaml:"name" json:"name"`
	Email        string `yaml:"email" json:"email"`
	Organization string `yaml:"organization" json:"organization"`
}

// Domain is F01.
type Domain struct {
	Console   string `yaml:"console" json:"console"`
	API       string `yaml:"api" json:"api"`
	TLS       string `yaml:"tls" json:"tls"` // auto, own, internal
	HTTPPort  int    `yaml:"http_port,omitempty" json:"http_port,omitempty"`
	HTTPSPort int    `yaml:"https_port,omitempty" json:"https_port,omitempty"`
}

// Database is F02. The password is in secrets/.
type Database struct {
	Mode string `yaml:"mode" json:"mode"` // bundled, external
	Host string `yaml:"host,omitempty" json:"host,omitempty"`
	Port int    `yaml:"port,omitempty" json:"port,omitempty"`
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	User string `yaml:"user,omitempty" json:"user,omitempty"`
}

// Storage is F03. Keys are in secrets/.
type Storage struct {
	Mode     string `yaml:"mode" json:"mode"` // local, s3
	Bucket   string `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	Region   string `yaml:"region,omitempty" json:"region,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
}

// Email is F04. Passwords and API keys are in secrets/.
type Email struct {
	Mode     string `yaml:"mode" json:"mode"` // none, smtp, postmark, ses, mailgun, sendgrid, resend
	Host     string `yaml:"host,omitempty" json:"host,omitempty"`
	Port     int    `yaml:"port,omitempty" json:"port,omitempty"`
	User     string `yaml:"user,omitempty" json:"user,omitempty"`
	From     string `yaml:"from,omitempty" json:"from,omitempty"`
	FromName string `yaml:"from_name,omitempty" json:"from_name,omitempty"`
	Domain   string `yaml:"domain,omitempty" json:"domain,omitempty"` // Mailgun's sending domain
}

// Maps is F05. The Google Maps key, and keys for routing servers of your own, are in secrets/.
//
// Routing and route optimization run on Valhalla and VROOM whichever map is shown. Service "hosted"
// (the default, also when empty) uses Fleetbase Hosted Routing: once the first account exists the
// install registers for its free key with that account's email. Service "own" points Fleetbase at
// your own Valhalla and VROOM servers.
//
// Mode, Tiles and Routing are from before: mode "own" with a Routing address set OSRM, and is still
// honoured for configs that have it.
type Maps struct {
	Mode     string `yaml:"mode" json:"mode"` // public, google, own
	Tiles    string `yaml:"tiles,omitempty" json:"tiles,omitempty"`
	Routing  string `yaml:"routing,omitempty" json:"routing,omitempty"`
	Service  string `yaml:"service,omitempty" json:"service,omitempty"` // hosted (default), own
	Valhalla string `yaml:"valhalla,omitempty" json:"valhalla,omitempty"`
	Vroom    string `yaml:"vroom,omitempty" json:"vroom,omitempty"`
}

// OwnRouting is true when routing goes to the customer's own Valhalla and VROOM servers.
func (m Maps) OwnRouting() bool { return m.Service == "own" }

// Backups is F06. Keys are in secrets/.
type Backups struct {
	Every    string `yaml:"every" json:"every"` // 6h, 24h, 168h
	At       string `yaml:"at" json:"at"`       // HH:MM, in Timezone
	Timezone string `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	KeepDays int    `yaml:"keep_days" json:"keep_days"`
	Mode     string `yaml:"mode" json:"mode"` // local, s3
	Bucket   string `yaml:"bucket,omitempty" json:"bucket,omitempty"`
	Region   string `yaml:"region,omitempty" json:"region,omitempty"`
	Endpoint string `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
}

// Telemetry is F07, and defaults to off.
type Telemetry struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
}

// Agent says how the engine talks to the hosted app.
type Agent struct {
	Gateway    string `yaml:"gateway,omitempty" json:"gateway,omitempty"`
	Automation bool   `yaml:"automation" json:"automation"`
}

// Defaults returns a config with F01 to F07's defaults for a console address.
func Defaults(domain string) Config {
	return Config{
		Schema:   1,
		Domain:   Domain{Console: domain, API: "api." + domain, TLS: "auto", HTTPPort: 80, HTTPSPort: 443},
		Database: Database{Mode: "bundled"},
		Storage:  Storage{Mode: "local"},
		Email:    Email{Mode: "none"},
		Maps:     Maps{Mode: "public", Service: "hosted"},
		Backups:  Backups{Every: "24h", At: "02:00", KeepDays: 14, Mode: "local"},
		Agent:    Agent{Automation: true},
	}
}

// Path is where config.yml lives.
func Path(home string) string { return filepath.Join(home, "config.yml") }

// Load reads config.yml.
func Load(home string) (Config, error) {
	b, err := os.ReadFile(Path(home))
	if err != nil {
		return Config{}, err
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("config.yml: %w", err)
	}
	c.Fill()
	return c, c.Validate()
}

// Save writes config.yml.
func Save(home string, c Config) error {
	c.Fill()
	if err := c.Validate(); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return sys.WriteFile(Path(home), b, 0o644)
}

// Fill sets the defaults for anything left out: the API domain, TLS, and ports 80 and 443. Settings sent by the
// hosted app leave ports out, so call it on any config that didn't come from Load.
func (c *Config) Fill() {
	if c.Schema == 0 {
		c.Schema = 1
	}
	if c.Domain.API == "" && c.Domain.Console != "" {
		c.Domain.API = "api." + c.Domain.Console
	}
	if c.Domain.TLS == "" {
		c.Domain.TLS = "auto"
	}
	if c.Domain.HTTPPort == 0 {
		c.Domain.HTTPPort = 80
	}
	if c.Domain.HTTPSPort == 0 {
		c.Domain.HTTPSPort = 443
	}
	if c.Database.Port == 0 && c.Database.Mode == "external" {
		c.Database.Port = 3306
	}
}

var hostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)+$`)

func oneOf(field, v string, allowed ...string) error {
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %s (got %q)", field, strings.Join(allowed, ", "), v)
}

// safe rejects values that would break out of an env file line or a rendered template.
func safe(field, v string) error {
	if strings.ContainsAny(v, "\n\r\"'`$\\ ") {
		return fmt.Errorf("%s has a character that isn't allowed", field)
	}
	return nil
}

// Validate checks the config can be rendered safely.
func (c Config) Validate() error {
	for _, d := range []struct{ name, v string }{{"domain.console", c.Domain.Console}, {"domain.api", c.Domain.API}} {
		if !hostname.MatchString(d.v) || net.ParseIP(d.v) != nil {
			return fmt.Errorf("%s must be a hostname (got %q)", d.name, d.v)
		}
	}
	checks := []error{
		oneOf("domain.tls", c.Domain.TLS, "auto", "own", "internal"),
		oneOf("database.mode", c.Database.Mode, "bundled", "external"),
		oneOf("storage.mode", c.Storage.Mode, "local", "s3"),
		oneOf("email.mode", c.Email.Mode, "none", "smtp", "postmark", "ses", "mailgun", "sendgrid", "resend"),
		oneOf("maps.mode", c.Maps.Mode, "public", "google", "own"),
		oneOf("maps.service", c.Maps.Service, "", "hosted", "own"),
		oneOf("backups.mode", c.Backups.Mode, "local", "s3"),
		oneOf("backups.every", c.Backups.Every, "6h", "24h", "168h"),
	}
	for _, e := range checks {
		if e != nil {
			return e
		}
	}
	for _, f := range []struct{ name, v string }{
		{"database.host", c.Database.Host}, {"database.name", c.Database.Name}, {"database.user", c.Database.User},
		{"storage.bucket", c.Storage.Bucket}, {"storage.region", c.Storage.Region}, {"storage.endpoint", c.Storage.Endpoint},
		{"email.host", c.Email.Host}, {"email.user", c.Email.User}, {"email.from", c.Email.From}, {"email.domain", c.Email.Domain},
		{"maps.tiles", c.Maps.Tiles}, {"maps.routing", c.Maps.Routing},
		{"maps.valhalla", c.Maps.Valhalla}, {"maps.vroom", c.Maps.Vroom},
		{"backups.bucket", c.Backups.Bucket}, {"backups.region", c.Backups.Region}, {"backups.endpoint", c.Backups.Endpoint},
	} {
		if err := safe(f.name, f.v); err != nil {
			return err
		}
	}
	if c.Maps.OwnRouting() && (c.Maps.Valhalla == "" || c.Maps.Vroom == "") {
		return fmt.Errorf("maps.service own needs both maps.valhalla and maps.vroom")
	}
	if err := c.Admin.validate(); err != nil {
		return err
	}
	if c.Database.Mode == "external" && (c.Database.Host == "" || c.Database.Name == "" || c.Database.User == "") {
		return fmt.Errorf("an external database needs a host, name and user")
	}
	if c.Storage.Mode == "s3" && c.Storage.Bucket == "" {
		return fmt.Errorf("S3 storage needs a bucket")
	}
	if c.Backups.Mode == "s3" && c.Backups.Bucket == "" {
		return fmt.Errorf("S3 backups need a bucket")
	}
	if c.Email.Mode != "none" && c.Email.From == "" {
		return fmt.Errorf("email needs a from address")
	}
	if c.Backups.KeepDays < 1 {
		return fmt.Errorf("backups.keep_days must be at least 1")
	}
	if !regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`).MatchString(c.Backups.At) {
		return fmt.Errorf("backups.at must be HH:MM (got %q)", c.Backups.At)
	}
	return nil
}

var emailAddress = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// ValidateAdmin checks only the first account, for an installer asking about it.
func (c Config) ValidateAdmin() error { return c.Admin.validate() }

// validate matches what fleetbase:create-admin accepts, so a mistake shows before the install starts.
func (a *Admin) validate() error {
	if a == nil {
		return nil
	}
	for _, f := range []struct {
		name, v  string
		min, max int
	}{{"admin.name", a.Name, 2, 50}, {"admin.organization", a.Organization, 4, 100}} {
		n := len([]rune(strings.TrimSpace(f.v)))
		if n < f.min || n > f.max {
			return fmt.Errorf("%s must be %d to %d characters", f.name, f.min, f.max)
		}
		if strings.ContainsFunc(f.v, unicode.IsControl) {
			return fmt.Errorf("%s can't contain control characters", f.name)
		}
	}
	if !emailAddress.MatchString(a.Email) {
		return fmt.Errorf("admin.email must be an email address (got %q)", a.Email)
	}
	return nil
}

// ValidAdminPassword matches the password rules of fleetbase:create-admin and the sign-up page: at
// least 8 characters, with upper and lower case letters, a number and a symbol.
func ValidAdminPassword(pw string) error {
	var upper, lower, digit, symbol bool
	for _, r := range pw {
		switch {
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		case !unicode.IsSpace(r):
			symbol = true
		}
	}
	switch {
	case len([]rune(pw)) < 8:
		return fmt.Errorf("the password needs at least 8 characters")
	case !upper || !lower:
		return fmt.Errorf("the password needs both uppercase and lowercase letters")
	case !digit:
		return fmt.Errorf("the password needs at least 1 number")
	case !symbol:
		return fmt.Errorf("the password needs at least 1 symbol")
	}
	return nil
}
