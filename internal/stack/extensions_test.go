package stack

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fleetbase/gantry/internal/failure"
	"github.com/fleetbase/gantry/internal/sys"
)

type recorder struct {
	calls []string
	fail  string
}

func (r *recorder) Run(_ context.Context, c sys.Cmd) (sys.Result, error) {
	s := c.String()
	r.calls = append(r.calls, s)
	if r.fail != "" && strings.Contains(s, r.fail) {
		return sys.Result{Code: 1}, errors.New("exit status 1")
	}
	return sys.Result{}, nil
}

func extensionsStack(t *testing.T, manifest string) (*Stack, *recorder) {
	t.Helper()
	r := &recorder{}
	s := &Stack{Home: t.TempDir(), Run: r}
	if err := s.EnsureLayout(); err != nil {
		t.Fatal(err)
	}
	if manifest != "" {
		if err := os.WriteFile(filepath.Join(s.ExtensionsDir(), "composer.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return s, r
}

func TestInstalledExtensionsLeaveOutCorePlatformAndPlatformPackages(t *testing.T) {
	s, _ := extensionsStack(t, `{"require":{"fleetbase/core-platform":"*","php":"^8.4","ext-gd":"*","acme/widgets-api":"^1.0","fleetbase/billing-api":"^0.2"}}`)
	got, err := s.InstalledExtensions()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "acme/widgets-api,fleetbase/billing-api" {
		t.Fatal(got)
	}

	none, _ := extensionsStack(t, "")
	if got, err := none.InstalledExtensions(); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
}

func TestSyncRunsInTheAPIOnlyWhenThereIsAManifest(t *testing.T) {
	old, r := extensionsStack(t, "")
	if err := old.SyncExtensions(context.Background(), "v1", false); err != nil || len(r.calls) != 0 {
		t.Fatalf("a stack without the extensions folder has nothing to sync: %v %v", err, r.calls)
	}

	s, r := extensionsStack(t, `{"require":{"fleetbase/core-platform":"*"}}`)
	if err := s.SyncExtensions(context.Background(), "v1", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncExtensions(context.Background(), "v1", true); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 2 || !strings.HasSuffix(r.calls[0], "exec -T application php artisan extensions:sync --no-interaction") || !strings.HasSuffix(r.calls[1], "extensions:sync --no-interaction --force") {
		t.Fatal(r.calls)
	}
	// Only core-platform: no extension's console files to fetch.
	if err := s.FetchExtensionEngines(context.Background(), "v1"); err != nil || len(r.calls) != 2 {
		t.Fatal(err, r.calls)
	}
}

func TestAnExtensionThatRefusesTheNewCoreFailsWithItsOwnCode(t *testing.T) {
	s, r := extensionsStack(t, `{"require":{"fleetbase/core-platform":"*","acme/widgets-api":"^1.0"}}`)
	r.fail = "extensions:sync"
	err := s.SyncExtensions(context.Background(), "v1", false)
	var f *failure.Error
	if !errors.As(err, &f) || f.Code != failure.ExtensionsFailed || f.Fix == "" {
		t.Fatalf("%#v", err)
	}
	if failure.OwnerOf(failure.ExtensionsFailed) != failure.Yours {
		t.Fatal("updating or removing an extension is the customer's fix")
	}

	r.fail = ""
	if err := s.FetchExtensionEngines(context.Background(), "v1"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(r.calls[len(r.calls)-1], "exec -T application php artisan registry:fetch-engines --no-interaction") {
		t.Fatal(r.calls)
	}
}

func TestASnapshotPutsBackTheExtensionsAndTheirConsoleFiles(t *testing.T) {
	s, _ := extensionsStack(t, `{"require":{"acme/widgets-api":"1.0.0"}}`)
	vendor := filepath.Join(s.ExtensionsDir(), "vendor", "acme")
	os.MkdirAll(vendor, 0o755)
	os.WriteFile(filepath.Join(vendor, "v.php"), []byte("1.0.0"), 0o640)
	os.Symlink("../core-platform", filepath.Join(s.ExtensionsDir(), "vendor", "link"))
	os.MkdirAll(filepath.Join(s.RuntimeEnginesDir(), "widgets"), 0o755)
	os.WriteFile(filepath.Join(s.RuntimeEnginesDir(), "widgets", "engine.js"), []byte("1.0.0"), 0o644)

	taken, err := s.SnapshotExtensions()
	if err != nil || !taken {
		t.Fatal(taken, err)
	}
	// The new version re-resolves them.
	os.WriteFile(filepath.Join(s.ExtensionsDir(), "composer.json"), []byte(`{"require":{"acme/widgets-api":"2.0.0"}}`), 0o644)
	os.WriteFile(filepath.Join(vendor, "v.php"), []byte("2.0.0"), 0o640)
	os.WriteFile(filepath.Join(vendor, "new.php"), []byte("2.0.0"), 0o644)
	os.WriteFile(filepath.Join(s.RuntimeEnginesDir(), "widgets", "engine.js"), []byte("2.0.0"), 0o644)

	if err := s.RestoreExtensionsSnapshot(); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(s.ExtensionsDir(), "composer.json"):            `{"require":{"acme/widgets-api":"1.0.0"}}`,
		filepath.Join(vendor, "v.php"):                               "1.0.0",
		filepath.Join(s.RuntimeEnginesDir(), "widgets", "engine.js"): "1.0.0",
	} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("%s: %v %q", path, err, b)
		}
	}
	if _, err := os.Stat(filepath.Join(vendor, "new.php")); err == nil {
		t.Fatal("files the new version added must go")
	}
	if st, _ := os.Stat(filepath.Join(vendor, "v.php")); st.Mode().Perm() != 0o640 {
		t.Fatal("modes are kept", st.Mode())
	}
	if l, err := os.Readlink(filepath.Join(s.ExtensionsDir(), "vendor", "link")); err != nil || l != "../core-platform" {
		t.Fatal("symlinks are kept as links", l, err)
	}
}

func TestNoExtensionsFolderMeansNoSnapshot(t *testing.T) {
	s, _ := extensionsStack(t, "")
	os.RemoveAll(s.ExtensionsDir())
	if taken, err := s.SnapshotExtensions(); err != nil || taken {
		t.Fatal(taken, err)
	}
	if err := s.RestoreExtensionsSnapshot(); err != nil {
		t.Fatal(err)
	}
}
