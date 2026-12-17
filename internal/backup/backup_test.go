package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/fleetbase/gantry/internal/config"
	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/stack"
	"github.com/fleetbase/gantry/internal/sys"
)

// fakeDB plays a bundled database: it knows its databases, returns a dump and remembers imports.
type fakeDB struct {
	dumps    map[string]string
	imported map[string]string
	dropped  []string
}

func (f *fakeDB) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	last := c.Args[len(c.Args)-1]
	switch {
	case last == "SHOW DATABASES":
		return sys.Result{Stdout: "fleetbase\nfleetbase_sandbox\nfleetbase_storefront\nmysql\nsys\nother\n"}, nil
	case strings.Contains(last, "DROP DATABASE"):
		f.dropped = append(f.dropped, last)
		return sys.Result{}, nil
	case strings.Contains(strings.Join(c.Args, " "), "mysqldump"):
		_, err := c.Stdout.Write([]byte(f.dumps[last]))
		return sys.Result{}, err
	case c.Stdin != nil:
		b := new(bytes.Buffer)
		if _, err := b.ReadFrom(c.Stdin); err != nil {
			return sys.Result{}, err
		}
		if f.imported == nil {
			f.imported = map[string]string{}
		}
		f.imported[last] = b.String()
		return sys.Result{}, nil
	}
	return sys.Result{}, nil
}

func manager(t *testing.T, db *fakeDB) *Manager {
	t.Helper()
	home := t.TempDir()
	s := &stack.Stack{Home: home, Run: db}
	if err := s.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	c := config.Defaults("fleet.example.com")
	if err := config.Save(home, c); err != nil {
		t.Fatal(err)
	}
	return &Manager{Stack: s, Config: c}
}

func TestBackupAndRestoreRoundTrip(t *testing.T) {
	db := &fakeDB{dumps: map[string]string{"fleetbase": "main dump", "fleetbase_sandbox": "sandbox dump", "fleetbase_storefront": "store dump"}}
	m := manager(t, db)
	uploads := filepath.Join(m.Stack.Home, "data", "storage", "uploads")
	os.MkdirAll(uploads, 0o755)
	os.WriteFile(filepath.Join(uploads, "pod.jpg"), []byte("photo"), 0o644)

	meta, err := m.Run(context.Background(), "v0.7.76", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(meta.Databases, ",") != "fleetbase,fleetbase_sandbox,fleetbase_storefront" {
		t.Fatalf("databases: %v", meta.Databases)
	}
	// Damage and loss after the backup.
	os.RemoveAll(uploads)
	os.WriteFile(filepath.Join(m.Stack.Home, "data", "storage", "new.txt"), []byte("later"), 0o644)

	dir, got, err := m.Fetch(context.Background(), meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreDatabases(context.Background(), "v0.7.76", dir, got); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreFiles(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range db.dumps {
		if db.imported[name] != want {
			t.Fatalf("%s restored %q", name, db.imported[name])
		}
	}
	if len(db.dropped) == 0 || !strings.HasPrefix(db.dropped[0], "SET FOREIGN_KEY_CHECKS=0;") {
		t.Fatalf("a drop fails across databases with foreign keys on: %v", db.dropped)
	}
	if b, err := os.ReadFile(filepath.Join(uploads, "pod.jpg")); err != nil || string(b) != "photo" {
		t.Fatalf("%v %q", err, b)
	}
	if _, err := os.Stat(filepath.Join(m.Stack.Home, "data", "storage", "new.txt")); err == nil {
		t.Fatal("a restore must put files back as they were")
	}
}

func TestSecretsAreLeftOut(t *testing.T) {
	db := &fakeDB{dumps: map[string]string{"fleetbase": "dump"}}
	m := manager(t, db)
	if err := m.Stack.RenderConfig(m.Config); err != nil {
		t.Fatal(err)
	}
	g, _ := m.Stack.Generated()
	meta, err := m.Run(context.Background(), "v1.0.0", "manual")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(m.localDir(), meta.ID)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if strings.HasSuffix(e.Name(), ".zst") {
			z, _ := zstd.NewReader(bytes.NewReader(b))
			b, _ = z.DecodeAll(b, nil)
			z.Close()
		}
		for _, v := range g {
			if bytes.Contains(b, []byte(v)) {
				t.Fatalf("secret in %s", e.Name())
			}
		}
	}
}

func TestDamagedBackupIsRefused(t *testing.T) {
	m := manager(t, &fakeDB{dumps: map[string]string{"fleetbase": "dump"}})
	meta, err := m.Run(context.Background(), "v1.0.0", "manual")
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(m.localDir(), meta.ID, "db-fleetbase.sql.zst")
	os.WriteFile(f, []byte("garbage"), 0o600)
	_, _, err = m.Fetch(context.Background(), meta.ID)
	if failure.CodeOf(err) != failure.RestoreFailed {
		t.Fatal(err)
	}
}

func TestPruneKeepsTheNewestWhateverItsAge(t *testing.T) {
	m := manager(t, &fakeDB{dumps: map[string]string{"fleetbase": "d"}})
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return clock }
	first, err := m.Run(context.Background(), "v1.0.0", "manual")
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(24 * time.Hour)
	second, err := m.Run(context.Background(), "v1.0.0", "manual")
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(365 * 24 * time.Hour)
	if err := m.Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	all, _ := m.List(context.Background())
	if len(all) != 1 || all[0].ID != second.ID || all[0].ID == first.ID {
		t.Fatalf("%+v", all)
	}
}

func TestFetchRefusesAPathAsAnID(t *testing.T) {
	m := manager(t, &fakeDB{})
	if _, _, err := m.Fetch(context.Background(), "../../etc"); failure.CodeOf(err) != failure.RestoreFailed {
		t.Fatal(err)
	}
}

func TestFilterDatabases(t *testing.T) {
	got := filterDatabases("fleetbase\nfleetbaseX\nfleetbase_sandbox\nmysql\n", "fleetbase")
	if strings.Join(got, ",") != "fleetbase,fleetbase_sandbox" {
		t.Fatal(got)
	}
}

func TestListIgnoresABackupNamedLikeAPath(t *testing.T) {
	m := manager(t, &fakeDB{dumps: map[string]string{"fleetbase": "d"}})
	victim := filepath.Join(m.Stack.Home, "data", "storage", "keep.txt")
	os.WriteFile(victim, []byte("keep"), 0o644)
	dir := filepath.Join(m.localDir(), "20200101-000000")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{"id":"../data/storage","created":"2000-01-01T00:00:00Z"}`), 0o600)
	if _, err := m.Run(context.Background(), "v1.0.0", "manual"); err != nil {
		t.Fatal(err)
	}
	if err := m.Prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("a backup's metadata deleted a folder outside backups:", err)
	}
	all, _ := m.List(context.Background())
	for _, b := range all {
		if !validID.MatchString(b.ID) {
			t.Fatalf("listed %q", b.ID)
		}
	}
}

func TestTheInstalledExtensionsListIsBackedUpButNotTheirCode(t *testing.T) {
	m := manager(t, &fakeDB{dumps: map[string]string{"fleetbase": "dump"}})
	ext := filepath.Join(m.Stack.Home, "data", "extensions")
	os.MkdirAll(filepath.Join(ext, "vendor", "acme"), 0o755)
	os.WriteFile(filepath.Join(ext, "composer.json"), []byte(`{"require":{"acme/widgets":"^1.0"}}`), 0o644)
	os.WriteFile(filepath.Join(ext, "composer.lock"), []byte(`{"packages":["acme/widgets"]}`), 0o644)
	os.WriteFile(filepath.Join(ext, "vendor", "acme", "code.php"), []byte("<?php"), 0o644)

	meta, err := m.Run(context.Background(), "v0.9.10", "manual")
	if err != nil {
		t.Fatal(err)
	}
	// A new server: nothing in data/extensions yet.
	os.RemoveAll(ext)

	dir, _, err := m.Fetch(context.Background(), meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreFiles(dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"composer.json": `{"require":{"acme/widgets":"^1.0"}}`, "composer.lock": `{"packages":["acme/widgets"]}`} {
		if b, err := os.ReadFile(filepath.Join(ext, name)); err != nil || string(b) != want {
			t.Fatalf("%s: %v %q", name, err, b)
		}
	}
	if _, err := os.Stat(filepath.Join(ext, "vendor")); err == nil {
		t.Fatal("vendor/ is installed again from the lock, not kept in backups")
	}
}
