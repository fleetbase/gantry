// Command gantry installs, upgrades and looks after Fleetbase on one server. Every command works with
// no hosted app.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/fleetbase/gantry/internal/agent"
	"github.com/fleetbase/gantry/internal/backup"
	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/engine"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/install"
	"github.com/fleetbase/gantry/internal/preflight"
	"github.com/fleetbase/gantry/internal/simulate"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/support"
	"github.com/fleetbase/gantry/internal/systemd"
	"github.com/fleetbase/gantry/internal/upgrade"
)

const usage = `gantry installs, upgrades and looks after Fleetbase on this server.

  gantry preflight                   check this server, changing nothing
  gantry install --domain NAME       install Fleetbase
  gantry install --retry             carry on from the step that failed
  gantry status                      version, services, disk, memory, certificate, last backup
  gantry upgrade [--to V] [--check]  upgrade, or only check that you could
  gantry rollback --confirm ADDRESS  go back to the version before the last upgrade
  gantry resume                      carry on a run a restart interrupted
  gantry backup [run|list]           make a backup, or list them
  gantry restore ID --confirm ADDRESS
  gantry support [--preview]         write a support bundle with secrets removed
  gantry agent enroll|run|disconnect|rotate|simulate
  gantry automation on|off           allow or refuse changes from the hosted app
  gantry setup-link                  print the link for creating the first account
  gantry self-update                 replace this program with the latest signed release
  gantry version

Add --json for the same events the agent sends. Add --home DIR if the server folder isn't /opt/fleetbase.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		var fe *failure.Error
		if errors.As(err, &fe) {
			fmt.Fprintf(os.Stderr, "\n%s\n", fe.Msg)
			if fe.Fix != "" {
				fmt.Fprintf(os.Stderr, "%s\n", fe.Fix)
			}
			if fe.Err != nil {
				fmt.Fprintf(os.Stderr, "Details: %v\n", fe.Err)
			}
		} else {
			fmt.Fprintf(os.Stderr, "\n%v\n", err)
		}
		os.Exit(1)
	}
}

type common struct {
	fs   *flag.FlagSet
	home *string
	json *bool
}

func flags(name string) common {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	return common{fs: fs, home: fs.String("home", config.DefaultHome, "server folder"), json: fs.Bool("json", false, "print events as JSON")}
}

func (c common) engine() *engine.Engine {
	ev := events.New("")
	if *c.json {
		ev.Add(events.NewJSONLines(os.Stdout))
	} else {
		ev.Add(events.Human{W: os.Stdout})
	}
	return engine.New(*c.home, ev)
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func run(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "preflight":
		return cmdPreflight(ctx, args)
	case "install":
		return cmdInstall(ctx, args)
	case "status":
		return cmdStatus(ctx, args)
	case "upgrade":
		return cmdUpgrade(ctx, args)
	case "rollback":
		c := flags(cmd)
		confirm := c.fs.String("confirm", "", "this install's address")
		c.fs.Parse(args)
		return c.engine().Rollback(ctx, *confirm)
	case "resume":
		c := flags(cmd)
		c.fs.Parse(args)
		return c.engine().Resume(ctx)
	case "backup":
		return cmdBackup(ctx, args)
	case "restore":
		return cmdRestore(ctx, args)
	case "support":
		return cmdSupport(ctx, args)
	case "agent":
		return cmdAgent(ctx, args)
	case "automation":
		return cmdAutomation(args)
	case "setup-link":
		c := flags(cmd)
		c.fs.Parse(args)
		link, err := c.engine().SetupLink()
		if err != nil {
			return err
		}
		fmt.Println(link)
		return nil
	case "self-update":
		c := flags(cmd)
		c.fs.Parse(args)
		return c.engine().SelfUpdate(ctx)
	case "version":
		fmt.Println(engine.Version)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", cmd)
}

func cmdPreflight(ctx context.Context, args []string) error {
	c := flags("preflight")
	c.fs.Parse(args)
	r := c.engine().Preflight(ctx)
	if *c.json {
		return printJSON(r)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, chk := range r.Checks {
		fmt.Fprintf(w, "%s\t%s\n", strings.ToUpper(string(chk.Status)), chk.Message)
		if chk.Fix != "" && chk.Status != preflight.Pass {
			fmt.Fprintf(w, "\t%s\n", chk.Fix)
		}
	}
	w.Flush()
	if r.Blocked() {
		return errors.New("Fix the blocked items, then run this again. Nothing has been changed on your server.")
	}
	return nil
}

func cmdInstall(ctx context.Context, args []string) error {
	c := flags("install")
	domain := c.fs.String("domain", "", "console address, like fleet.example.com")
	apiDomain := c.fs.String("api-domain", "", "API address (default api.<domain>)")
	version := c.fs.String("version", "", "version (default the latest release)")
	tls := c.fs.String("tls", "auto", "auto, own or internal")
	httpPort := c.fs.Int("http-port", 80, "host port for HTTP")
	httpsPort := c.fs.Int("https-port", 443, "host port for HTTPS")
	telemetry := c.fs.Bool("telemetry", false, "send usage statistics")
	configFile := c.fs.String("config", "", "a config.yml to use instead of these flags")
	sealed := c.fs.String("sealed", "", "sealed secrets from the setup screens")
	retry := c.fs.Bool("retry", false, "carry on from the step that failed")
	skip := c.fs.Bool("skip-preflight", false, "don't run preflight first")
	fromBackup := c.fs.String("from-backup", "", "a backup folder to restore on this new server")
	devStack := c.fs.String("dev-stack", "", "use a local stack folder, unsigned: development and CI only")
	devAPI := c.fs.String("dev-api-image", "", "API image for --dev-stack")
	devConsole := c.fs.String("dev-console-image", "", "console image for --dev-stack")
	devSocket := c.fs.String("dev-socket-image", "", "socket image for --dev-stack")
	var admin adminInput
	c.fs.StringVar(&admin.name, "admin-name", "", "first account: your full name (asked at a terminal when left out)")
	c.fs.StringVar(&admin.email, "admin-email", "", "first account: the email you sign in with")
	c.fs.StringVar(&admin.organization, "organization", "", "first account: your organization's name")
	c.fs.BoolVar(&admin.passwordStdin, "admin-password-stdin", false, "first account: read its password from standard input")
	c.fs.BoolVar(&admin.skip, "no-admin", false, "don't create the first account: the first person to open Fleetbase signs up")
	c.fs.Parse(args)
	e := c.engine()

	var link string
	var err error
	if *retry {
		link, err = e.RetryInstall(ctx)
	} else {
		cfg := config.Defaults(*domain)
		if *configFile != "" {
			if cfg, err = loadConfigFile(*configFile); err != nil {
				return err
			}
		} else {
			if *domain == "" {
				return errors.New("--domain is required")
			}
			if *apiDomain != "" {
				cfg.Domain.API = *apiDomain
			}
			cfg.Domain.TLS = *tls
			cfg.Domain.HTTPPort, cfg.Domain.HTTPSPort = *httpPort, *httpsPort
			cfg.Telemetry.Enabled = *telemetry
		}
		var adminPassword string
		if *fromBackup == "" && cfg.Admin == nil {
			if cfg.Admin, adminPassword, err = firstAdmin(admin, cfg.Email.Mode != "none", isTerminal(), terminalPrompter()); err != nil {
				return err
			}
		}
		if err := cfg.Validate(); err != nil {
			return err
		}
		if !*skip {
			if err := installPreflight(ctx, e, cfg); err != nil {
				return err
			}
		}
		opts := install.Options{Config: cfg, Version: *version, Sealed: *sealed, FromBackup: *fromBackup, AdminPassword: adminPassword}
		if *fromBackup != "" {
			if _, err := backup.ReadFolder(*fromBackup); err != nil {
				return err
			}
		}
		if *devStack != "" {
			opts.StackFS = os.DirFS(*devStack)
			opts.DevImages = stack.Images{API: *devAPI, Console: *devConsole, Socket: *devSocket}
		}
		link, err = e.Install(ctx, opts)
	}
	if err != nil {
		return err
	}
	if strings.HasSuffix(link, "/onboard") {
		fmt.Printf("\nCreate your account: %s\nThe first person to open that page becomes the administrator, so do it now.", link)
	} else {
		fmt.Printf("\nSign in: %s", link)
	}
	fmt.Printf("\nKeep %s safe: it holds your keys, and backups leave it out on purpose.\n", filepath.Join(*c.home, "secrets"))
	return nil
}

func loadConfigFile(path string) (config.Config, error) {
	dir, err := os.MkdirTemp("", "gantry-config")
	if err != nil {
		return config.Config{}, err
	}
	defer os.RemoveAll(dir)
	b, err := os.ReadFile(path)
	if err != nil {
		return config.Config{}, err
	}
	if err := os.WriteFile(config.Path(dir), b, 0o600); err != nil {
		return config.Config{}, err
	}
	return config.Load(dir)
}

func installPreflight(ctx context.Context, e *engine.Engine, cfg config.Config) error {
	r := install.Preflight(ctx, e.Run, e.Home, &cfg)
	blocked := false
	for _, chk := range r.Checks {
		if chk.Status == preflight.Pass {
			continue
		}
		fmt.Printf("%s: %s\n", strings.ToUpper(string(chk.Status)), chk.Message)
		if chk.Fix != "" {
			fmt.Printf("  %s\n", chk.Fix)
		}
		blocked = blocked || chk.Status == preflight.Block
	}
	if blocked {
		return errors.New("Fix the blocked items, then run this again. Nothing has been changed on your server.")
	}
	return nil
}

func cmdStatus(ctx context.Context, args []string) error {
	c := flags("status")
	c.fs.Parse(args)
	r, err := c.engine().Status(ctx)
	if err != nil {
		return err
	}
	if *c.json {
		return printJSON(r)
	}
	fmt.Printf("Version       %s\nDisk free     %.1f GB\nMemory free   %.1f GB\n", r.Version, float64(r.DiskFreeBytes)/(1<<30), r.MemoryFreeGB)
	if r.CertExpires != nil {
		fmt.Printf("Certificate   expires %s\n", r.CertExpires.Format("2 Jan 2006"))
	}
	if r.LastBackup != nil {
		fmt.Printf("Last backup   %s, took %ds\n", r.LastBackup.Local().Format("2 Jan 2006 15:04"), r.LastBackupSecs)
	} else {
		fmt.Printf("Last backup   none yet\n")
	}
	if r.Maintenance {
		fmt.Printf("Site          closed (maintenance page)\n")
	}
	if r.Run != "" {
		fmt.Printf("Last run      %s: %s\n", r.Run, r.RunStatus)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w)
	for _, s := range r.Services {
		fmt.Fprintf(w, "%s\t%s\t%s\n", s.Name, s.State, s.Health)
	}
	return w.Flush()
}

func cmdUpgrade(ctx context.Context, args []string) error {
	c := flags("upgrade")
	to := c.fs.String("to", "", "version (default the latest release)")
	check := c.fs.Bool("check", false, "only check, changing nothing")
	ack := c.fs.String("ack", "", "comma-separated IDs of required steps you've read")
	devStack := c.fs.String("dev-stack", "", "use a local stack folder, unsigned: development and CI only")
	devAPI := c.fs.String("dev-api-image", "", "API image for --dev-stack")
	devConsole := c.fs.String("dev-console-image", "", "console image for --dev-stack")
	devSocket := c.fs.String("dev-socket-image", "", "socket image for --dev-stack")
	c.fs.Parse(args)
	e := c.engine()
	var acks []string
	if *ack != "" {
		acks = strings.Split(*ack, ",")
	}
	var src upgrade.Source
	var err error
	if *devStack != "" {
		if *to == "" {
			return errors.New("--dev-stack needs --to")
		}
		src = upgrade.Source{DevVersion: *to, DevFS: os.DirFS(*devStack), DevImages: stack.Images{API: *devAPI, Console: *devConsole, Socket: *devSocket}}
	} else if src, err = e.LoadRelease(ctx, *to); err != nil {
		return err
	}
	if *check {
		res, err := e.CheckUpgrade(ctx, src, acks)
		if *c.json {
			if perr := printJSON(res); perr != nil {
				return perr
			}
		} else if err == nil {
			fmt.Printf("%s to %s is good to go. Expect about %d minutes with the site closed.\n", res.From, res.To, res.DowntimeMinutes)
		}
		return err
	}
	return e.Upgrade(ctx, src, acks)
}

func cmdBackup(ctx context.Context, args []string) error {
	sub := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	c := flags("backup")
	c.fs.Parse(args)
	e := c.engine()
	switch sub {
	case "run":
		meta, err := e.Backup(ctx, "scheduled")
		if err != nil {
			return err
		}
		if *c.json {
			return printJSON(meta)
		}
		fmt.Printf("Backup %s finished: %.1f MB in %ds\n", meta.ID, float64(meta.Size())/(1<<20), meta.Seconds)
		return nil
	case "list":
		all, err := e.Backups(ctx)
		if err != nil {
			return err
		}
		if *c.json {
			return printJSON(all)
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, m := range all {
			fmt.Fprintf(w, "%s\t%s\t%s\t%.1f MB\n", m.ID, m.Version, m.Reason, float64(m.Size())/(1<<20))
		}
		return w.Flush()
	}
	return fmt.Errorf("unknown backup command %q", sub)
}

func cmdRestore(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: gantry restore ID --confirm ADDRESS")
	}
	id := args[0]
	c := flags("restore")
	confirm := c.fs.String("confirm", "", "this install's address")
	c.fs.Parse(args[1:])
	return c.engine().Restore(ctx, id, *confirm)
}

func cmdSupport(ctx context.Context, args []string) error {
	c := flags("support")
	preview := c.fs.Bool("preview", false, "print what's in the bundle, and write nothing")
	c.fs.Parse(args)
	items, err := c.engine().Support(ctx)
	if err != nil {
		return err
	}
	if *preview {
		for _, it := range items {
			fmt.Printf("===== %s =====\n%s\n", it.Name, it.Body)
		}
		return nil
	}
	path, err := support.Write(*c.home, items)
	if err != nil {
		return err
	}
	fmt.Println("Wrote", path)
	return nil
}

func cmdAutomation(args []string) error {
	if len(args) == 0 || (args[0] != "on" && args[0] != "off") {
		return errors.New("usage: gantry automation on|off")
	}
	c := flags("automation")
	c.fs.Parse(args[1:])
	if err := c.engine().SetAutomation(args[0] == "on"); err != nil {
		return err
	}
	fmt.Println("Changes from the hosted app are now", args[0])
	return nil
}

func cmdAgent(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gantry agent enroll|run|disconnect|rotate|simulate")
	}
	sub, args := args[0], args[1:]
	c := flags("agent " + sub)
	switch sub {
	case "enroll":
		token := c.fs.String("token", "", "one-time token from the setup screen")
		gateway := c.fs.String("gateway", "https://agent.gantry.fleetbase.io", "gateway address")
		c.fs.Parse(args)
		if *token == "" {
			return errors.New("--token is required")
		}
		s := &stack.Stack{Home: *c.home}
		if err := s.EnsureLayout(); err != nil {
			return err
		}
		seal, err := s.SealPublicKey()
		if err != nil {
			return err
		}
		id, err := agent.Enroll(ctx, *c.home, *gateway, *token, seal, preflight.PublicIP(ctx), engine.Version, &http.Client{Timeout: 30 * time.Second})
		if err != nil {
			return err
		}
		fmt.Println("Connected as", id.ID)
		if systemd.Available() {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			cfg := config.Defaults("placeholder.example.com")
			if loaded, err := config.Load(*c.home); err == nil {
				cfg = loaded
			}
			if err := systemd.Install(ctx, c.engine().Run, exe, *c.home, cfg); err != nil {
				return err
			}
			return systemd.EnableAgent(ctx, c.engine().Run)
		}
		return nil
	case "run":
		c.fs.Parse(args)
		spool, err := agent.OpenSpool(*c.home)
		if err != nil {
			return err
		}
		ev := events.New("", spool, events.Human{W: os.Stdout})
		return agent.Run(ctx, agent.Options{Home: *c.home, Events: ev, Spool: spool, Logger: log.Default()})
	case "disconnect":
		c.fs.Parse(args)
		if systemd.Available() {
			_ = systemd.DisableAgent(ctx, c.engine().Run)
		}
		if err := agent.Disconnect(*c.home); err != nil {
			return err
		}
		fmt.Println("Disconnected. Fleetbase keeps running, and every gantry command still works.")
		return nil
	case "rotate":
		c.fs.Parse(args)
		id, key, err := agent.LoadIdentity(*c.home)
		if err != nil {
			return err
		}
		return agent.Rotate(ctx, *c.home, &agent.Client{Gateway: id.Gateway, ID: id.ID, Key: key, HTTP: &http.Client{Timeout: 30 * time.Second}})
	case "simulate":
		return cmdSimulate(ctx, c, args)
	}
	return fmt.Errorf("unknown agent command %q", sub)
}

// cmdSimulate is gantry agent --simulate in the plan: a fake server for building and testing the
// hosted app. It enrolls with the real protocol and plays back fixtures.
func cmdSimulate(ctx context.Context, c common, args []string) error {
	token := c.fs.String("token", "", "one-time token")
	gateway := c.fs.String("gateway", "http://127.0.0.1:3102", "gateway address")
	scenario := c.fs.String("scenario", "", "action=fixture pairs, comma separated")
	step := c.fs.Duration("step", 400*time.Millisecond, "time between events")
	list := c.fs.Bool("list", false, "list the fixtures")
	dump := c.fs.String("dump", "", "print a fixture as JSON")
	c.fs.Parse(args)
	if *list {
		fmt.Println(strings.Join(simulate.Names(), "\n"))
		return nil
	}
	if *dump != "" {
		b, err := simulate.Dump(*dump)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	}
	if *token == "" {
		return errors.New("--token is required")
	}
	pairs := map[string]string{}
	if *scenario != "" {
		for _, p := range strings.Split(*scenario, ",") {
			k, v, ok := strings.Cut(p, "=")
			if !ok {
				return fmt.Errorf("%q isn't action=fixture", p)
			}
			pairs[k] = v
		}
	}
	sc, err := simulate.ParseScenario(pairs)
	if err != nil {
		return err
	}
	home, err := os.MkdirTemp("", "gantry-simulate")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	hc := &http.Client{Timeout: 60 * time.Second}
	// A real key, so the browser can really seal to it.
	seal, err := (&stack.Stack{Home: home}).SealPublicKey()
	if err != nil {
		return err
	}
	id, err := agent.Enroll(ctx, home, *gateway, *token, seal, "203.0.113.24", "simulated", hc)
	if err != nil {
		return err
	}
	_, key, err := agent.LoadIdentity(home)
	if err != nil {
		return err
	}
	spool, err := agent.OpenSpool(home)
	if err != nil {
		return err
	}
	fmt.Println("Simulating agent", id.ID)
	return simulate.Run(ctx, &agent.Client{Gateway: *gateway, ID: id.ID, Key: key, HTTP: hc}, spool, sc, *step)
}
