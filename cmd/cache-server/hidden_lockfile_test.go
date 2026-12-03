package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memoryHiddenLockfileBackend struct {
	entries map[string][]byte
	saved   map[string][]byte
}

func (b *memoryHiddenLockfileBackend) Restore(_ context.Context, keys []string, dst io.Writer) (string, error) {
	for _, key := range keys {
		content, ok := b.entries[key]
		if ok {
			_, err := dst.Write(content)
			return key, err
		}
		for candidate, fallback := range b.entries {
			if strings.HasPrefix(candidate, key) {
				_, err := dst.Write(fallback)
				return candidate, err
			}
		}
	}
	return "", nil
}

func (b *memoryHiddenLockfileBackend) Save(_ context.Context, key string, src *os.File, size int64) error {
	if b.saved == nil {
		b.saved = make(map[string][]byte)
	}
	content, err := io.ReadAll(io.LimitReader(src, size))
	if err == nil {
		b.saved[key] = content
	}
	return err
}

func TestDeriveHiddenLockfileKeysUsesReferenceDigests(t *testing.T) {
	primary, restore := deriveHiddenLockfileKeys(
		"Linux-X64",
		[]byte("module"),
		[]byte("tracked"),
		[]byte("version"),
		[][]byte{[]byte("pnpm")},
	)
	const expected = "bazel-gha-cache-hidden-lockfile-v1-Linux-X64-cc2c17ff540c180bee987fb8843248dfdbc1df84d29fdbedbe6510b0a370d47c-2e5aa0361aaffd9121d965204bff293f4a12be1e71208fea0cb44739a4356999"
	if primary != expected {
		t.Fatalf("primary = %q, want %q", primary, expected)
	}
	if len(restore) != 2 ||
		!strings.HasPrefix(primary, restore[0]) ||
		!strings.HasPrefix(primary, restore[1]) {
		t.Fatalf("restore prefixes = %v for %q", restore, primary)
	}
}

func TestRestoreHiddenLockfileUsesGraphFallback(t *testing.T) {
	workspace := t.TempDir()
	for name, content := range map[string]string{
		"MODULE.bazel":      "module",
		"MODULE.bazel.lock": "tracked",
		".bazelversion":     "version",
		"pnpm-lock.yaml":    "pnpm",
	} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	outputBase := filepath.Join(t.TempDir(), "output-base")
	primary, restore := deriveHiddenLockfileKeys(
		"Linux-X64",
		[]byte("module"),
		[]byte("tracked"),
		[]byte("version"),
		[][]byte{[]byte("pnpm")},
	)
	fallback := restore[0] + "older-extra"
	backend := &memoryHiddenLockfileBackend{entries: map[string][]byte{
		fallback: []byte("hidden lock"),
	}}
	result, err := restoreHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		[]string{"pnpm-lock.yaml"},
		"Linux-X64",
		func(context.Context, string) (string, error) { return outputBase, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.PrimaryKey != primary || result.MatchedKey != fallback || result.CacheHit {
		t.Fatalf("result = %+v", result)
	}
	content, err := os.ReadFile(result.Lockfile)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "hidden lock" {
		t.Fatalf("lockfile = %q", content)
	}
}

func TestRestoreHiddenLockfileReportsPrimaryHit(t *testing.T) {
	workspace := t.TempDir()
	for name, content := range map[string]string{
		"MODULE.bazel":      "module",
		"MODULE.bazel.lock": "tracked",
		".bazelversion":     "version",
	} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	primary, _ := deriveHiddenLockfileKeys(
		"Linux-X64",
		[]byte("module"),
		[]byte("tracked"),
		[]byte("version"),
		nil,
	)
	backend := &memoryHiddenLockfileBackend{entries: map[string][]byte{primary: []byte("hidden")}}
	result, err := restoreHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		nil,
		"Linux-X64",
		func(context.Context, string) (string, error) { return t.TempDir(), nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.MatchedKey != primary || !result.CacheHit {
		t.Fatalf("result = %+v", result)
	}
}

func TestRestoreHiddenLockfileRejectsKeyOutsideWorkspace(t *testing.T) {
	workspace := t.TempDir()
	for name, content := range map[string]string{
		"MODULE.bazel":      "module",
		"MODULE.bazel.lock": "tracked",
		".bazelversion":     "version",
	} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := restoreHiddenLockfile(
		context.Background(),
		&memoryHiddenLockfileBackend{},
		workspace,
		[]string{"../secret"},
		"Linux-X64",
		func(context.Context, string) (string, error) { return t.TempDir(), nil },
	)
	if err == nil || !strings.Contains(err.Error(), "leaves the workspace") {
		t.Fatalf("error = %v", err)
	}
}

func TestSaveHiddenLockfileRefreshesBeforePublishing(t *testing.T) {
	workspace := t.TempDir()
	lockfile := filepath.Join(t.TempDir(), "MODULE.bazel.lock")
	backend := &memoryHiddenLockfileBackend{}
	refreshed := false
	result, err := saveHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		lockfile,
		"primary",
		true,
		true,
		func(_ context.Context, gotWorkspace string) error {
			refreshed = true
			if gotWorkspace != workspace {
				t.Fatalf("workspace = %q", gotWorkspace)
			}
			return os.WriteFile(lockfile, []byte("refreshed"), 0o600)
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !refreshed || !bytes.Equal(backend.saved["primary"], []byte("refreshed")) {
		t.Fatalf("refreshed=%t saved=%q", refreshed, backend.saved["primary"])
	}
	if !result.Changed || result.PreviouslyExisted {
		t.Fatalf("result = %+v", result)
	}
}

func TestSaveHiddenLockfileReportsRefreshChange(t *testing.T) {
	workspace := t.TempDir()
	lockfile := filepath.Join(t.TempDir(), "MODULE.bazel.lock")
	if err := os.WriteFile(lockfile, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &memoryHiddenLockfileBackend{}
	result, err := saveHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		lockfile,
		"primary",
		true,
		true,
		func(_ context.Context, _ string) error {
			return os.WriteFile(lockfile, []byte("refreshed"), 0o600)
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || !result.PreviouslyExisted {
		t.Fatalf("result = %+v", result)
	}
}

func TestSaveHiddenLockfileReportsUnchangedRefresh(t *testing.T) {
	workspace := t.TempDir()
	lockfile := filepath.Join(t.TempDir(), "MODULE.bazel.lock")
	if err := os.WriteFile(lockfile, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &memoryHiddenLockfileBackend{}
	result, err := saveHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		lockfile,
		"primary",
		true,
		true,
		func(context.Context, string) error { return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed || !result.PreviouslyExisted {
		t.Fatalf("result = %+v", result)
	}
}

func TestSaveHiddenLockfileCanAuditWithoutPublishing(t *testing.T) {
	workspace := t.TempDir()
	lockfile := filepath.Join(t.TempDir(), "MODULE.bazel.lock")
	if err := os.WriteFile(lockfile, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &memoryHiddenLockfileBackend{}
	result, err := saveHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		lockfile,
		"primary",
		false,
		true,
		func(_ context.Context, _ string) error {
			return os.WriteFile(lockfile, []byte("refreshed"), 0o600)
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Saved || backend.saved != nil {
		t.Fatalf("result=%+v saved=%v", result, backend.saved)
	}
}

func TestSaveHiddenLockfileCanSkipChangedPublication(t *testing.T) {
	workspace := t.TempDir()
	lockfile := filepath.Join(t.TempDir(), "MODULE.bazel.lock")
	if err := os.WriteFile(lockfile, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend := &memoryHiddenLockfileBackend{}
	result, err := saveHiddenLockfile(
		context.Background(),
		backend,
		workspace,
		lockfile,
		"primary",
		true,
		false,
		func(_ context.Context, _ string) error {
			return os.WriteFile(lockfile, []byte("refreshed"), 0o600)
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Saved || backend.saved != nil {
		t.Fatalf("result=%+v saved=%v", result, backend.saved)
	}
}
