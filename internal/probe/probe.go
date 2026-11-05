// Package probe runs the tests behind F02 to F04 and F01's DNS check, from the server itself, using
// the customer's sealed values. Results carry a message and a code, never the values.
package probe

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/failure"
)

// DatabaseResult is what F02 shows on success.
type DatabaseResult struct {
	Version string `json:"version"`
	Empty   bool   `json:"empty"`
}

// Database connects as the install will, then checks the version, that the user can create tables,
// that it's empty, and the MySQL 8.4 setting Fleetbase's migrations need.
func Database(ctx context.Context, c config.Database, password string) (DatabaseResult, error) {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.DBName = c.User, password, "tcp", c.Name
	cfg.Addr = net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	cfg.Timeout = 8 * time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return DatabaseResult{}, failure.Wrap(failure.DatabaseUnreached, "can't set up the connection", err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		var my *mysql.MySQLError
		if errors.As(err, &my) {
			return DatabaseResult{}, failure.New(failure.DatabaseAuth, fmt.Sprintf("%s refused the login (MySQL error %d)", c.Host, my.Number)).WithFix("Check the user, password and database name.")
		}
		return DatabaseResult{}, failure.New(failure.DatabaseUnreached, fmt.Sprintf("can't reach %s on port %d", c.Host, c.Port)).WithFix("Allow connections from this server in your database's firewall.")
	}
	var res DatabaseResult
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&res.Version); err != nil {
		return res, failure.Wrap(failure.DatabaseAuth, "can't read the version", err)
	}
	if strings.HasPrefix(res.Version, "8.4") || strings.HasPrefix(res.Version, "9.") {
		var restrict sql.NullString
		// The variable doesn't exist on every build, which means it isn't enforced.
		if err := db.QueryRowContext(ctx, "SELECT @@global.restrict_fk_on_non_standard_key").Scan(&restrict); err == nil && RestrictsForeignKeys(restrict.String) {
			return res, failure.New(failure.DatabaseFKSetting, "this database has restrict_fk_on_non_standard_key turned on, and Fleetbase's setup can't finish with it").WithFix("Set restrict_fk_on_non_standard_key to OFF on this database, then test again.")
		}
	}
	var tables int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()").Scan(&tables); err != nil {
		return res, failure.Wrap(failure.DatabaseAuth, "can't read the database", err)
	}
	res.Empty = tables == 0
	if !res.Empty {
		return res, failure.New(failure.DatabaseNotEmpty, fmt.Sprintf("the database already has %d tables", tables)).WithFix("Use an empty database, so nothing of yours gets overwritten.")
	}
	const table = "gantry_connection_test"
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id INT)"); err != nil {
		return res, failure.Wrap(failure.DatabaseAuth, "this user can't create tables", err).WithFix("Grant this user full rights on the database.")
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE "+table); err != nil {
		return res, failure.Wrap(failure.DatabaseAuth, "this user can't drop tables", err).WithFix("Grant this user full rights on the database.")
	}
	return res, nil
}

// RestrictsForeignKeys reads MySQL's value for the setting, which comes back as 1 or ON.
func RestrictsForeignKeys(v string) bool {
	return v == "1" || strings.EqualFold(v, "ON")
}

// S3Config is an S3-compatible bucket.
type S3Config struct {
	Bucket, Region, Endpoint, AccessKey, SecretKey string
}

// NewS3 makes a client. An empty endpoint means AWS.
func NewS3(c S3Config) (*minio.Client, error) {
	host, secure := "s3.amazonaws.com", true
	if c.Region != "" {
		host = "s3." + c.Region + ".amazonaws.com"
	}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("endpoint must be a full address, like https://s3.example.com")
		}
		host, secure = u.Host, u.Scheme == "https"
	}
	return minio.New(host, &minio.Options{
		Creds:  credentials.NewStaticV4(c.AccessKey, c.SecretKey, ""),
		Secure: secure,
		Region: c.Region,
	})
}

// Storage writes, reads and deletes a test file: what F03 says it does.
func Storage(ctx context.Context, c S3Config) error {
	fail := func(what string, err error) error {
		return failure.Wrap(failure.StorageFailed, what, err).WithFix("Check the bucket name, region and that the keys can read, write and delete in it.")
	}
	client, err := NewS3(c)
	if err != nil {
		return fail("can't use these storage settings", err)
	}
	key := "gantry-connection-test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	body := []byte("Fleetbase connection test. Safe to delete.")
	if _, err := client.PutObject(ctx, c.Bucket, key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{}); err != nil {
		return fail("couldn't write a test file", err)
	}
	obj, err := client.GetObject(ctx, c.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return fail("couldn't read the test file", err)
	}
	defer obj.Close()
	got, err := io.ReadAll(obj)
	if err != nil || !bytes.Equal(got, body) {
		return fail("the test file didn't read back the same", err)
	}
	if err := client.RemoveObject(ctx, c.Bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fail("couldn't delete the test file", err)
	}
	return nil
}

// SMTP sends the test message F04 offers.
func SMTP(ctx context.Context, c config.Email, password, to string) error {
	if strings.ContainsAny(to, "\r\n") || strings.ContainsAny(c.From, "\r\n") {
		return failure.New(failure.SMTPFailed, "an address has a line break")
	}
	fail := func(what string, err error) error {
		return failure.Wrap(failure.SMTPFailed, what, err).WithFix("Check the mail server, port, user and password, and that your server can make outbound connections on this port.")
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	d := net.Dialer{Timeout: 10 * time.Second}
	if _, err := d.DialContext(ctx, "tcp", addr); err != nil {
		return fail("can't reach the mail server", err)
	}
	var auth smtp.Auth
	if c.User != "" {
		auth = smtp.PlainAuth("", c.User, password, c.Host)
	}
	msg := "From: " + c.From + "\r\nTo: " + to + "\r\nSubject: Fleetbase test email\r\n\r\nThis is a test from your Fleetbase server. Email is working.\r\n"
	if err := smtp.SendMail(addr, auth, c.From, []string{to}, []byte(msg)); err != nil {
		return fail("the mail server didn't accept the message", err)
	}
	return nil
}

// DNS checks a name resolves to one of the server's addresses.
func DNS(ctx context.Context, name string, serverIPs []string) error {
	ips, err := net.DefaultResolver.LookupHost(ctx, name)
	if err != nil || len(ips) == 0 {
		return failure.New(failure.DNSNotPointing, name+" doesn't resolve yet").WithFix("Add an A record pointing at this server. Changes can take a few minutes.")
	}
	for _, ip := range ips {
		for _, s := range serverIPs {
			if ip == s {
				return nil
			}
		}
	}
	return failure.New(failure.DNSNotPointing, fmt.Sprintf("%s points to %s, not this server", name, strings.Join(ips, ", "))).WithFix("Point the A record at " + strings.Join(serverIPs, " or ") + ".")
}
