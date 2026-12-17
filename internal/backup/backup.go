// Package backup makes and restores backups: every Fleetbase database, uploaded files, config.yml and
// the installed extensions' list (data/extensions/composer.json and composer.lock),
// with a metadata file of versions, sizes and checksums. Secrets are left out, as I03 tells the
// customer, and uploads go straight from the server to the customer's bucket.
package backup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/minio/minio-go/v7"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/events"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/probe"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
)

// MySQLImage matches the bundled database, for a customer's own database too.
const MySQLImage = "mysql:8.4-oracle@sha256:a81d043930e51745522bd5c430961cf8286f0a23f0a9a2a6e0108f7ea71b0902"

// File is one file in a backup.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Meta is meta.json.
type Meta struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	Reason    string    `json:"reason"` // scheduled, manual, pre-upgrade
	Created   time.Time `json:"created"`
	Seconds   int       `json:"seconds"`
	Databases []string  `json:"databases"`
	Files     []File    `json:"files"`
	// Uploads in a bucket aren't copied, only noted.
	ExternalStorage string `json:"external_storage,omitempty"`
}

// Size is the total in bytes.
func (m Meta) Size() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// validID is what Run names backups. An ID also names a folder that gets deleted, and a bucket's metadata comes from
// whoever can write to that bucket, so nothing else is ever used as one.
var validID = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}$`)

// Manager makes and restores backups on one server.
type Manager struct {
	Stack  *stack.Stack
	Config config.Config
	Events *events.Stream
	Now    func() time.Time
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now().UTC()
}

func (m *Manager) logf(format string, args ...any) {
	if m.Events != nil {
		m.Events.Logf("backup", format, args...)
	}
}

func (m *Manager) localDir() string { return filepath.Join(m.Stack.Home, "backups") }

// Dump inside the database container, with the password read from its own environment. The script
// is fixed text, and database names only arrive as arguments, so a value can't become a command.
const bundledDump = `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysqldump -uroot --single-transaction --quick --routines --triggers --hex-blob --no-tablespaces --set-gtid-purged=OFF "$1"`
const bundledImport = `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot "$1"`
const bundledSQL = `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -uroot -N -e "$1"`

var dbName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func (m *Manager) dbSQL(ctx context.Context, version, q string) (string, error) {
	if m.Config.Database.Mode == "bundled" {
		res, err := m.Stack.Compose(ctx, version, "exec", "-T", "database", "sh", "-c", bundledSQL, "sh", q)
		return res.Stdout, err
	}
	var out strings.Builder
	_, err := m.externalMySQL(ctx, &out, nil, "mysql", "-N", "-e", q)
	return out.String(), err
}

// externalMySQL runs a client from a matching image against the customer's own database. The
// password goes in the environment, never in the arguments, so it can't show in a process list.
func (m *Manager) externalMySQL(ctx context.Context, w io.Writer, r io.Reader, tool string, args ...string) (sys.Result, error) {
	p, err := m.Stack.Provided()
	if err != nil {
		return sys.Result{}, err
	}
	c := m.Config.Database
	full := []string{"run", "--rm", "-i", "-e", "MYSQL_PWD", MySQLImage, tool, "-h", c.Host, "-P", fmt.Sprint(c.Port), "-u", c.User}
	full = append(full, args...)
	return m.Stack.Run.Run(ctx, sys.Cmd{Name: "docker", Args: full, Env: []string{"MYSQL_PWD=" + p["database_password"]}, Stdout: w, Stdin: r})
}

// Databases lists what to back up. deploy.sh creates more than the main database (sandbox, and
// extensions can add their own), so a bundled install takes every fleetbase_ database.
func (m *Manager) Databases(ctx context.Context, version string) ([]string, error) {
	name := "fleetbase"
	if m.Config.Database.Mode == "external" {
		name = m.Config.Database.Name
	}
	out, err := m.dbSQL(ctx, version, "SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	return filterDatabases(out, name), nil
}

func filterDatabases(out, name string) []string {
	var dbs []string
	for _, line := range strings.Split(out, "\n") {
		d := strings.TrimSpace(line)
		if dbName.MatchString(d) && (d == name || strings.HasPrefix(d, name+"_")) {
			dbs = append(dbs, d)
		}
	}
	sort.Strings(dbs)
	return dbs
}

func (m *Manager) dump(ctx context.Context, version, db string, w io.Writer) error {
	if m.Config.Database.Mode == "bundled" {
		res, err := m.Stack.ComposeOut(ctx, version, w, nil, "exec", "-T", "database", "sh", "-c", bundledDump, "sh", db)
		if err != nil {
			return fmt.Errorf("mysqldump %s: %w (%s)", db, err, strings.TrimSpace(res.Stderr))
		}
		return nil
	}
	_, err := m.externalMySQL(ctx, w, nil, "mysqldump", "--single-transaction", "--quick", "--routines", "--triggers", "--hex-blob", "--no-tablespaces", "--set-gtid-purged=OFF", db)
	return err
}

func sumFile(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return File{}, err
	}
	return File{Name: filepath.Base(path), Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

func writeZstd(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := zstd.NewWriter(f)
	if err != nil {
		return err
	}
	if err := write(z); err != nil {
		z.Close()
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return f.Sync()
}

// Run makes a backup. The folder only gets its final name once complete, so a crash can't leave
// something that looks restorable.
func (m *Manager) Run(ctx context.Context, version, reason string) (Meta, error) {
	start := m.now()
	// IDs are to the second, and a restore's safety backup can land in the same second as another.
	var id string
	for t := start; ; t = t.Add(time.Second) {
		id = t.Format("20060102-150405")
		if _, err := os.Stat(filepath.Join(m.localDir(), id)); os.IsNotExist(err) {
			break
		}
	}
	if err := os.MkdirAll(m.localDir(), 0o755); err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "can't create the backups folder", err)
	}
	dir := filepath.Join(m.localDir(), "."+id+".partial")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "can't create the backup folder", err)
	}
	defer os.RemoveAll(dir)

	meta := Meta{ID: id, Version: version, Reason: reason, Created: start}
	if m.Config.Storage.Mode == "s3" {
		meta.ExternalStorage = m.Config.Storage.Bucket
	}
	dbs, err := m.Databases(ctx, version)
	if err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "can't list the databases", err)
	}
	if len(dbs) == 0 {
		return Meta{}, failure.New(failure.BackupFailed, "found no Fleetbase database to back up")
	}
	meta.Databases = dbs
	for _, db := range dbs {
		name := "db-" + db + ".sql.zst"
		m.logf("dumping %s", db)
		if err := writeZstd(filepath.Join(dir, name), func(w io.Writer) error { return m.dump(ctx, version, db, w) }); err != nil {
			return Meta{}, failure.Wrap(failure.BackupFailed, "couldn't dump "+db, err)
		}
	}
	m.logf("packing files")
	if err := writeZstd(filepath.Join(dir, "files.tar.zst"), func(w io.Writer) error { return m.packFiles(w) }); err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "couldn't pack the uploaded files", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "can't read the backup folder", err)
	}
	for _, e := range entries {
		f, err := sumFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return Meta{}, failure.Wrap(failure.BackupFailed, "can't checksum "+e.Name(), err)
		}
		meta.Files = append(meta.Files, f)
	}
	meta.Seconds = int(m.now().Sub(start).Seconds())
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return Meta{}, err
	}
	if err := sys.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "can't write the metadata", err)
	}
	final := filepath.Join(m.localDir(), id)
	if err := os.Rename(dir, final); err != nil {
		return Meta{}, failure.Wrap(failure.BackupFailed, "can't finish the backup", err)
	}
	if m.Config.Backups.Mode == "s3" {
		if err := m.upload(ctx, final, meta); err != nil {
			return meta, failure.Wrap(failure.BackupFailed, "couldn't upload the backup", err).WithFix("Check the bucket and keys in your backup settings. A copy is still on this server.")
		}
		// A pre-upgrade backup stays here too: a rollback shouldn't wait on a download.
		if reason != "pre-upgrade" {
			if err := os.RemoveAll(final); err != nil {
				return meta, err
			}
		}
	}
	if err := m.Prune(ctx); err != nil {
		m.logf("couldn't remove old backups: %v", err)
	}
	return meta, nil
}

// packFiles tars uploaded files, config.yml and the installed extensions' list. Symlinks are skipped, so
// restoring can't be aimed outside the data folder. The extensions themselves (vendor/) aren't kept: the
// list and its lock install them again.
func (m *Manager) packFiles(w io.Writer) error {
	tw := tar.NewWriter(w)
	home := m.Stack.Home
	add := func(path, name string, info os.FileInfo) error {
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = name
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	}
	if info, err := os.Stat(config.Path(home)); err == nil {
		if err := add(config.Path(home), "config.yml", info); err != nil {
			return err
		}
	}
	for _, name := range extensionFiles {
		path := filepath.Join(home, "data", "extensions", name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			if err := add(path, "extensions/"+name, info); err != nil {
				return err
			}
		}
	}
	root := filepath.Join(home, "data", "storage")
	if err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		return add(path, filepath.ToSlash(filepath.Join("storage", rel)), info)
	}); err != nil {
		return err
	}
	return tw.Close()
}

func (m *Manager) s3() (*minio.Client, string, error) {
	p, err := m.Stack.Provided()
	if err != nil {
		return nil, "", err
	}
	b := m.Config.Backups
	c, err := probe.NewS3(probe.S3Config{Bucket: b.Bucket, Region: b.Region, Endpoint: b.Endpoint, AccessKey: p["backup_access_key"], SecretKey: p["backup_secret_key"]})
	return c, b.Bucket, err
}

func (m *Manager) upload(ctx context.Context, dir string, meta Meta) error {
	c, bucket, err := m.s3()
	if err != nil {
		return err
	}
	// Metadata goes last, so a backup with one is complete.
	names := []string{}
	for _, f := range meta.Files {
		names = append(names, f.Name)
	}
	names = append(names, "meta.json")
	for _, name := range names {
		if _, err := c.FPutObject(ctx, bucket, "fleetbase-backups/"+meta.ID+"/"+name, filepath.Join(dir, name), minio.PutObjectOptions{}); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// List returns every complete backup, newest first.
func (m *Manager) List(ctx context.Context) ([]Meta, error) {
	seen := map[string]Meta{}
	entries, err := os.ReadDir(m.localDir())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.localDir(), e.Name(), "meta.json"))
		if err != nil {
			continue
		}
		var meta Meta
		if json.Unmarshal(b, &meta) == nil && validID.MatchString(meta.ID) && meta.ID == e.Name() {
			seen[meta.ID] = meta
		}
	}
	if m.Config.Backups.Mode == "s3" {
		c, bucket, err := m.s3()
		if err != nil {
			return nil, err
		}
		for obj := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: "fleetbase-backups/", Recursive: true}) {
			if obj.Err != nil {
				return nil, obj.Err
			}
			if filepath.Base(obj.Key) != "meta.json" {
				continue
			}
			r, err := c.GetObject(ctx, bucket, obj.Key, minio.GetObjectOptions{})
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(io.LimitReader(r, 1<<20))
			r.Close()
			if err != nil {
				return nil, err
			}
			var meta Meta
			if json.Unmarshal(b, &meta) == nil && validID.MatchString(meta.ID) && meta.ID == filepath.Base(filepath.Dir(obj.Key)) {
				seen[meta.ID] = meta
			}
		}
	}
	out := make([]Meta, 0, len(seen))
	for _, meta := range seen {
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out, nil
}

// Prune removes backups past the retention period, always keeping the newest, so a server left
// alone for a long time doesn't end up with none.
func (m *Manager) Prune(ctx context.Context) error {
	all, err := m.List(ctx)
	if err != nil {
		return err
	}
	cutoff := m.now().Add(-time.Duration(m.Config.Backups.KeepDays) * 24 * time.Hour)
	for i, meta := range all {
		if i == 0 || !meta.Created.Before(cutoff) || !validID.MatchString(meta.ID) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(m.localDir(), meta.ID)); err != nil {
			return err
		}
		if m.Config.Backups.Mode == "s3" {
			c, bucket, err := m.s3()
			if err != nil {
				return err
			}
			names := []string{"meta.json"}
			for _, f := range meta.Files {
				if filepath.Base(f.Name) == f.Name {
					names = append(names, f.Name)
				}
			}
			for _, name := range names {
				if err := c.RemoveObject(ctx, bucket, "fleetbase-backups/"+meta.ID+"/"+name, minio.RemoveObjectOptions{}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Fetch makes sure a backup is on this server and returns its folder and metadata. Every checksum is
// checked, so nothing gets restored from a damaged copy.
func (m *Manager) Fetch(ctx context.Context, id string) (string, Meta, error) {
	if !validID.MatchString(id) {
		return "", Meta{}, failure.New(failure.RestoreFailed, "that isn't a backup ID")
	}
	dir := filepath.Join(m.localDir(), id)
	if _, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
		if m.Config.Backups.Mode != "s3" {
			return "", Meta{}, failure.New(failure.RestoreFailed, "backup "+id+" isn't on this server")
		}
		if err := m.download(ctx, id, dir); err != nil {
			return "", Meta{}, failure.Wrap(failure.RestoreFailed, "couldn't download the backup", err)
		}
	}
	meta, err := ReadFolder(dir)
	if err != nil {
		return "", Meta{}, err
	}
	return dir, meta, nil
}

// ReadFolder reads a backup's metadata and checks every file against it.
func ReadFolder(dir string) (Meta, error) {
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return Meta{}, failure.Wrap(failure.RestoreFailed, "the backup has no metadata", err)
	}
	var meta Meta
	if err := json.Unmarshal(b, &meta); err != nil {
		return Meta{}, failure.Wrap(failure.RestoreFailed, "the backup's metadata is damaged", err)
	}
	for _, f := range meta.Files {
		if filepath.Base(f.Name) != f.Name {
			return Meta{}, failure.New(failure.RestoreFailed, "the backup's metadata names a path")
		}
		got, err := sumFile(filepath.Join(dir, f.Name))
		if err != nil {
			return Meta{}, failure.Wrap(failure.RestoreFailed, "the backup is missing "+f.Name, err)
		}
		if got.SHA256 != f.SHA256 {
			return Meta{}, failure.New(failure.RestoreFailed, f.Name+" doesn't match its checksum, so it's damaged")
		}
	}
	return meta, nil
}

func (m *Manager) download(ctx context.Context, id, dir string) error {
	c, bucket, err := m.s3()
	if err != nil {
		return err
	}
	tmp := dir + ".partial"
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	prefix := "fleetbase-backups/" + id + "/"
	for obj := range c.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return obj.Err
		}
		name := filepath.Base(obj.Key)
		if err := c.FGetObject(ctx, bucket, obj.Key, filepath.Join(tmp, name), minio.GetObjectOptions{}); err != nil {
			return err
		}
	}
	if _, err := os.Stat(filepath.Join(tmp, "meta.json")); err != nil {
		return fmt.Errorf("backup %s isn't in the bucket", id)
	}
	return os.Rename(tmp, dir)
}

// RestoreDatabases replaces each database with the backup's copy. The database must be running. Foreign key checks
// go off for the drop because Fleetbase's databases reference each other: storefront's tables point into the main one.
func (m *Manager) RestoreDatabases(ctx context.Context, version, dir string, meta Meta) error {
	for _, db := range meta.Databases {
		if !dbName.MatchString(db) {
			return failure.New(failure.RestoreFailed, "the backup names a database oddly: "+db)
		}
		m.logf("restoring %s", db)
		if _, err := m.dbSQL(ctx, version, "SET FOREIGN_KEY_CHECKS=0; DROP DATABASE IF EXISTS `"+db+"`; CREATE DATABASE `"+db+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;"); err != nil {
			return failure.Wrap(failure.RestoreFailed, "couldn't recreate "+db, err)
		}
		if err := m.importDB(ctx, version, db, filepath.Join(dir, "db-"+db+".sql.zst")); err != nil {
			return failure.Wrap(failure.RestoreFailed, "couldn't restore "+db, err)
		}
	}
	return nil
}

func (m *Manager) importDB(ctx context.Context, version, db, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := zstd.NewReader(f)
	if err != nil {
		return err
	}
	defer z.Close()
	if m.Config.Database.Mode == "bundled" {
		res, err := m.Stack.ComposeOut(ctx, version, io.Discard, z, "exec", "-T", "database", "sh", "-c", bundledImport, "sh", db)
		if err != nil {
			return fmt.Errorf("%w (%s)", err, strings.TrimSpace(res.Stderr))
		}
		return nil
	}
	_, err = m.externalMySQL(ctx, io.Discard, z, "mysql", db)
	return err
}

// extensionFiles are what a backup keeps of data/extensions.
var extensionFiles = []string{"composer.json", "composer.lock"}

// RestoreFiles replaces uploaded files and puts back the installed extensions' list, which the caller
// then installs (stack.SyncExtensions). config.yml isn't overwritten: it's returned for the caller,
// because a restore on a new server may rightly have a new address.
func (m *Manager) RestoreFiles(dir string) error {
	f, err := os.Open(filepath.Join(dir, "files.tar.zst"))
	if err != nil {
		return failure.Wrap(failure.RestoreFailed, "the backup has no files archive", err)
	}
	defer f.Close()
	z, err := zstd.NewReader(f)
	if err != nil {
		return failure.Wrap(failure.RestoreFailed, "can't read the files archive", err)
	}
	defer z.Close()
	root := filepath.Join(m.Stack.Home, "data", "storage")
	tmp := root + ".restoring"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	tr := tar.NewReader(z)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return failure.Wrap(failure.RestoreFailed, "the files archive is damaged", err)
		}
		if name, ok := strings.CutPrefix(h.Name, "extensions/"); ok {
			if err := m.restoreExtensionFile(name, tr, h); err != nil {
				return err
			}
			continue
		}
		rel, ok := strings.CutPrefix(h.Name, "storage/")
		if !ok {
			continue
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if !strings.HasPrefix(target, tmp+string(os.PathSeparator)) {
			return failure.New(failure.RestoreFailed, "the files archive has a path outside the data folder")
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, h.FileInfo().Mode().Perm())
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
	old := root + ".old"
	if err := os.RemoveAll(old); err != nil {
		return err
	}
	if err := os.Rename(root, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp, root); err != nil {
		_ = os.Rename(old, root)
		return err
	}
	return os.RemoveAll(old)
}

// restoreExtensionFile writes one of extensionFiles into data/extensions. Any other name is ignored.
func (m *Manager) restoreExtensionFile(name string, r io.Reader, h *tar.Header) error {
	known := false
	for _, f := range extensionFiles {
		known = known || f == name
	}
	if !known || h.Typeflag != tar.TypeReg {
		return nil
	}
	dir := filepath.Join(m.Stack.Home, "data", "extensions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return failure.Wrap(failure.RestoreFailed, "the files archive is damaged", err)
	}
	return sys.WriteFile(filepath.Join(dir, name), b, 0o644)
}
