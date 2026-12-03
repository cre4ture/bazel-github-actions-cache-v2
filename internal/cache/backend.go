package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	actionscache "github.com/tonistiigi/go-actions-cache"
)

// Backend is the small persistence interface used by the HTTP cache server.
// Implementations must treat keys as immutable.
type Backend interface {
	Exists(ctx context.Context, key string) (bool, error)
	Load(ctx context.Context, key string, dst io.Writer) (bool, error)
	Save(ctx context.Context, key string, src *os.File, size int64) error
}

// ActionsBackend stores one immutable object per GitHub Actions cache entry.
type ActionsBackend struct {
	cache *actionscache.Cache
}

// NewActionsBackend creates a backend from the GitHub-hosted runner environment.
// Legacy Actions cache v1 is intentionally rejected.
func NewActionsBackend(timeout time.Duration) (*ActionsBackend, error) {
	if !strings.EqualFold(os.Getenv("ACTIONS_CACHE_SERVICE_V2"), "true") {
		return nil, errors.New("ACTIONS_CACHE_SERVICE_V2 must be true; the legacy cache v1 API is unsupported")
	}
	if os.Getenv("ACTIONS_RESULTS_URL") == "" {
		return nil, errors.New("ACTIONS_RESULTS_URL is not set")
	}
	if os.Getenv("ACTIONS_RUNTIME_TOKEN") == "" {
		return nil, errors.New("ACTIONS_RUNTIME_TOKEN is not set")
	}

	c, err := actionscache.TryEnv(actionscache.Opt{
		Client:    &http.Client{},
		Timeout:   timeout,
		UserAgent: "bazel-github-actions-cache-v2/0.2",
	})
	if err != nil {
		return nil, fmt.Errorf("initialize GitHub Actions cache v2: %w", err)
	}
	if c == nil {
		return nil, errors.New("GitHub Actions cache credentials are unavailable")
	}
	if !c.IsV2 {
		return nil, errors.New("refusing to use the legacy GitHub Actions cache v1 API")
	}
	return &ActionsBackend{cache: c}, nil
}

func (b *ActionsBackend) Load(ctx context.Context, key string, dst io.Writer) (bool, error) {
	matched, err := b.Restore(ctx, []string{key}, dst)
	return matched != "", err
}

// Restore asks the runner cache service to use the first exact or prefix match
// in keys and writes that entry to dst.
func (b *ActionsBackend) Restore(ctx context.Context, keys []string, dst io.Writer) (string, error) {
	entry, err := b.cache.Load(ctx, keys...)
	if err != nil {
		return "", fmt.Errorf("load cache entry: %w", err)
	}
	if entry == nil {
		return "", nil
	}
	if err := entry.WriteTo(ctx, dst); err != nil {
		return "", fmt.Errorf("download cache entry: %w", err)
	}
	return entry.Key, nil
}

func (b *ActionsBackend) Exists(ctx context.Context, key string) (bool, error) {
	entry, err := b.cache.Load(ctx, key)
	if err != nil {
		return false, fmt.Errorf("locate cache entry: %w", err)
	}
	return entry != nil, nil
}

func (b *ActionsBackend) Save(ctx context.Context, key string, src *os.File, size int64) error {
	blob := fileBlob{file: src, size: size}
	if err := b.cache.Save(ctx, key, blob); err == nil {
		return nil
	} else {
		// Cache keys are immutable. A parallel job may have won the reservation,
		// and cache-v2 finalization can be briefly eventually consistent.
		originalErr := err
		for _, delay := range []time.Duration{100 * time.Millisecond, 300 * time.Millisecond, time.Second} {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return fmt.Errorf("save cache entry: %w", originalErr)
			case <-timer.C:
			}
			entry, loadErr := b.cache.Load(ctx, key)
			if loadErr == nil && entry != nil {
				return nil
			}
		}
		return fmt.Errorf("save cache entry: %w", originalErr)
	}
}

type fileBlob struct {
	file *os.File
	size int64
}

func (b fileBlob) ReadAt(p []byte, off int64) (int, error) {
	return b.file.ReadAt(p, off)
}

func (b fileBlob) Size() int64 {
	return b.size
}

// The caller owns the spool file.
func (fileBlob) Close() error {
	return nil
}
