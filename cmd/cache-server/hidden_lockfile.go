package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cre4ture/bazel-github-actions-cache-v2/internal/cache"
)

const hiddenLockfileCommandName = "hidden-lockfile"
const hiddenLockfileKeyRoot = "bazel-gha-cache-hidden-lockfile-v1"

type hiddenLockfileRestoreResult struct {
	Lockfile   string   `json:"lockfile"`
	PrimaryKey string   `json:"primary_key"`
	MatchedKey string   `json:"matched_key,omitempty"`
	CacheHit   bool     `json:"cache_hit"`
	Warnings   []string `json:"warnings,omitempty"`
}

type hiddenLockfileSaveResult struct {
	Changed           bool   `json:"changed"`
	PreviouslyExisted bool   `json:"previously_existed"`
	Saved             bool   `json:"saved"`
	Key               string `json:"key"`
}

type hiddenLockfileBackend interface {
	Restore(ctx context.Context, keys []string, dst io.Writer) (string, error)
	Save(ctx context.Context, key string, src *os.File, size int64) error
}

type repeatedFlag []string

func (r *repeatedFlag) String() string {
	return strings.Join(*r, "\n")
}

func (r *repeatedFlag) Set(value string) error {
	*r = append(*r, value)
	return nil
}

func hiddenLockfileCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%s: restore or save is required", hiddenLockfileCommandName)
	}
	switch args[0] {
	case "restore":
		return hiddenLockfileRestoreCommand(args[1:], stdout)
	case "save":
		return hiddenLockfileSaveCommand(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("%s: unknown operation %q", hiddenLockfileCommandName, args[0])
	}
}

func hiddenLockfileRestoreCommand(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet(hiddenLockfileCommandName+" restore", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var (
		workspace = flags.String("workspace", "", "workspace containing the Bazel project")
		timeout   = flags.Duration("timeout", 5*time.Minute, "timeout for cache operations")
		keyFiles  repeatedFlag
	)
	flags.Var(&keyFiles, "key-file", "additional workspace-relative key file; repeatable")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%s restore: %w", hiddenLockfileCommandName, err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%s restore: unexpected arguments %q", hiddenLockfileCommandName, flags.Args())
	}
	if *workspace == "" {
		return fmt.Errorf("%s restore: --workspace is required", hiddenLockfileCommandName)
	}
	if *timeout <= 0 {
		return fmt.Errorf("%s restore: --timeout must be positive", hiddenLockfileCommandName)
	}

	backend, err := cache.NewActionsBackend(*timeout)
	if err != nil {
		return fmt.Errorf("%s restore: %w", hiddenLockfileCommandName, err)
	}
	platform, err := hiddenLockfilePlatform()
	if err != nil {
		return fmt.Errorf("%s restore: %w", hiddenLockfileCommandName, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	result, err := restoreHiddenLockfile(
		ctx,
		backend,
		*workspace,
		[]string(keyFiles),
		platform,
		bazelOutputBase,
	)
	if err != nil {
		return fmt.Errorf("%s restore: %w", hiddenLockfileCommandName, err)
	}
	return json.NewEncoder(stdout).Encode(result)
}

func hiddenLockfileSaveCommand(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet(hiddenLockfileCommandName+" save", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var (
		workspace        = flags.String("workspace", "", "workspace containing the Bazel project")
		lockfile         = flags.String("lockfile", "", "restored hidden lockfile path")
		key              = flags.String("key", "", "immutable cache key")
		timeout          = flags.Duration("timeout", 5*time.Minute, "timeout for the refresh and save")
		publish          = flags.Bool("publish", true, "publish the refreshed lockfile")
		publishIfChanged = flags.Bool(
			"publish-if-changed",
			true,
			"publish when the refreshed lockfile differs from an existing file",
		)
	)
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%s save: %w", hiddenLockfileCommandName, err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%s save: unexpected arguments %q", hiddenLockfileCommandName, flags.Args())
	}
	if *workspace == "" || *lockfile == "" || *key == "" {
		return fmt.Errorf("%s save: --workspace, --lockfile, and --key are required", hiddenLockfileCommandName)
	}
	if *timeout <= 0 {
		return fmt.Errorf("%s save: --timeout must be positive", hiddenLockfileCommandName)
	}

	backend, err := cache.NewActionsBackend(*timeout)
	if err != nil {
		return fmt.Errorf("%s save: %w", hiddenLockfileCommandName, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	refresh := func(ctx context.Context, workspace string) error {
		return refreshHiddenLockfile(ctx, workspace, stderr, stderr)
	}
	result, err := saveHiddenLockfile(
		ctx,
		backend,
		*workspace,
		*lockfile,
		*key,
		*publish,
		*publishIfChanged,
		refresh,
	)
	if err != nil {
		return fmt.Errorf("%s save: %w", hiddenLockfileCommandName, err)
	}
	return json.NewEncoder(stdout).Encode(result)
}

func hiddenLockfilePlatform() (string, error) {
	platform := os.Getenv("RUNNER_OS") + "-" + os.Getenv("RUNNER_ARCH")
	if os.Getenv("RUNNER_OS") == "" || os.Getenv("RUNNER_ARCH") == "" {
		return "", errors.New("RUNNER_OS and RUNNER_ARCH are required")
	}
	for _, char := range platform {
		if (char >= 'A' && char <= 'Z') ||
			(char >= 'a' && char <= 'z') ||
			(char >= '0' && char <= '9') ||
			char == '.' || char == '_' || char == '-' {
			continue
		}
		return "", fmt.Errorf("runner platform %q contains an unsafe character", platform)
	}
	return platform, nil
}

func restoreHiddenLockfile(
	ctx context.Context,
	backend hiddenLockfileBackend,
	workspace string,
	keyFiles []string,
	platform string,
	outputBase func(context.Context, string) (string, error),
) (hiddenLockfileRestoreResult, error) {
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return hiddenLockfileRestoreResult{}, fmt.Errorf("resolve workspace: %w", err)
	}
	module, err := readWorkspaceFile(workspace, "MODULE.bazel")
	if err != nil {
		return hiddenLockfileRestoreResult{}, err
	}
	trackedLock, err := readWorkspaceFile(workspace, "MODULE.bazel.lock")
	if err != nil {
		return hiddenLockfileRestoreResult{}, err
	}
	bazelVersion, err := readWorkspaceFile(workspace, ".bazelversion")
	if err != nil {
		return hiddenLockfileRestoreResult{}, err
	}
	extraContents := make([][]byte, 0, len(keyFiles))
	for _, keyFile := range keyFiles {
		content, readErr := readWorkspaceFile(workspace, keyFile)
		if readErr != nil {
			return hiddenLockfileRestoreResult{}, readErr
		}
		extraContents = append(extraContents, content)
	}
	base, err := outputBase(ctx, workspace)
	if err != nil {
		return hiddenLockfileRestoreResult{}, err
	}
	base = strings.TrimSpace(base)
	if !filepath.IsAbs(base) {
		return hiddenLockfileRestoreResult{}, fmt.Errorf("bazel output base is not absolute: %q", base)
	}
	primary, restorePrefixes := deriveHiddenLockfileKeys(platform, module, trackedLock, bazelVersion, extraContents)
	lockfile := filepath.Join(base, "MODULE.bazel.lock")
	result := hiddenLockfileRestoreResult{
		Lockfile:   lockfile,
		PrimaryKey: primary,
	}

	matchedKey, err := restoreHiddenLockfileKey(
		ctx,
		backend,
		append([]string{primary}, restorePrefixes...),
		lockfile,
	)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("failed to restore the hidden lockfile: %v", err))
		return result, nil
	}
	if matchedKey != "" {
		result.MatchedKey = matchedKey
		result.CacheHit = matchedKey == primary
	}
	return result, nil
}

func deriveHiddenLockfileKeys(platform string, module, trackedLock, bazelVersion []byte, extras [][]byte) (string, []string) {
	graphDigest := hiddenLockfileDigest(
		[]byte(hex.EncodeToString(hiddenLockfileDigest(module))),
		[]byte(hex.EncodeToString(hiddenLockfileDigest(trackedLock))),
		[]byte(hex.EncodeToString(hiddenLockfileDigest(bazelVersion))),
	)
	extraParts := make([][]byte, 0, len(extras))
	for _, extra := range extras {
		extraParts = append(extraParts, hiddenLockfileDigest(extra))
	}
	extraDigest := ""
	switch len(extraParts) {
	case 0:
		extraDigest = hex.EncodeToString(hiddenLockfileDigest(nil))
	case 1:
		extraDigest = hex.EncodeToString(extraParts[0])
	default:
		extraDigest = hex.EncodeToString(hiddenLockfileDigest(extraParts...))
	}
	platformRoot := hiddenLockfileKeyRoot + "-" + platform + "-"
	graphRoot := platformRoot + hex.EncodeToString(graphDigest)
	return graphRoot + "-" + extraDigest, []string{graphRoot + "-", platformRoot}
}

func hiddenLockfileDigest(parts ...[]byte) []byte {
	hash := sha256.New()
	for _, part := range parts {
		_, _ = hash.Write(part)
	}
	return hash.Sum(nil)
}

func readWorkspaceFile(workspace, name string) ([]byte, error) {
	if name == "" {
		return nil, errors.New("key file path cannot be empty")
	}
	if filepath.IsAbs(name) {
		return nil, fmt.Errorf("key file %q must be relative to the workspace", name)
	}
	cleaned := filepath.Clean(name)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("key file %q leaves the workspace", name)
	}
	path := filepath.Join(workspace, cleaned)
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key file %q: %w", name, err)
	}
	return content, nil
}

func restoreHiddenLockfileKey(
	ctx context.Context,
	backend hiddenLockfileBackend,
	keys []string,
	lockfile string,
) (string, error) {
	if err := os.MkdirAll(filepath.Dir(lockfile), 0o700); err != nil {
		return "", fmt.Errorf("prepare output base: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(lockfile), ".MODULE.bazel.lock-*")
	if err != nil {
		return "", fmt.Errorf("create restore file: %w", err)
	}
	tempName := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempName)
		}
	}()
	matchedKey, err := backend.Restore(ctx, keys, temp)
	if err != nil {
		return "", err
	}
	if matchedKey == "" {
		return "", nil
	}
	if err := temp.Chmod(0o600); err != nil {
		return "", fmt.Errorf("set restored lockfile permissions: %w", err)
	}
	if err := temp.Close(); err != nil {
		return "", fmt.Errorf("close restored lockfile: %w", err)
	}
	if err := os.Rename(tempName, lockfile); err != nil {
		// Windows cannot replace an existing destination with Rename.
		if removeErr := os.Remove(lockfile); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return "", fmt.Errorf("replace hidden lockfile: %w", err)
		}
		if err := os.Rename(tempName, lockfile); err != nil {
			return "", fmt.Errorf("replace hidden lockfile: %w", err)
		}
	}
	keep = true
	return matchedKey, nil
}

func saveHiddenLockfile(
	ctx context.Context,
	backend hiddenLockfileBackend,
	workspace string,
	lockfile string,
	key string,
	publish bool,
	publishIfChanged bool,
	refresh func(context.Context, string) error,
) (hiddenLockfileSaveResult, error) {
	before, previouslyExisted, err := hiddenLockfileFileDigest(lockfile)
	if err != nil {
		return hiddenLockfileSaveResult{}, err
	}
	if err := refresh(ctx, workspace); err != nil {
		return hiddenLockfileSaveResult{}, fmt.Errorf("refresh hidden lockfile: %w", err)
	}
	file, err := os.Open(lockfile)
	if err != nil {
		return hiddenLockfileSaveResult{}, fmt.Errorf("open hidden lockfile: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return hiddenLockfileSaveResult{}, fmt.Errorf("stat hidden lockfile: %w", err)
	}
	if !info.Mode().IsRegular() {
		return hiddenLockfileSaveResult{}, errors.New("hidden lockfile is not a regular file")
	}
	afterHash := sha256.New()
	if _, err := io.Copy(io.Discard, io.TeeReader(file, afterHash)); err != nil {
		return hiddenLockfileSaveResult{}, fmt.Errorf("read refreshed hidden lockfile: %w", err)
	}
	changed := !previouslyExisted || !bytes.Equal(before, afterHash.Sum(nil))
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return hiddenLockfileSaveResult{}, fmt.Errorf("rewind hidden lockfile: %w", err)
	}
	shouldPublish := publish && (publishIfChanged || !changed || !previouslyExisted)
	if shouldPublish {
		if err := backend.Save(ctx, key, file, info.Size()); err != nil {
			return hiddenLockfileSaveResult{}, err
		}
	}
	return hiddenLockfileSaveResult{
		Changed:           changed,
		PreviouslyExisted: previouslyExisted,
		Saved:             shouldPublish,
		Key:               key,
	}, nil
}

func hiddenLockfileFileDigest(path string) ([]byte, bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open hidden lockfile before refresh: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat hidden lockfile before refresh: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("hidden lockfile before refresh is not a regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return nil, false, fmt.Errorf("read hidden lockfile before refresh: %w", err)
	}
	return hash.Sum(nil), true, nil
}

func bazelOutputBase(ctx context.Context, workspace string) (string, error) {
	command := exec.CommandContext(ctx, "bazel", "info", "output_base")
	command.Dir = workspace
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("run bazel info output_base: %w", err)
	}
	return string(output), nil
}

func refreshHiddenLockfile(ctx context.Context, workspace string, stdout, stderr io.Writer) error {
	command := exec.CommandContext(ctx, "bazel", "mod", "deps", "--lockfile_mode=update")
	command.Dir = workspace
	command.Stdout = stdout
	command.Stderr = stderr
	return command.Run()
}
