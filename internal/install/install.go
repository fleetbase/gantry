// Package install runs a fresh install: the seven steps on screen I01, each recorded in the journal
// and safe to repeat, which is what "retry from this step" on I02 needs.
package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/journal"
	"github.com/fleetbase/gantry/internal/manifest"
	"github.com/fleetbase/gantry/internal/preflight"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
	"github.com/fleetbase/gantry/internal/systemd"
	"github.com/fleetbase/gantry/internal/verify"
)

// Step IDs, in the order I01 shows them.
const (
	StepPrepare     = "prepare"
	StepDocker      = "docker"
	StepImages      = "images"
	StepStart       = "start"
	StepDatabase    = "database"
	StepCertificate = "certificate"
	StepTest        = "test"
)

// Steps is the whole list.
var Steps = []string{StepPrepare, StepDocker, StepImages, StepStart, StepDatabase, StepCertificate, StepTest}

// Options are an install's inputs.
type Options struct {
	Home    string
	Config  config.Config
	Version string // empty for the latest release
	Sealed  string // sealed secrets from the browser
	// AdminPassword is the first account's password, typed at the command line. The web flow seals it.
	AdminPassword string

	// For a release, Fetcher is used. For a local stack (development and CI), set StackFS and
	// DevImages, which skips signature checks and so is only reachable from the command line.
	Fetcher   *manifest.Fetcher
	StackFS   fs.FS
	DevImages stack.Images

	Bin string // this binary, for the systemd units

	// FromBackup is a backup folder to restore instead of setting up an empty database. The old
	// secrets/ folder must already be in place, because the app key decrypts data in the dump.
	FromBackup string
}

// Installer runs an install.
type Installer struct {
	Opts   Options
	Run    sys.Runner
	Events *events.Stream
	Stack  *stack.Stack
	// How long to wait for a certificate. Tests shorten it.
	CertTimeout time.Duration
	// Verify is replaced in tests.
	Verify func(ctx context.Context, c config.Config, version string) error
}

// New makes an installer.
func New(o Options, run sys.Runner, s *events.Stream) *Installer {
	// Settings from the hosted app leave the ports out. Without this, stack.env gets HTTP_PORT=0 and Docker publishes
	// the proxy on a random port, so the certificate can never be issued.
	o.Config.Fill()
	in := &Installer{Opts: o, Run: run, Events: s, Stack: &stack.Stack{Home: o.Home, Run: run}, CertTimeout: 10 * time.Minute}
	in.Verify = func(ctx context.Context, c config.Config, version string) error {
		v := &verify.Verifier{Stack: in.Stack, Config: c, Version: version, Events: s}
		return v.Run(ctx)
	}
	return in
}

// Execute installs, or carries on an install whose journal says it stopped.
func (in *Installer) Execute(ctx context.Context) error {
	j, err := in.openJournal()
	if err != nil {
		return err
	}
	in.Events.SetRun(j.Run)
	in.Events.Emit(events.Event{Kind: events.RunStart, Message: "install"})
	err = j.RunSteps(ctx, in.Events, in.actions(j))
	if err != nil {
		in.Events.Failed(events.RunFailed, "", err)
		return err
	}
	j.Status = journal.Done
	if err := j.Save(); err != nil {
		return err
	}
	in.Events.Emit(events.Event{Kind: events.RunDone, Message: "Fleetbase is running at " + in.baseURL()})
	return nil
}

func (in *Installer) baseURL() string {
	c := in.Opts.Config
	base := "https://" + c.Domain.Console
	if c.Domain.HTTPSPort != 443 {
		base = fmt.Sprintf("%s:%d", base, c.Domain.HTTPSPort)
	}
	return base
}

// SetupLink is where to go once the install is done: the console's sign-in when the first account
// was created during the install, or the sign-up page when it wasn't.
func (in *Installer) SetupLink() string {
	if in.Opts.Config.Admin != nil && in.Opts.FromBackup == "" {
		return in.baseURL()
	}
	return in.baseURL() + "/onboard"
}

func (in *Installer) openJournal() (*journal.Journal, error) {
	j, err := journal.Load(in.Opts.Home)
	switch {
	case err == nil && j.Kind == "install" && j.Status == journal.Running:
		return j, nil
	case err == nil && j.Kind == "install" && j.Status == journal.Done:
		return nil, errors.New("Fleetbase is already installed here. Use gantry upgrade to change version")
	case err != nil && !errors.Is(err, journal.ErrNone):
		return nil, err
	}
	if in.Stack.CurrentVersion() != "" {
		return nil, errors.New("Fleetbase is already installed here. Use gantry upgrade to change version")
	}
	if err := os.MkdirAll(in.Opts.Home, 0o755); err != nil {
		return nil, err
	}
	run := "install-" + time.Now().UTC().Format("20060102-150405")
	return journal.Create(in.Opts.Home, run, "install", "", in.Opts.Version, Steps)
}

func (in *Installer) actions(j *journal.Journal) []journal.Action {
	return []journal.Action{
		{ID: StepPrepare, Message: "Preparing the server", Run: func(ctx context.Context) error { return in.prepare(ctx, j) }},
		{ID: StepDocker, Message: "Installing Docker", Run: in.docker},
		{ID: StepImages, Message: "Downloading Fleetbase", Run: func(ctx context.Context) error { return in.images(ctx, j) }},
		{ID: StepStart, Message: "Starting Fleetbase", Run: func(ctx context.Context) error { return in.start(ctx, j) }},
		{ID: StepDatabase, Message: "Setting up the database", Run: func(ctx context.Context) error { return in.database(ctx, j) }},
		{ID: StepCertificate, Message: "Getting a certificate", Run: in.certificate},
		{ID: StepTest, Message: "Testing everything", Run: func(ctx context.Context) error { return in.test(ctx, j) }},
	}
}

func (in *Installer) prepare(ctx context.Context, j *journal.Journal) error {
	if err := in.Stack.EnsureLayout(); err != nil {
		return err
	}
	if in.Opts.FromBackup != "" {
		if _, err := os.Stat(filepath.Join(in.Opts.Home, "secrets", "generated.env")); err != nil {
			return failure.New(failure.RestoreFailed, "the old secrets aren't here").WithFix("Copy the old server's secrets/ folder to " + filepath.Join(in.Opts.Home, "secrets") + ", then retry. Without its app key, encrypted data can't be read.")
		}
		meta, err := backup.ReadFolder(in.Opts.FromBackup)
		if err != nil {
			return err
		}
		in.Opts.Version = meta.Version
	}
	if in.Opts.Sealed != "" {
		if err := in.Stack.Unseal(in.Opts.Sealed); err != nil {
			return failure.Wrap(failure.Internal, "couldn't open the sealed settings", err)
		}
	}
	if err := in.checkAdmin(); err != nil {
		return err
	}
	if err := config.Save(in.Opts.Home, in.Opts.Config); err != nil {
		return err
	}
	if err := in.Stack.RenderConfig(in.Opts.Config); err != nil {
		return err
	}
	if in.Opts.Config.Domain.TLS == "own" {
		if err := verify.OwnCertificatePresent(in.Opts.Home); err != nil {
			return err
		}
	}
	version, images, err := in.resolveStack(ctx, j)
	if err != nil {
		return err
	}
	j.Values["version"] = version
	j.To = version
	if err := in.Stack.RenderVersion(in.Opts.Config, version, images); err != nil {
		return err
	}
	in.Events.Logf(StepPrepare, "created %s", in.Opts.Home)
	return j.Save()
}

// resolveStack puts a version's stack files in place, from a signed release or a local folder.
func (in *Installer) resolveStack(ctx context.Context, j *journal.Journal) (string, stack.Images, error) {
	if in.Opts.StackFS != nil {
		if in.Opts.Version == "" {
			return "", stack.Images{}, errors.New("a local stack needs --version")
		}
		return in.Opts.Version, in.Opts.DevImages, in.Stack.InstallFiles(in.Opts.Version, in.Opts.StackFS)
	}
	f := in.Opts.Fetcher
	if f == nil {
		f = &manifest.Fetcher{Client: http.DefaultClient, Keys: manifest.Keys()}
	}
	m, raw, sig, err := f.Fetch(ctx, in.Opts.Version)
	if err != nil {
		return "", stack.Images{}, err
	}
	dir := in.Stack.VersionDir(m.Version)
	if err := f.FetchStack(ctx, m, dir); err != nil {
		return "", stack.Images{}, err
	}
	if err := sys.WriteFile(filepath.Join(dir, "manifest.yml"), raw, 0o644); err != nil {
		return "", stack.Images{}, err
	}
	if err := sys.WriteFile(filepath.Join(dir, "manifest.yml.sig"), sig, 0o644); err != nil {
		return "", stack.Images{}, err
	}
	return m.Version, stack.Images{API: m.Images.API, Console: m.Images.Console, ConsoleBuilder: m.Images.ConsoleBuilder, Socket: m.Images.Socket}, nil
}

func (in *Installer) docker(ctx context.Context) error {
	if _, err := in.Run.Run(ctx, sys.Cmd{Name: "docker", Args: []string{"compose", "version", "--short"}}); err == nil {
		if _, err := in.Run.Run(ctx, sys.Cmd{Name: "docker", Args: []string{"version", "--format", "{{.Server.Version}}"}}); err == nil {
			in.Events.Logf(StepDocker, "already installed")
			return nil
		}
	}
	if runtime.GOOS != "linux" {
		return failure.New(failure.DockerInstall, "Docker can only be installed for you on Linux")
	}
	osID, codename, err := osRelease()
	if err != nil {
		return failure.Wrap(failure.DockerInstall, "can't read the OS", err)
	}
	run := func(name string, env []string, args ...string) error {
		_, err := in.Run.Run(ctx, sys.Cmd{Name: name, Args: args, Env: env})
		return err
	}
	noninteractive := []string{"DEBIAN_FRONTEND=noninteractive"}
	source := fmt.Sprintf("deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/%s %s stable\n", osID, codename)
	steps := []func() error{
		func() error { return run("apt-get", noninteractive, "update", "-y") },
		func() error { return run("apt-get", noninteractive, "install", "-y", "ca-certificates", "curl") },
		func() error { return run("install", nil, "-m", "0755", "-d", "/etc/apt/keyrings") },
		func() error {
			return run("curl", nil, "-fsSL", "https://download.docker.com/linux/"+osID+"/gpg", "-o", "/etc/apt/keyrings/docker.asc")
		},
		func() error { return run("chmod", nil, "a+r", "/etc/apt/keyrings/docker.asc") },
		func() error { return sys.WriteFile("/etc/apt/sources.list.d/docker.list", []byte(source), 0o644) },
		func() error { return run("apt-get", noninteractive, "update", "-y") },
		func() error {
			return run("apt-get", noninteractive, "install", "-y", "docker-ce", "docker-ce-cli", "containerd.io", "docker-compose-plugin")
		},
		func() error { return run("systemctl", nil, "enable", "--now", "docker") },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return failure.Wrap(failure.DockerInstall, "couldn't install Docker", err)
		}
	}
	in.Events.Logf(StepDocker, "running")
	return nil
}

func osRelease() (id, codename string, err error) {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		switch k {
		case "ID":
			id = v
		case "VERSION_CODENAME":
			codename = v
		}
	}
	if id == "" || codename == "" {
		return "", "", errors.New("os-release has no ID or VERSION_CODENAME")
	}
	return id, codename, nil
}

func (in *Installer) images(ctx context.Context, j *journal.Journal) error {
	if in.Opts.DevImages.API != "" {
		in.Events.Logf(StepImages, "using images already on this machine")
		return nil
	}
	if _, err := in.Stack.Compose(ctx, j.Values["version"], "pull", "--quiet", "--ignore-buildable"); err != nil {
		if in.Opts.StackFS != nil {
			// A local stack can use images that exist only on this machine.
			in.Events.Logf(StepImages, "pull failed, carrying on with local images: %v", err)
			return nil
		}
		return failure.Wrap(failure.PullFailed, "couldn't download Fleetbase", err)
	}
	in.Events.Logf(StepImages, "building the console for %s", in.Opts.Config.Domain.API)
	return in.Stack.BuildConsole(ctx, j.Values["version"])
}

func (in *Installer) start(ctx context.Context, j *journal.Journal) error {
	version := j.Values["version"]
	// The holding page stays up until every test has passed.
	if err := in.Stack.Maintenance(true); err != nil {
		return err
	}
	if err := in.Stack.SetCurrent(version); err != nil {
		return err
	}
	// Database and cache first, so the API's first boot finds them.
	first := []string{"cache"}
	if in.Opts.Config.Database.Mode == "bundled" {
		first = append(first, "database")
	}
	if err := in.Stack.Up(ctx, version, first...); err != nil {
		return failure.Wrap(failure.StartFailed, "the database or cache didn't start", err)
	}
	if err := in.Stack.Up(ctx, version); err != nil {
		return failure.Wrap(failure.StartFailed, "Fleetbase didn't start", err)
	}
	return nil
}

func (in *Installer) database(ctx context.Context, j *journal.Journal) error {
	if in.Opts.FromBackup != "" {
		if err := in.restore(ctx, j.Values["version"]); err != nil {
			return err
		}
	}
	if _, err := in.Stack.Compose(ctx, j.Values["version"], "exec", "-T", "application", "./deploy.sh"); err != nil {
		return failure.Wrap(failure.DeployFailed, "setting up the database failed", err)
	}
	if in.Opts.Config.Admin != nil && in.Opts.FromBackup == "" {
		if err := in.createAdmin(ctx, j.Values["version"]); err != nil {
			return err
		}
		in.registerRouting(ctx, j.Values["version"])
	}
	return nil
}

// registerRouting gets this install its free Fleetbase Hosted Routing key (Valhalla routing and VROOM
// optimization), registered to the first account's email, the same as ticking it during Fleetbase's
// own onboarding. It never fails the install: Fleetbase works without it, and an admin can register
// later in Admin → Fleet-Ops → Routing or with `php artisan routing:register`. Registering again is
// safe, since Fleetbase skips an install that already has its key.
func (in *Installer) registerRouting(ctx context.Context, version string) {
	c := in.Opts.Config
	if c.Maps.OwnRouting() || c.Admin == nil {
		return
	}
	res, err := in.Stack.Compose(ctx, version, "exec", "-T", "application", "php", "artisan", "routing:register",
		"--no-interaction", "--email="+c.Admin.Email, "--domain=https://"+c.Domain.Console)
	if err != nil {
		said := lastLines(res.Stdout+"\n"+res.Stderr, 2)
		if said == "" {
			said = err.Error()
		}
		in.Events.Logf(StepDatabase, "couldn't get the free hosted routing key (%s); an admin can register later in Admin → Fleet-Ops → Routing", said)
		return
	}
	in.Events.Logf(StepDatabase, "registered for Fleetbase Hosted Routing as %s; confirm the email Fleetbase sends to turn on route optimization", c.Admin.Email)
}

const adminFix = "Check the first account's name, email and organization, and the email settings, then retry. Or take the first account out of the settings and create it on the sign-up page."

// checkAdmin keeps the first account's password with the other provided secrets until the account
// exists, and stops a first account nobody could sign in to before anything is installed.
func (in *Installer) checkAdmin() error {
	if in.Opts.AdminPassword != "" {
		if err := in.Stack.SetProvided(stack.Secrets{"admin_password": in.Opts.AdminPassword}); err != nil {
			return err
		}
	}
	if in.Opts.Config.Admin == nil || in.Opts.FromBackup != "" {
		return nil
	}
	p, err := in.Stack.Provided()
	if err != nil {
		return err
	}
	if pw := p["admin_password"]; pw != "" {
		if err := config.ValidAdminPassword(pw); err != nil {
			return failure.New(failure.AdminCreate, "the first account's password won't be accepted: "+err.Error()).WithFix("Choose a stronger password, then start the install again.")
		}
		return nil
	}
	if in.Opts.Config.Email.Mode == "none" {
		return failure.New(failure.AdminCreate, "the first account has no password, and email isn't set up to send a link to set one").
			WithFix("Give the first account a password, or set up email, then start the install again.")
	}
	return nil
}

// createAdmin makes the first organization and its administrator. The password goes on stdin, and is
// forgotten once the account exists. With email set up, the administrator gets a sign-in link, or a
// link to set their password when none was given. Retrying is safe: the same admin counts as done.
func (in *Installer) createAdmin(ctx context.Context, version string) error {
	a := in.Opts.Config.Admin
	p, err := in.Stack.Provided()
	if err != nil {
		return err
	}
	args := []string{"exec", "-T", "application", "php", "artisan", "fleetbase:create-admin", "--no-interaction",
		"--name=" + a.Name, "--email=" + a.Email, "--organization=" + a.Organization}
	var stdin io.Reader
	if pw := p["admin_password"]; pw != "" {
		args = append(args, "--password-stdin")
		stdin = strings.NewReader(pw + "\n")
	}
	if in.Opts.Config.Email.Mode != "none" {
		args = append(args, "--notify")
	}
	if tz := in.Opts.Config.Backups.Timezone; tz != "" {
		args = append(args, "--timezone="+tz)
	}
	res, err := in.Stack.ComposeIn(ctx, version, stdin, args...)
	if err != nil {
		out := res.Stdout + "\n" + res.Stderr
		if strings.Contains(out+err.Error(), "is not defined") {
			return failure.Wrap(failure.AdminCreate, "this Fleetbase version can't create the first account during the install", err).
				WithFix("Install v0.9.6 or newer, or take the first account out of the settings and create it on the sign-up page.")
		}
		msg := "couldn't create the first account"
		if said := lastLines(out, 3); said != "" {
			msg += ": " + said
		}
		return failure.Wrap(failure.AdminCreate, msg, err).WithFix(adminFix)
	}
	in.Events.Logf(StepDatabase, "created %s as the administrator of %s", a.Email, a.Organization)
	return in.Stack.ForgetProvided("admin_password")
}

// lastLines is the end of a command's output, for a failure message.
func lastLines(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " ")
}

func (in *Installer) certificate(ctx context.Context) error {
	return verify.WaitForCertificate(ctx, in.Opts.Config, in.CertTimeout, 10*time.Second)
}

func (in *Installer) test(ctx context.Context, j *journal.Journal) error {
	if err := in.Verify(ctx, in.Opts.Config, j.Values["version"]); err != nil {
		_ = in.Stack.Maintenance(true)
		return err
	}
	if err := in.Stack.Maintenance(false); err != nil {
		return err
	}
	if systemd.Available() && in.Opts.Bin != "" {
		if err := systemd.Install(ctx, in.Run, in.Opts.Bin, in.Opts.Home, in.Opts.Config); err != nil {
			return failure.Wrap(failure.Internal, "couldn't set up the background services", err)
		}
	}
	return nil
}

// Preflight runs P01's checks for this install.
func Preflight(ctx context.Context, run sys.Runner, home string, c *config.Config) preflight.Report {
	o := preflight.Options{Ports: []int{80, 443}}
	if c != nil {
		o.Ports = []int{c.Domain.HTTPPort, c.Domain.HTTPSPort}
		o.Domains = []string{c.Domain.Console, c.Domain.API}
	}
	return preflight.Evaluate(preflight.Gather(ctx, run, home, o), o)
}

func (in *Installer) restore(ctx context.Context, version string) error {
	meta, err := backup.ReadFolder(in.Opts.FromBackup)
	if err != nil {
		return err
	}
	m := &backup.Manager{Stack: in.Stack, Config: in.Opts.Config, Events: in.Events}
	if err := m.RestoreDatabases(ctx, version, in.Opts.FromBackup, meta); err != nil {
		return err
	}
	if err := m.RestoreFiles(in.Opts.FromBackup); err != nil {
		return err
	}
	// The API is running: install the extensions the backup lists.
	return in.Stack.SyncExtensions(ctx, version, true)
}
