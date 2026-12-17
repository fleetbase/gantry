// Package stack renders the Fleetbase compose stack from config.yml and runs it. The layout is:
//
//	config.yml             no secrets, safe to read
//	secrets/               0700: generated.env, provided.env, app.env, database.env, socket.env
//	stack/<version>/       compose.yml, Caddyfile, site/, mysql-init/, stack.env
//	current -> stack/<version>
//	data/  certs/  backups/  state/  run/  logs/
package stack

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/sys"
)

// ProjectName is the compose project, fixed so a re-render always finds the same containers.
const ProjectName = "fleetbase"

// Stack works on one server folder.
type Stack struct {
	Home string
	Run  sys.Runner

	// How long and how often to wait for health checks. Tests shorten them.
	ReadyTimeout time.Duration
	ReadyEvery   time.Duration
}

// project is the compose project name. GANTRY_COMPOSE_PROJECT exists so a test on a developer's machine
// can't touch a Fleetbase they already run there.
func project() string {
	if p := os.Getenv("GANTRY_COMPOSE_PROJECT"); p != "" {
		return p
	}
	return ProjectName
}

// Images overrides the images a version's compose file would use. A signed release pins digests.
type Images struct{ API, Console, ConsoleBuilder, Socket string }

// EnsureLayout creates the server folder.
func (s *Stack) EnsureLayout() error {
	for _, d := range []string{"config", "run", "certs", "data/storage", "data/extensions", "data/caddy", "data/mysql", "data/valkey", "backups", "state", "logs", "stack"} {
		if err := os.MkdirAll(filepath.Join(s.Home, d), 0o755); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.secretsDir(), 0o700); err != nil {
		return err
	}
	return os.Chmod(s.secretsDir(), 0o700)
}

func (s *Stack) secretsDir() string { return filepath.Join(s.Home, "secrets") }

// VersionDir is the folder for one version's stack.
func (s *Stack) VersionDir(version string) string { return filepath.Join(s.Home, "stack", version) }

// CurrentVersion reads the current link. Empty means nothing is installed yet.
func (s *Stack) CurrentVersion() string {
	target, err := os.Readlink(filepath.Join(s.Home, "current"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// SetCurrent moves the current link in one step.
func (s *Stack) SetCurrent(version string) error {
	return sys.Symlink(filepath.Join("stack", version), filepath.Join(s.Home, "current"))
}

// InstallFiles copies a version's stack files from a folder or an fs.
func (s *Stack) InstallFiles(version string, src fs.FS) error {
	dst := s.VersionDir(version)
	return fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, p)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		return sys.WriteFile(target, b, 0o644)
	})
}

// Secrets are what config.yml leaves out. Generated values never change once made, because a new
// app key would make encrypted data unreadable.
type Secrets map[string]string

// Names a sealed blob or a customer may provide. Anything else is refused, so a blob can't set
// arbitrary environment variables in the containers.
var providedNames = map[string]bool{
	"database_password": true, "storage_access_key": true, "storage_secret_key": true,
	"email_password": true, "maps_google_key": true, "valhalla_key": true, "vroom_key": true,
	"backup_access_key": true, "backup_secret_key": true, "admin_password": true,
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ReadEnv reads KEY=VALUE lines written by WriteEnv. Values are single quoted.
func ReadEnv(path string) (Secrets, error) {
	out := Secrets{}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			v = strings.ReplaceAll(v[1:len(v)-1], `\'`, `'`)
		}
		out[k] = v
	}
	return out, nil
}

func quote(v string) string {
	return "'" + strings.ReplaceAll(v, `'`, `\'`) + "'"
}

// WriteEnv writes a 0600 file. Single quotes stop compose treating $ in a password as a variable.
// Compose takes everything inside them literally except \', so a backslash can't sit before a quote
// or at the end of a value.
func WriteEnv(path string, vals Secrets) error {
	keys := make([]string, 0, len(vals))
	for k, v := range vals {
		if strings.ContainsAny(v, "\n\r") {
			return fmt.Errorf("%s has a line break, which an env file can't hold", k)
		}
		if strings.HasSuffix(v, `\`) || strings.Contains(v, `\'`) {
			return fmt.Errorf("%s has a backslash at its end or before a quote, which an env file can't hold", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, quote(vals[k]))
	}
	return sys.WriteFile(path, b.Bytes(), 0o600)
}

// Generated returns the generated secrets, creating any that are missing.
func (s *Stack) Generated() (Secrets, error) {
	path := filepath.Join(s.secretsDir(), "generated.env")
	g, err := ReadEnv(path)
	if err != nil {
		return nil, err
	}
	changed := false
	if g["app_key"] == "" {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return nil, err
		}
		g["app_key"] = "base64:" + base64.StdEncoding.EncodeToString(k)
		changed = true
	}
	for name, n := range map[string]int{"socket_key": 32, "database_password": 24, "database_root_password": 24} {
		if g[name] == "" {
			v, err := randHex(n)
			if err != nil {
				return nil, err
			}
			g[name] = v
			changed = true
		}
	}
	if changed {
		if err := WriteEnv(path, g); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Provided returns what the customer gave us.
func (s *Stack) Provided() (Secrets, error) {
	return ReadEnv(filepath.Join(s.secretsDir(), "provided.env"))
}

// SetProvided merges values into provided.env. An unknown name is an error.
func (s *Stack) SetProvided(vals Secrets) error {
	for k := range vals {
		if !providedNames[k] {
			return fmt.Errorf("%q isn't a setting the engine accepts", k)
		}
	}
	p, err := s.Provided()
	if err != nil {
		return err
	}
	for k, v := range vals {
		p[k] = v
	}
	return WriteEnv(filepath.Join(s.secretsDir(), "provided.env"), p)
}

// ForgetProvided removes provided secrets that are no longer needed, such as the first account's
// password once the account exists.
func (s *Stack) ForgetProvided(names ...string) error {
	p, err := s.Provided()
	if err != nil {
		return err
	}
	for _, k := range names {
		delete(p, k)
	}
	return WriteEnv(filepath.Join(s.secretsDir(), "provided.env"), p)
}

func withPort(host string, port int) string {
	if port == 443 || port == 0 {
		return host
	}
	return host + ":" + strconv.Itoa(port)
}

// DatabaseURL is what the API connects to. The password is escaped, so any character is safe.
func DatabaseURL(c config.Config, g, p Secrets) string {
	if c.Database.Mode == "bundled" {
		return "mysql://fleetbase:" + url.QueryEscape(g["database_password"]) + "@database/fleetbase"
	}
	u := url.URL{
		Scheme: "mysql",
		User:   url.UserPassword(c.Database.User, p["database_password"]),
		Host:   c.Database.Host + ":" + strconv.Itoa(c.Database.Port),
		Path:   "/" + c.Database.Name,
	}
	return u.String()
}

func appEnv(c config.Config, g, p Secrets) Secrets {
	consoleURL := "https://" + withPort(c.Domain.Console, c.Domain.HTTPSPort)
	apiURL := "https://" + withPort(c.Domain.API, c.Domain.HTTPSPort)
	telemetryOff := "true"
	if c.Telemetry.Enabled {
		telemetryOff = "false"
	}
	env := Secrets{
		"APP_NAME": "Fleetbase", "APP_KEY": g["app_key"], "APP_URL": apiURL, "APP_DEBUG": "false",
		"ENVIRONMENT": "production", "CONSOLE_HOST": consoleURL, "SESSION_DOMAIN": c.Domain.Console,
		"DATABASE_URL": DatabaseURL(c, g, p), "QUEUE_CONNECTION": "redis", "REDIS_QUEUE_DB": "1",
		"CACHE_DRIVER": "redis", "CACHE_PATH": "/fleetbase/api/storage/framework/cache",
		"CACHE_URL": "tcp://cache", "REDIS_URL": "tcp://cache", "LOG_CHANNEL": "stderr",
		"BROADCAST_DRIVER": "socketcluster", "SOCKETCLUSTER_AUTH_ENABLED": "false",
		"SOCKETCLUSTER_AUTH_KEY": g["socket_key"], "SOCKETCLUSTER_PUBLISH_URL": "http://socket:8001",
		"SOCKETCLUSTER_ORIGIN": consoleURL, "REGISTRY_HOST": "https://registry.fleetbase.io",
		"REGISTRY_PREINSTALLED_EXTENSIONS": "true", "TELEMETRY_DISABLED": telemetryOff,
		"MAIL_MAILER": "log", "MAIL_FROM_ADDRESS": "hello@" + c.Domain.Console, "MAIL_FROM_NAME": "Fleetbase",
	}
	if c.Storage.Mode == "s3" {
		env["FILESYSTEM_DRIVER"] = "s3"
		env["AWS_BUCKET"] = c.Storage.Bucket
		env["AWS_DEFAULT_REGION"] = c.Storage.Region
		env["AWS_ACCESS_KEY_ID"] = p["storage_access_key"]
		env["AWS_SECRET_ACCESS_KEY"] = p["storage_secret_key"]
		if c.Storage.Endpoint != "" {
			env["AWS_ENDPOINT"] = c.Storage.Endpoint
			env["AWS_USE_PATH_STYLE_ENDPOINT"] = "true"
		}
	}
	if c.Email.Mode != "none" {
		env["MAIL_FROM_ADDRESS"] = c.Email.From
		if c.Email.FromName != "" {
			env["MAIL_FROM_NAME"] = c.Email.FromName
		}
		switch c.Email.Mode {
		case "smtp":
			env["MAIL_MAILER"] = "smtp"
			env["MAIL_HOST"] = c.Email.Host
			env["MAIL_PORT"] = strconv.Itoa(c.Email.Port)
			env["MAIL_USERNAME"] = c.Email.User
			env["MAIL_PASSWORD"] = p["email_password"]
		case "postmark":
			env["MAIL_MAILER"] = "postmark"
			env["POSTMARK_TOKEN"] = p["email_password"]
		case "ses":
			env["MAIL_MAILER"] = "ses"
		case "mailgun":
			env["MAIL_MAILER"] = "mailgun"
			env["MAILGUN_DOMAIN"] = c.Email.Domain
			env["MAILGUN_SECRET"] = p["email_password"]
		case "sendgrid":
			env["MAIL_MAILER"] = "sendgrid"
			env["SENDGRID_API_KEY"] = p["email_password"]
		case "resend":
			env["MAIL_MAILER"] = "resend"
			env["RESEND_KEY"] = p["email_password"]
		}
	}
	// Google does address search and reverse geocoding whichever map is shown, so the key goes in
	// whenever there is one. OSRM isn't set: Fleetbase routes with Valhalla, and treats the public
	// OSRM demo server as not configured anyway.
	if k := p["maps_google_key"]; k != "" {
		env["GOOGLE_MAPS_API_KEY"] = k
	}
	switch {
	case c.Maps.OwnRouting():
		env["VALHALLA_HOST"] = c.Maps.Valhalla
		env["VROOM_HOST"] = c.Maps.Vroom
		if k := p["valhalla_key"]; k != "" {
			env["VALHALLA_API_KEY"] = k
		}
		if k := p["vroom_key"]; k != "" {
			env["VROOM_API_KEY"] = k
		}
	case c.Maps.Mode == "own" && c.Maps.Routing != "":
		env["OSRM_HOST"] = c.Maps.Routing
	}
	return env
}

// RenderConfig writes everything derived from config.yml that isn't tied to a version. It's safe
// to run again: generated secrets are kept.
func (s *Stack) RenderConfig(c config.Config) error {
	if err := s.EnsureLayout(); err != nil {
		return err
	}
	g, err := s.Generated()
	if err != nil {
		return err
	}
	p, err := s.Provided()
	if err != nil {
		return err
	}
	if err := WriteEnv(filepath.Join(s.secretsDir(), "app.env"), appEnv(c, g, p)); err != nil {
		return err
	}
	dbEnv := filepath.Join(s.secretsDir(), "database.env")
	if c.Database.Mode == "bundled" {
		if err := WriteEnv(dbEnv, Secrets{
			"MYSQL_DATABASE": "fleetbase", "MYSQL_USER": "fleetbase",
			"MYSQL_PASSWORD": g["database_password"], "MYSQL_ROOT_PASSWORD": g["database_root_password"],
		}); err != nil {
			return err
		}
	}
	sockOpts, err := json.Marshal(map[string]string{"origins": c.Domain.Console + ":*," + c.Domain.API + ":*"})
	if err != nil {
		return err
	}
	if err := WriteEnv(filepath.Join(s.secretsDir(), "socket.env"), Secrets{
		"SOCKETCLUSTER_AUTH_ENABLED":  "false",
		"SOCKETCLUSTER_AUTH_KEY":      g["socket_key"],
		"SOCKETCLUSTER_AUTHORIZE_URL": "http://application:8000/int/v1/socket/authorize",
		"SOCKETCLUSTER_OPTIONS":       string(sockOpts),
	}); err != nil {
		return err
	}
	return nil
}

// BuildConsole builds a version's console for the addresses in its stack.env. A production console
// reads its API address at build time, so it's built on the server, from the release's builder image.
func (s *Stack) BuildConsole(ctx context.Context, version string) error {
	if _, err := s.Compose(ctx, version, "build", "console"); err != nil {
		return failure.Wrap(failure.ConsoleBuild, "couldn't build the console", err).
			WithFix("Building the console needs about 3 GB of free memory. Check the server's memory, then retry.")
	}
	return nil
}

// RenderVersion writes a version's stack.env. It holds no secrets.
func (s *Stack) RenderVersion(c config.Config, version string, img Images) error {
	home, err := filepath.Abs(s.Home)
	if err != nil {
		return err
	}
	profiles := ""
	if c.Database.Mode == "bundled" {
		profiles = "bundled-database"
	}
	lines := []string{
		"COMPOSE_PROJECT_NAME=" + project(),
		"COMPOSE_PROFILES=" + profiles,
		"FLEETBASE_HOME=" + home,
		"FLEETBASE_VERSION=" + version,
		"CONSOLE_DOMAIN=" + c.Domain.Console,
		"API_DOMAIN=" + c.Domain.API,
		"TLS_MODE=" + c.Domain.TLS,
		"HTTP_PORT=" + strconv.Itoa(c.Domain.HTTPPort),
		"HTTPS_PORT=" + strconv.Itoa(c.Domain.HTTPSPort),
	}
	if img.API != "" {
		lines = append(lines, "FLEETBASE_API_IMAGE="+img.API)
	}
	if img.Console != "" {
		lines = append(lines, "FLEETBASE_CONSOLE_IMAGE="+img.Console)
	}
	if img.ConsoleBuilder != "" {
		lines = append(lines, "FLEETBASE_CONSOLE_BUILDER_IMAGE="+img.ConsoleBuilder)
	}
	if img.Socket != "" {
		lines = append(lines, "FLEETBASE_SOCKET_IMAGE="+img.Socket)
	}
	return sys.WriteFile(filepath.Join(s.VersionDir(version), "stack.env"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
}

// VersionImages reads back the images a version's stack.env pins, so it can be rendered again with new
// settings without fetching its manifest.
func (s *Stack) VersionImages(version string) (Images, error) {
	b, err := os.ReadFile(filepath.Join(s.VersionDir(version), "stack.env"))
	if err != nil {
		return Images{}, err
	}
	var img Images
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "FLEETBASE_API_IMAGE":
			img.API = v
		case "FLEETBASE_CONSOLE_IMAGE":
			img.Console = v
		case "FLEETBASE_CONSOLE_BUILDER_IMAGE":
			img.ConsoleBuilder = v
		case "FLEETBASE_SOCKET_IMAGE":
			img.Socket = v
		}
	}
	return img, nil
}

// Compose runs docker compose for a version's stack.
func (s *Stack) Compose(ctx context.Context, version string, args ...string) (sys.Result, error) {
	dir, err := filepath.Abs(s.VersionDir(version))
	if err != nil {
		return sys.Result{}, err
	}
	full := append([]string{"compose", "-f", filepath.Join(dir, "compose.yml"), "--env-file", filepath.Join(dir, "stack.env")}, args...)
	return s.Run.Run(ctx, sys.Cmd{Name: "docker", Args: full, Dir: dir})
}

// ComposeIn is Compose with stdin, for a secret that mustn't appear in the process list.
func (s *Stack) ComposeIn(ctx context.Context, version string, stdin io.Reader, args ...string) (sys.Result, error) {
	dir, err := filepath.Abs(s.VersionDir(version))
	if err != nil {
		return sys.Result{}, err
	}
	full := append([]string{"compose", "-f", filepath.Join(dir, "compose.yml"), "--env-file", filepath.Join(dir, "stack.env")}, args...)
	return s.Run.Run(ctx, sys.Cmd{Name: "docker", Args: full, Dir: dir, Stdin: stdin})
}

// ComposeOut is Compose with stdout sent to w, for a dump too large to hold in memory.
func (s *Stack) ComposeOut(ctx context.Context, version string, w io.Writer, r io.Reader, args ...string) (sys.Result, error) {
	dir, err := filepath.Abs(s.VersionDir(version))
	if err != nil {
		return sys.Result{}, err
	}
	full := append([]string{"compose", "-f", filepath.Join(dir, "compose.yml"), "--env-file", filepath.Join(dir, "stack.env")}, args...)
	return s.Run.Run(ctx, sys.Cmd{Name: "docker", Args: full, Dir: dir, Stdout: w, Stdin: r})
}

// Maintenance turns the maintenance page on or off. Caddy checks the flag on each request, so
// there's no reload to fail halfway.
func (s *Stack) Maintenance(on bool) error {
	flag := filepath.Join(s.Home, "run", "maintenance")
	if on {
		return sys.WriteFile(flag, nil, 0o644)
	}
	if err := os.Remove(flag); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// InMaintenance says whether the flag is set.
func (s *Stack) InMaintenance() bool {
	_, err := os.Stat(filepath.Join(s.Home, "run", "maintenance"))
	return err == nil
}

// Down stops and removes the stack's containers, and its named volumes too when volumes is set. Without the current
// version's files, as after an uninstall that stopped partway, it finds the containers by the compose project's name.
func (s *Stack) Down(ctx context.Context, volumes bool) error {
	args := []string{"down", "--remove-orphans"}
	if volumes {
		args = append(args, "--volumes")
	}
	if v := s.CurrentVersion(); v != "" {
		if _, err := os.Stat(filepath.Join(s.VersionDir(v), "compose.yml")); err == nil {
			_, err := s.Compose(ctx, v, args...)
			return err
		}
	}
	_, err := s.Run.Run(ctx, sys.Cmd{Name: "docker", Args: append([]string{"compose", "-p", project()}, args...)})
	return err
}
