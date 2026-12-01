package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"
)

const defaultWaitDelay = 15 * time.Second

// CommandSpec defines a single external process invocation.
type CommandSpec struct {
	Name     string
	Args     []string
	Env      map[string]string
	UnsetEnv []string
	Dir      string
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
}

// Runner runs external commands and returns their process exit code.
type Runner interface {
	Run(ctx context.Context, spec CommandSpec) (int, error)
}

// ExecRunner implements Runner with os/exec.
type ExecRunner struct {
	// WaitDelay limits how long Run waits after cancellation or exit for I/O pipes to close.
	// Zero uses the default 15s delay.
	WaitDelay time.Duration
}

// Run starts the command with context cancellation and returns its exit code.
func (r ExecRunner) Run(ctx context.Context, spec CommandSpec) (int, error) {
	if err := ctx.Err(); err != nil {
		return 1, err
	}

	waitDelay := r.WaitDelay
	if waitDelay <= 0 {
		waitDelay = defaultWaitDelay
	}

	err := runCommand(ctx, spec, waitDelay)
	if err == nil {
		return 0, nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitCodeFromError(exitErr), err
	}
	return 1, err
}

func applyCommandSpec(cmd *exec.Cmd, spec CommandSpec) {
	cmd.Dir = spec.Dir
	cmd.Stdin = spec.Stdin
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	if len(spec.Env) > 0 || len(spec.UnsetEnv) > 0 {
		cmd.Env = mergeEnv(os.Environ(), spec.UnsetEnv, spec.Env, runtime.GOOS)
	}
}

func mergeEnv(base []string, unset []string, overrides map[string]string, goos string) []string {
	caseInsensitive := strings.EqualFold(goos, "windows")
	normKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}

	type envEntry struct {
		key string
		val string
	}
	entries := make(map[string]envEntry, len(base)+len(overrides))
	for _, kv := range base {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		k := kv[:idx]
		entries[normKey(k)] = envEntry{key: k, val: kv[idx+1:]}
	}

	for _, k := range unset {
		if k == "" {
			continue
		}
		delete(entries, normKey(k))
	}

	overrideKeys := make([]string, 0, len(overrides))
	for k := range overrides {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			continue
		}
		overrideKeys = append(overrideKeys, k)
	}
	sort.Strings(overrideKeys)
	for _, k := range overrideKeys {
		entries[normKey(k)] = envEntry{key: k, val: overrides[k]}
	}

	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.key+"="+e.val)
	}
	sort.Strings(out)
	return out
}
