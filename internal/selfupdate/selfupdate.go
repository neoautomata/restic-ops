// Package selfupdate updates restic-ops from a local jj or git repository and re-runs install.sh.
package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/neoautomata/restic-ops/internal/runner"
)

// MetadataFileName is the filename written by install.sh next to config.toml.
const MetadataFileName = "self-update.toml"

// ErrNotConfigured reports that self-update metadata does not exist.
var ErrNotConfigured = errors.New("self-update is not configured")

// Metadata holds the repository path and installer options saved by install.sh.
type Metadata struct {
	RepoDir           string `toml:"repo_dir"`
	Prefix            string `toml:"prefix"`
	ConfigDir         string `toml:"config_dir"`
	BashCompletionDir string `toml:"bash_completion_dir"`
	Template          string `toml:"template"`
	Systemd           string `toml:"systemd"`
}

// Options controls a single self-update run.
type Options struct {
	Force bool
}

// Result reports the outcome of a self-update run.
type Result struct {
	VCS         string
	BeforeRev   string
	AfterRev    string
	Changed     bool
	Reinstalled bool
}

// MetadataPath returns the expected self-update.toml path for configPath.
func MetadataPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), MetadataFileName)
}

// LoadMetadata reads, verifies, and parses self-update.toml at path.
func LoadMetadata(path string) (*Metadata, error) {
	data, err := readMetadataFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s not found", ErrNotConfigured, path)
		}
		return nil, err
	}
	return ParseMetadata(data)
}

// ParseMetadata parses and validates TOML self-update metadata.
func ParseMetadata(data []byte) (*Metadata, error) {
	var meta Metadata
	md, err := toml.Decode(string(data), &meta)
	if err != nil {
		return nil, fmt.Errorf("parse self-update metadata: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return nil, fmt.Errorf("unknown self-update metadata keys: %s", strings.Join(keys, ", "))
	}
	if err := meta.Validate(); err != nil {
		return nil, err
	}
	return &meta, nil
}

// Validate checks that metadata fields are well-formed.
func (m *Metadata) Validate() error {
	m.RepoDir = strings.TrimSpace(m.RepoDir)
	m.Prefix = strings.TrimSpace(m.Prefix)
	m.ConfigDir = strings.TrimSpace(m.ConfigDir)
	m.BashCompletionDir = strings.TrimSpace(m.BashCompletionDir)
	m.Template = strings.TrimSpace(m.Template)
	m.Systemd = strings.TrimSpace(m.Systemd)

	if m.RepoDir == "" || !filepath.IsAbs(m.RepoDir) {
		return fmt.Errorf("self-update repo_dir %q must be an absolute path", m.RepoDir)
	}
	if m.Prefix != "" && !filepath.IsAbs(m.Prefix) {
		return fmt.Errorf("self-update prefix %q must be an absolute path", m.Prefix)
	}
	if m.ConfigDir != "" && !filepath.IsAbs(m.ConfigDir) {
		return fmt.Errorf("self-update config_dir %q must be an absolute path", m.ConfigDir)
	}
	if m.BashCompletionDir != "" && !filepath.IsAbs(m.BashCompletionDir) {
		return fmt.Errorf("self-update bash_completion_dir %q must be an absolute path", m.BashCompletionDir)
	}
	switch m.Template {
	case "", "auto", "client", "proxmox", "services", "server":
	default:
		return fmt.Errorf("unsupported self-update template %q", m.Template)
	}
	switch m.Systemd {
	case "client", "server", "none":
	default:
		return fmt.Errorf("unsupported self-update systemd mode %q (want client, server, or none)", m.Systemd)
	}
	return nil
}

// InstallArgs returns the install.sh arguments matching this metadata.
func (m *Metadata) InstallArgs() []string {
	var args []string
	if m.Prefix != "" {
		args = append(args, "--prefix", m.Prefix)
	}
	if m.ConfigDir != "" {
		args = append(args, "--config-dir", m.ConfigDir)
	}
	if m.BashCompletionDir != "" {
		args = append(args, "--bash-completion-dir", m.BashCompletionDir)
	}
	if m.Template != "" {
		args = append(args, "--template", m.Template)
	}
	switch m.Systemd {
	case "client":
		args = append(args, "--systemd-client")
	case "server":
		args = append(args, "--systemd-server")
	case "none":
		args = append(args, "--no-systemd")
	}
	return args
}

// Updater pulls repository updates and re-runs install.sh when changes arrive.
type Updater struct {
	Runner   runner.Runner
	LookPath func(string) (string, error)
	Stdout   io.Writer
	Stderr   io.Writer
}

// Run detects the repository VCS (preferring jj over git), pulls changes,
// and re-runs install.sh when the revision changes or opts.Force is true.
func (u *Updater) Run(ctx context.Context, meta *Metadata, opts Options) (Result, error) {
	if meta == nil {
		return Result{}, errors.New("self-update metadata is nil")
	}
	if err := meta.Validate(); err != nil {
		return Result{}, err
	}

	if err := checkRepoAndInstaller(meta.RepoDir); err != nil {
		return Result{}, err
	}

	r := u.Runner
	if r == nil {
		r = runner.ExecRunner{}
	}
	lookPath := u.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	vcs, err := detectVCS(ctx, r, lookPath, meta.RepoDir)
	if err != nil {
		return Result{}, err
	}

	var res Result
	switch vcs {
	case "jj":
		res, err = u.pullJJ(ctx, r, meta.RepoDir)
	case "git":
		res, err = u.pullGit(ctx, r, meta.RepoDir)
	default:
		return Result{}, fmt.Errorf("unsupported VCS %q", vcs)
	}
	if err != nil {
		return res, err
	}

	if !res.Changed && !opts.Force {
		return res, nil
	}

	installScript := filepath.Join(meta.RepoDir, "install.sh")
	cmdArgs := append([]string{installScript}, meta.InstallArgs()...)
	code, err := r.Run(ctx, runner.CommandSpec{
		Name:   "bash",
		Args:   cmdArgs,
		Dir:    meta.RepoDir,
		Stdout: u.Stdout,
		Stderr: u.Stderr,
	})
	if err != nil {
		return res, fmt.Errorf("run install.sh (exit %d): %w", code, err)
	}
	if code != 0 {
		return res, fmt.Errorf("install.sh exited with code %d", code)
	}
	res.Reinstalled = true
	return res, nil
}

func checkRepoAndInstaller(repoDir string) error {
	info, err := os.Lstat(repoDir)
	if err != nil {
		return fmt.Errorf("inspect repo_dir %q: %w", repoDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("repo_dir %q must not be a symbolic link", repoDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("repo_dir %q is not a directory", repoDir)
	}

	installScript := filepath.Join(repoDir, "install.sh")
	sInfo, err := os.Lstat(installScript)
	if err != nil {
		return fmt.Errorf("inspect %q: %w", installScript, err)
	}
	if sInfo.Mode()&os.ModeSymlink != 0 || !sInfo.Mode().IsRegular() {
		return fmt.Errorf("%q must be a regular file", installScript)
	}
	return nil
}

func detectVCS(ctx context.Context, r runner.Runner, lookPath func(string) (string, error), repoDir string) (string, error) {
	if _, err := lookPath("jj"); err == nil {
		if _, err := runCapture(ctx, r, repoDir, "jj", "--repository", repoDir, "root"); err == nil {
			return "jj", nil
		}
	}
	if _, err := lookPath("git"); err == nil {
		if _, err := runCapture(ctx, r, repoDir, "git", "-c", "safe.directory="+repoDir, "-C", repoDir, "rev-parse", "--show-toplevel"); err == nil {
			return "git", nil
		}
	}
	return "", fmt.Errorf("no supported jj or git repository found at %q (ensure jj or git is installed)", repoDir)
}

func (u *Updater) pullJJ(ctx context.Context, r runner.Runner, repoDir string) (Result, error) {
	res := Result{VCS: "jj"}

	beforeHead, err := runCapture(ctx, r, repoDir, "jj", "--repository", repoDir, "log", "--no-graph", "-r", "@", "-T", "commit_id")
	if err != nil {
		return res, fmt.Errorf("read current jj revision: %w", err)
	}
	beforeTrunk, _ := runCapture(ctx, r, repoDir, "jj", "--repository", repoDir, "log", "--no-graph", "-r", "trunk()", "-T", "commit_id")

	res.BeforeRev = shortRev(firstNonEmpty(beforeTrunk, beforeHead))

	code, err := r.Run(ctx, runner.CommandSpec{
		Name:   "jj",
		Args:   []string{"--repository", repoDir, "git", "fetch"},
		Dir:    repoDir,
		Stdout: u.Stdout,
		Stderr: u.Stderr,
	})
	if err != nil {
		return res, fmt.Errorf("jj git fetch (exit %d): %w", code, err)
	}
	if code != 0 {
		return res, fmt.Errorf("jj git fetch exited with code %d", code)
	}

	afterTrunk, _ := runCapture(ctx, r, repoDir, "jj", "--repository", repoDir, "log", "--no-graph", "-r", "trunk()", "-T", "commit_id")
	if afterTrunk != "" && afterTrunk != beforeTrunk {
		emptyState, emptyErr := runCapture(ctx, r, repoDir, "jj", "--repository", repoDir, "log", "--no-graph", "-r", "@", "-T", "empty")
		if emptyErr != nil {
			return res, fmt.Errorf("check jj working copy state: %w", emptyErr)
		}
		if emptyState != "true" {
			return res, errors.New("jj working copy has local changes. Commit or discard them before updating")
		}
		newCode, newErr := r.Run(ctx, runner.CommandSpec{
			Name:   "jj",
			Args:   []string{"--repository", repoDir, "new", "trunk()"},
			Dir:    repoDir,
			Stdout: u.Stdout,
			Stderr: u.Stderr,
		})
		if newErr != nil {
			return res, fmt.Errorf("jj new trunk() (exit %d): %w", newCode, newErr)
		}
		if newCode != 0 {
			return res, fmt.Errorf("jj new trunk() exited with code %d", newCode)
		}
	}

	afterHead, err := runCapture(ctx, r, repoDir, "jj", "--repository", repoDir, "log", "--no-graph", "-r", "@", "-T", "commit_id")
	if err != nil {
		return res, fmt.Errorf("read updated jj revision: %w", err)
	}

	res.AfterRev = shortRev(firstNonEmpty(afterTrunk, afterHead))
	res.Changed = (afterTrunk != "" && afterTrunk != beforeTrunk) || (afterHead != "" && afterHead != beforeHead)
	return res, nil
}

func (u *Updater) pullGit(ctx context.Context, r runner.Runner, repoDir string) (Result, error) {
	res := Result{VCS: "git"}
	safeDir := "safe.directory=" + repoDir

	beforeHead, err := runCapture(ctx, r, repoDir, "git", "-c", safeDir, "-C", repoDir, "rev-parse", "HEAD")
	if err != nil {
		return res, fmt.Errorf("read current git HEAD: %w", err)
	}
	res.BeforeRev = shortRev(beforeHead)

	code, err := r.Run(ctx, runner.CommandSpec{
		Name:   "git",
		Args:   []string{"-c", safeDir, "-C", repoDir, "pull", "--ff-only"},
		Dir:    repoDir,
		Stdout: u.Stdout,
		Stderr: u.Stderr,
	})
	if err != nil {
		return res, fmt.Errorf("git pull --ff-only (exit %d): %w", code, err)
	}
	if code != 0 {
		return res, fmt.Errorf("git pull --ff-only exited with code %d", code)
	}

	afterHead, err := runCapture(ctx, r, repoDir, "git", "-c", safeDir, "-C", repoDir, "rev-parse", "HEAD")
	if err != nil {
		return res, fmt.Errorf("read updated git HEAD: %w", err)
	}
	res.AfterRev = shortRev(afterHead)
	res.Changed = afterHead != beforeHead
	return res, nil
}

func runCapture(ctx context.Context, r runner.Runner, dir, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	code, err := r.Run(ctx, runner.CommandSpec{
		Name:   name,
		Args:   args,
		Dir:    dir,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%s %s (exit %d): %s: %w", name, strings.Join(args, " "), code, msg, err)
		}
		return "", fmt.Errorf("%s %s (exit %d): %w", name, strings.Join(args, " "), code, err)
	}
	if code != 0 {
		return "", fmt.Errorf("%s %s exited with code %d", name, strings.Join(args, " "), code)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func shortRev(rev string) string {
	rev = strings.TrimSpace(rev)
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}
