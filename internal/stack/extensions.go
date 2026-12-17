package stack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/fleetbase/gantry/internal/failure"
)

// Extensions installed from the Fleetbase registry live in data/extensions, which the stack mounts at
// /fleetbase/api/extensions: a Composer project of its own (composer.json, composer.lock, vendor/ and the
// generated core-platform/ package). The API seeds it from its image the first time and re-resolves it
// against each new core when it starts. Their ready-built console files live in data/storage, under
// registry-runtime-engines. A stack from before this has no such mount, and these do nothing there.

// CorePlatformPackage is the generated package every extensions manifest requires. It isn't an extension.
const CorePlatformPackage = "fleetbase/core-platform"

// ExtensionsDir is the extensions project on the host.
func (s *Stack) ExtensionsDir() string { return filepath.Join(s.Home, "data", "extensions") }

// RuntimeEnginesDir is where the API keeps the extensions' ready-built console files.
func (s *Stack) RuntimeEnginesDir() string {
	return filepath.Join(s.Home, "data", "storage", "registry-runtime-engines")
}

func (s *Stack) extensionsSnapshotDir() string {
	return filepath.Join(s.Home, "state", "extensions-snapshot")
}

// HasExtensionsManifest says whether data/extensions holds a Composer project, which a stack that
// mounts it always has once the API has started.
func (s *Stack) HasExtensionsManifest() bool {
	_, err := os.Stat(filepath.Join(s.ExtensionsDir(), "composer.json"))
	return err == nil
}

// InstalledExtensions lists the packages data/extensions/composer.json requires, without
// core-platform and platform requirements (php, ext-*), sorted. None means nothing was installed.
func (s *Stack) InstalledExtensions() ([]string, error) {
	b, err := os.ReadFile(filepath.Join(s.ExtensionsDir(), "composer.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m struct {
		Require map[string]any `json:"require"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	var out []string
	for name := range m.Require {
		if name == CorePlatformPackage || name == "php" || strings.HasPrefix(name, "ext-") || !strings.Contains(name, "/") {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// SyncExtensions re-resolves the installed extensions against the version's core, in its running API
// (`php artisan extensions:sync`, which passes the instance's registry token to Composer). It's a no-op
// when they're already resolved, unless force is set, as after restoring a manifest. It fails, naming
// the extension, when one doesn't accept this core.
func (s *Stack) SyncExtensions(ctx context.Context, version string, force bool) error {
	if !s.HasExtensionsManifest() {
		return nil
	}
	args := []string{"exec", "-T", "application", "php", "artisan", "extensions:sync", "--no-interaction"}
	if force {
		args = append(args, "--force")
	}
	if _, err := s.Compose(ctx, version, args...); err != nil {
		return failure.Wrap(failure.ExtensionsFailed, "the installed extensions don't work with this version of Fleetbase", err).
			WithFix("An installed extension doesn't accept this version yet. Update it, or uninstall it, in Fleetbase under Extensions, then try again. The run's log names the extension.")
	}
	return nil
}

// FetchExtensionEngines downloads the ready-built console files of the installed extensions, for the
// versions their lock now holds. Nothing happens when no extension is installed.
func (s *Stack) FetchExtensionEngines(ctx context.Context, version string) error {
	installed, err := s.InstalledExtensions()
	if err != nil || len(installed) == 0 {
		return err
	}
	if _, err := s.Compose(ctx, version, "exec", "-T", "application", "php", "artisan", "registry:fetch-engines", "--no-interaction"); err != nil {
		return failure.Wrap(failure.ExtensionsFailed, "couldn't download the console files of the installed extensions", err).
			WithFix("Check that this server can reach registry.fleetbase.io, then try again.")
	}
	return nil
}

// SnapshotExtensions copies data/extensions and the runtime engines aside, replacing an earlier copy,
// so a rollback can put back what the previous version used. It reports whether there was anything
// to copy.
func (s *Stack) SnapshotExtensions() (bool, error) {
	if _, err := os.Stat(s.ExtensionsDir()); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	snap := s.extensionsSnapshotDir()
	if err := os.RemoveAll(snap); err != nil {
		return false, err
	}
	if err := copyTree(s.ExtensionsDir(), filepath.Join(snap, "extensions")); err != nil {
		return false, err
	}
	if _, err := os.Stat(s.RuntimeEnginesDir()); err == nil {
		if err := copyTree(s.RuntimeEnginesDir(), filepath.Join(snap, "engines")); err != nil {
			return false, err
		}
	}
	return true, nil
}

// RestoreExtensionsSnapshot puts back what SnapshotExtensions copied. With no snapshot it does nothing.
func (s *Stack) RestoreExtensionsSnapshot() error {
	snap := s.extensionsSnapshotDir()
	if _, err := os.Stat(filepath.Join(snap, "extensions")); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := replaceTree(filepath.Join(snap, "extensions"), s.ExtensionsDir()); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(snap, "engines")); err == nil {
		return replaceTree(filepath.Join(snap, "engines"), s.RuntimeEnginesDir())
	}
	return nil
}

// replaceTree swaps dst for a copy of src, keeping dst as it was if the copy fails.
func replaceTree(src, dst string) error {
	tmp := dst + ".restoring"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := copyTree(src, tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}
	old := dst + ".old"
	if err := os.RemoveAll(old); err != nil {
		return err
	}
	if err := os.Rename(dst, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(old, dst)
		return err
	}
	return os.RemoveAll(old)
}

// copyTree copies a folder with its modes, symlinks and, when running as root, owners: the API writes
// these files as its own user.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		case info.IsDir():
			if err := os.MkdirAll(target, info.Mode().Perm()); err != nil {
				return err
			}
			if err := os.Chmod(target, info.Mode().Perm()); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFile(path, target, info.Mode().Perm()); err != nil {
				return err
			}
		default:
			return nil
		}
		return keepOwner(target, info)
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func keepOwner(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(path, int(st.Uid), int(st.Gid))
}
