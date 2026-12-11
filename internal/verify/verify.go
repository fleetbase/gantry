// Package verify proves a running stack works, beyond its pages answering: a real job through the
// queue, the scheduler, a socket connection and the maintenance page. Install and upgrade both
// finish with it. It's the same set of checks as deploy/production/verify.sh.
package verify

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/stack"
)

// Verifier checks one server.
type Verifier struct {
	Stack   *stack.Stack
	Config  config.Config
	Version string
	Events  *events.Stream
	// Wait between retries. Tests shorten it.
	Wait time.Duration
}

func fail(what string, err error) error {
	return failure.Wrap(failure.VerifyFailed, what, err)
}

func (v *Verifier) wait() time.Duration {
	if v.Wait == 0 {
		return 5 * time.Second
	}
	return v.Wait
}

// skipVerify is for certificates this machine may not trust: Caddy's internal CA, or a customer's own or internal
// CA. These checks talk to the proxy on this machine, so nothing crosses a network. An automatic certificate has
// public roots, and is really checked.
func skipVerify(c config.Config) bool { return c.Domain.TLS != "auto" }

// Client reaches the proxy on this machine whatever DNS says, as a browser on the internet would.
func Client(c config.Config) *http.Client {
	port := strconv.Itoa(c.Domain.HTTPSPort)
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: skipVerify(c)},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, "127.0.0.1:"+port)
			},
		},
	}
}

func baseURL(c config.Config, host string) string {
	return "https://" + host + ":" + strconv.Itoa(c.Domain.HTTPSPort)
}

func get(ctx context.Context, client *http.Client, url string) (int, string, error) {
	return getUpTo(ctx, client, url, 1<<20)
}

// getUpTo is get for a larger body, such as the console's script.
func getUpTo(ctx context.Context, client *http.Client, url string, limit int64) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, limit))
	return res.StatusCode, string(b), err
}

func (v *Verifier) retry(ctx context.Context, tries int, what string, f func() error) error {
	var err error
	for i := 0; i < tries; i++ {
		if err = f(); err == nil {
			v.pass(what)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(v.wait()):
		}
	}
	return fail(what, err)
}

func (v *Verifier) pass(what string) {
	if v.Events != nil {
		v.Events.Logf("test", "%s", what)
	}
}

func (v *Verifier) exec(ctx context.Context, service string, args ...string) (string, error) {
	res, err := v.Stack.Compose(ctx, v.Version, append([]string{"exec", "-T", service}, args...)...)
	return res.Stdout, err
}

// Run does every check, including opening and closing the maintenance page, and leaves the page in
// the state it found it. It stops at the first failure.
func (v *Verifier) Run(ctx context.Context) error {
	wasOn := v.Stack.InMaintenance()
	if err := v.Stack.Maintenance(false); err != nil {
		return err
	}
	defer func() {
		if wasOn {
			_ = v.Stack.Maintenance(true)
		}
	}()
	if err := v.Checks(ctx); err != nil {
		return err
	}
	return v.maintenance(ctx)
}

// Checks is everything except the maintenance page, with the site open.
func (v *Verifier) Checks(ctx context.Context) error {
	c := v.Config
	client := Client(c)
	api, console := baseURL(c, c.Domain.API), baseURL(c, c.Domain.Console)

	if err := v.retry(ctx, 36, "API answers /health through the proxy, over HTTPS", func() error {
		code, body, err := get(ctx, client, api+"/health")
		if err != nil {
			return err
		}
		if code != 200 || !strings.Contains(body, `"status"`) {
			return fmt.Errorf("/health returned %d", code)
		}
		return nil
	}); err != nil {
		return err
	}

	_, body, err := get(ctx, client, api+"/")
	if err != nil || !strings.Contains(body, `"version"`) {
		return fail("GET / reports a version", err)
	}
	v.pass("API reports its version")

	_, body, err = get(ctx, client, console+"/")
	if err != nil || !strings.Contains(strings.ToLower(body), "<html") {
		return fail("console serves its page", err)
	}
	v.pass("Console serves its page")

	if err := consoleBuiltFor(ctx, client, console, body, c.Domain.API); err != nil {
		return fail("console was built for https://"+c.Domain.API, err)
	}
	v.pass("Console was built for the API address")

	if err := v.Migrations(ctx); err != nil {
		return err
	}
	if err := v.queueJob(ctx); err != nil {
		return err
	}
	if _, err := v.exec(ctx, "scheduler", "php", "artisan", "migrate:status"); err != nil {
		return fail("scheduler reaches the database", err)
	}
	v.pass("Scheduler reaches the database")

	if err := v.retry(ctx, 24, "Scheduler runs its schedule", func() error {
		res, err := v.Stack.Compose(ctx, v.Version, "logs", "--no-log-prefix", "scheduler")
		if err != nil {
			return err
		}
		if !regexp.MustCompile(`No scheduled commands|Running \[`).MatchString(res.Stdout) {
			return fmt.Errorf("no sign of a scheduler run yet")
		}
		return nil
	}); err != nil {
		return err
	}

	if err := v.socket(ctx); err != nil {
		return err
	}
	v.pass("Socket accepts a connection through the proxy")

	res, err := v.Stack.Compose(ctx, v.Version, "ps", "--format", "{{.Service}} {{.Ports}}")
	if err != nil {
		return fail("list containers", err)
	}
	if bad := PublishedByNonProxy(res.Stdout); bad != "" {
		return fail("only the proxy publishes ports", fmt.Errorf("%s", bad))
	}
	v.pass("Only the proxy publishes ports")
	return nil
}

// Closed checks the stack from inside while the maintenance page is still up, so nobody reaches an
// untested release. An upgrade runs this before it reopens, then Public after.
func (v *Verifier) Closed(ctx context.Context) error {
	if err := v.retry(ctx, 36, "API answers /health", func() error {
		_, err := v.exec(ctx, "application", "php", "-r", "exit(@file_get_contents('http://127.0.0.1:8000/health') === false ? 1 : 0);")
		return err
	}); err != nil {
		return err
	}
	out, err := v.exec(ctx, "application", "php", "-r", "echo @file_get_contents('http://127.0.0.1:8000/');")
	if err != nil || !strings.Contains(out, `"version"`) {
		return fail("GET / reports a version", err)
	}
	v.pass("API reports its version")
	out, err = v.exec(ctx, "proxy", "wget", "-qO-", "http://console:4200/")
	if err != nil || !strings.Contains(strings.ToLower(out), "<html") {
		return fail("console serves its page", err)
	}
	v.pass("Console serves its page")
	if err := v.Migrations(ctx); err != nil {
		return err
	}
	if err := v.queueJob(ctx); err != nil {
		return err
	}
	if _, err := v.exec(ctx, "scheduler", "php", "artisan", "migrate:status"); err != nil {
		return fail("scheduler reaches the database", err)
	}
	v.pass("Scheduler reaches the database")
	return nil
}

// Public checks what a customer reaches, once the flag is off.
func (v *Verifier) Public(ctx context.Context) error {
	c := v.Config
	client := Client(c)
	if err := v.retry(ctx, 12, "API answers through the proxy, over HTTPS", func() error {
		code, _, err := get(ctx, client, baseURL(c, c.Domain.API)+"/health")
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("/health returned %d", code)
		}
		return nil
	}); err != nil {
		return err
	}
	console := baseURL(c, c.Domain.Console)
	_, page, err := get(ctx, client, console+"/")
	if err == nil {
		err = consoleBuiltFor(ctx, client, console, page, c.Domain.API)
	}
	if err != nil {
		return fail("console was built for https://"+c.Domain.API, err)
	}
	v.pass("Console was built for the API address")
	if err := v.socket(ctx); err != nil {
		return err
	}
	v.pass("Socket accepts a connection through the proxy")
	return nil
}

var consoleScript = regexp.MustCompile(`/assets/@fleetbase/console-[0-9a-f]+\.js`)

// consoleBuiltFor checks that the console's own script names the API. A production console takes its
// API address at build time, so a console built for another address calls the wrong host.
func consoleBuiltFor(ctx context.Context, client *http.Client, console, page, apiDomain string) error {
	script := consoleScript.FindString(page)
	if script == "" {
		return errors.New("the console page doesn't load its script")
	}
	_, body, err := getUpTo(ctx, client, console+script, 64<<20)
	if err != nil {
		return err
	}
	if !strings.Contains(body, "https://"+apiDomain) {
		return errors.New("the console's script doesn't name https://" + apiDomain)
	}
	return nil
}

// PublishedByNonProxy finds a service other than the proxy with a host port.
func PublishedByNonProxy(ps string) string {
	for _, line := range strings.Split(ps, "\n") {
		if strings.Contains(line, "->") && !strings.HasPrefix(line, "proxy ") {
			return line
		}
	}
	return ""
}

// Migrations checks that some have run and none are pending. Exported for upgrades.
func (v *Verifier) Migrations(ctx context.Context) error {
	out, err := v.exec(ctx, "application", "php", "artisan", "migrate:status")
	if err != nil {
		return fail("read migration status", err)
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "pending") {
		return fail("no pending migrations", nil)
	}
	if !strings.Contains(lower, "ran") && !strings.Contains(lower, "yes") {
		return fail("migrations have run", nil)
	}
	v.pass("Migrations have run, none pending")
	return nil
}

// queueJob sets a cache key, then queues a command that removes it. The key going away means a
// worker took the job. It has to be a real job class: a closure from tinker can't be serialized.
func (v *Verifier) queueJob(ctx context.Context) error {
	marker := "gantry-verify-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	out, err := v.exec(ctx, "application", "php", "artisan", "tinker", "--execute",
		fmt.Sprintf(`cache()->put('%s', 'waiting', 600); Illuminate\Support\Facades\Artisan::queue('cache:forget', ['key' => '%s']); echo 'queued:'.cache()->get('%s');`, marker, marker, marker))
	if err != nil || !strings.Contains(out, "queued:waiting") {
		return fail("dispatch a job", err)
	}
	return v.retry(ctx, 12, "A job ran through the queue worker", func() error {
		out, err := v.exec(ctx, "application", "php", "artisan", "tinker", "--execute",
			fmt.Sprintf(`echo 'value:'.cache()->get('%s').':end';`, marker))
		if err != nil {
			return err
		}
		if !strings.Contains(out, "value::end") {
			return fmt.Errorf("the job hasn't run yet")
		}
		return nil
	})
}

// socket asks for a WebSocket upgrade by hand. The connection stays open after a 101, which an
// ordinary HTTP client would wait on.
func (v *Verifier) socket(ctx context.Context) error {
	c := v.Config
	return v.retry(ctx, 6, "Socket upgrade", func() error {
		d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: c.Domain.API, InsecureSkipVerify: skipVerify(c)}}
		conn, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(c.Domain.HTTPSPort))
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		fmt.Fprintf(conn, "GET /socketcluster/ HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nOrigin: https://%s:%d\r\n\r\n", c.Domain.API, c.Domain.Console, c.Domain.HTTPSPort)
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.Contains(line, " 101 ") {
			return fmt.Errorf("socket answered: %s", strings.TrimSpace(line))
		}
		return nil
	})
}

// maintenance checks the flag closes both hostnames and that removing it reopens them.
func (v *Verifier) maintenance(ctx context.Context) error {
	c := v.Config
	client := Client(c)
	if err := v.Stack.Maintenance(true); err != nil {
		return err
	}
	consoleCode, page, err1 := get(ctx, client, baseURL(c, c.Domain.Console)+"/")
	apiCode, _, err2 := get(ctx, client, baseURL(c, c.Domain.API)+"/health")
	if err := v.Stack.Maintenance(false); err != nil {
		return err
	}
	if err1 != nil || err2 != nil {
		return fail("maintenance page", firstErr(err1, err2))
	}
	if consoleCode != 503 || apiCode != 503 || !strings.Contains(page, "closed for maintenance") {
		return fail(fmt.Sprintf("maintenance closes the site (console %d, API %d)", consoleCode, apiCode), nil)
	}
	return v.retry(ctx, 6, "Maintenance page opens and closes", func() error {
		code, _, err := get(ctx, client, baseURL(c, c.Domain.API)+"/health")
		if err != nil {
			return err
		}
		if code != 200 {
			return fmt.Errorf("site didn't reopen: %d", code)
		}
		return nil
	})
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// WaitForCertificate waits until the proxy serves a certificate a browser would accept.
func WaitForCertificate(ctx context.Context, c config.Config, timeout, every time.Duration) error {
	if c.Domain.TLS == "internal" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	skip := skipVerify(c)
	var last error
	for time.Now().Before(deadline) {
		last = nil
		for _, host := range []string{c.Domain.Console, c.Domain.API} {
			d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{ServerName: host, InsecureSkipVerify: skip}}
			conn, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(c.Domain.HTTPSPort))
			if err != nil {
				last = err
				break
			}
			conn.Close()
		}
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
	if c.Domain.TLS == "own" {
		return failure.Wrap(failure.CertificateFailed, "the proxy couldn't use your certificate", last).WithFix("Check that fullchain.pem and privkey.pem in the certs folder match each other and cover both addresses.")
	}
	return failure.Wrap(failure.CertificateFailed, "couldn't get a certificate", last).WithFix(fmt.Sprintf("Check that port 80 is open to the internet, on your server and in your provider's firewall, and that %s and %s point to this server.", c.Domain.Console, c.Domain.API))
}

// CertificateExpiry reads when the proxy's certificate runs out, for the health report.
func CertificateExpiry(ctx context.Context, c config.Config) (time.Time, error) {
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{ServerName: c.Domain.Console, InsecureSkipVerify: true}}
	conn, err := d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(c.Domain.HTTPSPort))
	if err != nil {
		return time.Time{}, err
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return time.Time{}, fmt.Errorf("no certificate")
	}
	return certs[0].NotAfter, nil
}

// OwnCertificatePresent checks the files F01's own-certificate option asks for.
func OwnCertificatePresent(home string) error {
	for _, f := range []string{"fullchain.pem", "privkey.pem"} {
		if _, err := os.Stat(filepath.Join(home, "certs", f)); err != nil {
			return failure.New(failure.CertificateFailed, "certs/"+f+" is missing").WithFix("Copy fullchain.pem and privkey.pem to " + filepath.Join(home, "certs") + ", then retry.")
		}
	}
	return nil
}
