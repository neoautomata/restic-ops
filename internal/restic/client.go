package restic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

var resticUnsetEnv = []string{
	"RESTIC_REPOSITORY",
	"RESTIC_REPOSITORY_FILE",
	"RESTIC_PASSWORD",
	"RESTIC_PASSWORD_FILE",
	"RESTIC_PASSWORD_COMMAND",
	"RESTIC_CACERT",
	"RESTIC_TLS_CLIENT_CERT",
	"RESTIC_REST_USERNAME",
	"RESTIC_REST_PASSWORD",
	"RESTIC_HOST",
	"AWS_ACCESS_KEY_ID",
	"AWS_SECRET_ACCESS_KEY",
	"AWS_SESSION_TOKEN",
	"AWS_PROFILE",
	"AWS_SHARED_CREDENTIALS_FILE",
	"AWS_CONFIG_FILE",
	"AWS_ENDPOINT_URL",
	"AWS_ENDPOINT_URL_S3",
	"AWS_DEFAULT_REGION",
	"AWS_REGION",
	"AWS_CA_BUNDLE",
}

func unsetEnvCopy() []string {
	return append([]string(nil), resticUnsetEnv...)
}

// Client runs restic with configured credentials and repository settings.
type Client struct {
	repo         config.RepositoryConfig
	runner       runner.Runner
	cacheDir     string
	resolveCache func(configured string) string
}

// NewClient constructs a restic Client.
func NewClient(repo config.RepositoryConfig, r runner.Runner) *Client {
	return &Client{
		repo:         repo,
		runner:       r,
		resolveCache: detectCacheDir,
	}
}

// WithCacheDir returns a shallow copy of Client configured with an explicit restic cache directory.
func (c *Client) WithCacheDir(dir string) *Client {
	cp := *c
	cp.cacheDir = dir
	return &cp
}

func (c *Client) effectiveCacheDir() string {
	fn := c.resolveCache
	if fn == nil {
		fn = detectCacheDir
	}
	return fn(c.cacheDir)
}

func (c *Client) loadRepoURI() (string, error) {
	enforcePerm := !c.repo.AllowInsecureSecretPerms
	repoURI := strings.TrimSpace(c.repo.URI)
	if repoURI != "" {
		return repoURI, nil
	}
	uriFile := strings.TrimSpace(c.repo.URIFile)
	if uriFile == "" {
		return "", errors.New("load repository URI: uri and uri_file are empty")
	}
	rawURI, err := config.ReadSecretFile(uriFile, enforcePerm)
	if err != nil {
		return "", fmt.Errorf("load repository URI: %w", err)
	}
	repoURI = strings.TrimSpace(rawURI)
	if repoURI == "" {
		return "", fmt.Errorf("load repository URI: secret file %q is empty", filepath.Clean(uriFile))
	}
	return repoURI, nil
}

// RemoteAddress resolves the repository URI and returns its probeable TCP host:port when remote.
func (c *Client) RemoteAddress() (string, bool, error) {
	repoURI, err := c.loadRepoURI()
	if err != nil {
		return "", false, err
	}
	addr, remote := ExtractRemoteAddress(repoURI)
	return addr, remote, nil
}

func (c *Client) loadEnv() (map[string]string, error) {
	enforcePerm := !c.repo.AllowInsecureSecretPerms
	pwFile := strings.TrimSpace(c.repo.PasswordFile)
	if pwFile == "" {
		return nil, errors.New("load repository password file: path is empty")
	}
	if _, err := config.ReadSecretFile(pwFile, enforcePerm); err != nil {
		return nil, fmt.Errorf("load repository password file: %w", err)
	}

	repoURI, err := c.loadRepoURI()
	if err != nil {
		return nil, err
	}

	env := map[string]string{
		"RESTIC_REPOSITORY":    repoURI,
		"RESTIC_PASSWORD_FILE": filepath.Clean(pwFile),
	}

	s3AccessKeyFile := strings.TrimSpace(c.repo.S3AccessKeyFile)
	s3SecretKeyFile := strings.TrimSpace(c.repo.S3SecretKeyFile)
	if s3AccessKeyFile != "" || s3SecretKeyFile != "" {
		if s3AccessKeyFile == "" || s3SecretKeyFile == "" {
			return nil, errors.New("load S3 credentials: set both s3_access_key_file and s3_secret_key_file")
		}
		ak, err := config.ReadSecretFile(s3AccessKeyFile, enforcePerm)
		if err != nil {
			return nil, fmt.Errorf("load S3 access key: %w", err)
		}
		sk, err := config.ReadSecretFile(s3SecretKeyFile, enforcePerm)
		if err != nil {
			return nil, fmt.Errorf("load S3 secret key: %w", err)
		}
		env["AWS_ACCESS_KEY_ID"] = ak
		env["AWS_SECRET_ACCESS_KEY"] = sk
	}

	if cacheDir := c.effectiveCacheDir(); cacheDir != "" {
		env["RESTIC_CACHE_DIR"] = cacheDir
	}

	return env, nil
}

// Run starts restic with repository TLS flags and streams stdout and stderr.
func (c *Client) Run(ctx context.Context, subArgs []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if c.runner == nil {
		return 1, errors.New("restic runner is nil")
	}
	env, err := c.loadEnv()
	if err != nil {
		return 1, err
	}
	args := append(BuildGlobalFlags(c.repo), subArgs...)
	unsetEnv := unsetEnvCopy()
	if _, hasCacheOverride := env["RESTIC_CACHE_DIR"]; !hasCacheOverride && hasBlankAmbientCacheDir() {
		unsetEnv = append(unsetEnv, "RESTIC_CACHE_DIR")
	}
	return c.runner.Run(ctx, runner.CommandSpec{
		Name:     c.repo.ResticBinary,
		Args:     args,
		Env:      env,
		UnsetEnv: unsetEnv,
		Stdin:    stdin,
		Stdout:   stdout,
		Stderr:   stderr,
	})
}

// Capture runs restic and returns the captured stdout bytes.
func (c *Client) Capture(ctx context.Context, subArgs []string, stderr io.Writer) ([]byte, int, error) {
	var out bytes.Buffer
	code, err := c.Run(ctx, subArgs, nil, &out, stderr)
	return out.Bytes(), code, err
}

// ListSnapshotsJSON runs restic snapshots with JSON output grouped by host.
func (c *Client) ListSnapshotsJSON(ctx context.Context, stderr io.Writer) ([]byte, error) {
	out, code, err := c.Capture(ctx, []string{"--json", "snapshots", "--latest", "1", "--group-by", "host"}, stderr)
	if err != nil {
		return nil, fmt.Errorf("list restic snapshots: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("list restic snapshots: restic exited with code %d", code)
	}
	return out, nil
}

// ListLockIDs runs restic list locks and returns hexadecimal lock IDs.
func (c *Client) ListLockIDs(ctx context.Context, stderr io.Writer) ([]string, error) {
	out, code, err := c.Capture(ctx, []string{"--quiet", "--no-lock", "list", "locks"}, stderr)
	if err != nil {
		return nil, fmt.Errorf("list restic locks: %w", err)
	}
	if code != 0 {
		return nil, fmt.Errorf("list restic locks: restic exited with code %d", code)
	}
	return ParseLockIDs(out)
}

// InspectLock runs restic cat lock for id and parses its metadata.
func (c *Client) InspectLock(ctx context.Context, id string, stderr io.Writer) (LockInfo, error) {
	if !isHexID(id) {
		return LockInfo{}, fmt.Errorf("inspect lock %q: lock ID must be hexadecimal", id)
	}
	out, code, err := c.Capture(ctx, []string{"--no-lock", "cat", "lock", "--", id}, stderr)
	if err != nil {
		return LockInfo{}, fmt.Errorf("inspect lock %q: %w", id, err)
	}
	if code != 0 {
		return LockInfo{}, fmt.Errorf("inspect lock %q: restic exited with code %d", id, code)
	}
	return ParseLockInfo(id, out)
}

// Unlock runs restic unlock without acquiring a repository lock.
func (c *Client) Unlock(ctx context.Context, stdout, stderr io.Writer) (int, error) {
	return c.Run(ctx, []string{"--no-lock", "unlock"}, nil, stdout, stderr)
}

// Version runs restic version without repository credentials and returns the version token.
func (c *Client) Version(ctx context.Context, stderr io.Writer) (string, error) {
	if c.runner == nil {
		return "", errors.New("restic runner is nil")
	}
	var out bytes.Buffer
	code, err := c.runner.Run(ctx, runner.CommandSpec{
		Name:     c.repo.ResticBinary,
		Args:     []string{"version"},
		UnsetEnv: unsetEnvCopy(),
		Stdout:   &out,
		Stderr:   stderr,
	})
	if err != nil {
		return "", fmt.Errorf("query restic version (exit %d): %w", code, err)
	}
	if code != 0 {
		return "", fmt.Errorf("query restic version: restic exited with code %d", code)
	}
	ver := ParseVersion(out.Bytes())
	if ver == "" {
		return "", errors.New("parse restic version: invalid version output")
	}
	return ver, nil
}

// ErrSelfUpdateUnsupported reports that the restic binary omits the self-update command.
var ErrSelfUpdateUnsupported = errors.New("restic binary does not include self-update")

const maxSelfUpdateInspectBytes = 4096

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max > 0 {
		rem := b.max - b.buf.Len()
		if rem > 0 {
			chunk := p
			if len(chunk) > rem {
				chunk = chunk[:rem]
			}
			// bytes.Buffer.Write never returns an error.
			_, _ = b.buf.Write(chunk)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

func isSelfUpdateUnsupportedOutput(text string) bool {
	return strings.Contains(strings.ToLower(text), `unknown command "self-update"`)
}

// SupportsSelfUpdate checks whether the restic binary exposes the self-update command.
func (c *Client) SupportsSelfUpdate(ctx context.Context) (bool, error) {
	if c.runner == nil {
		return false, errors.New("restic runner is nil")
	}
	stdoutBuf := &limitedBuffer{max: maxSelfUpdateInspectBytes}
	stderrBuf := &limitedBuffer{max: maxSelfUpdateInspectBytes}
	code, err := c.runner.Run(ctx, runner.CommandSpec{
		Name:     c.repo.ResticBinary,
		Args:     []string{"self-update", "--help"},
		UnsetEnv: unsetEnvCopy(),
		Stdout:   stdoutBuf,
		Stderr:   stderrBuf,
	})
	if err == nil && code == 0 {
		return true, nil
	}
	if isSelfUpdateUnsupportedOutput(stderrBuf.String() + "\n" + stdoutBuf.String()) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check restic self-update support (exit %d): %w", code, err)
	}
	return false, fmt.Errorf("check restic self-update support: restic exited with code %d", code)
}

// SelfUpdate runs restic self-update to update the restic binary.
func (c *Client) SelfUpdate(ctx context.Context, stdout, stderr io.Writer) (int, error) {
	if c.runner == nil {
		return 1, errors.New("restic runner is nil")
	}
	stdoutBuf := &limitedBuffer{max: maxSelfUpdateInspectBytes}
	outWriter := io.Writer(stdoutBuf)
	if stdout != nil {
		outWriter = io.MultiWriter(stdoutBuf, stdout)
	}
	stderrBuf := &limitedBuffer{max: maxSelfUpdateInspectBytes}
	errWriter := io.Writer(stderrBuf)
	if stderr != nil {
		errWriter = io.MultiWriter(stderrBuf, stderr)
	}
	code, err := c.runner.Run(ctx, runner.CommandSpec{
		Name:     c.repo.ResticBinary,
		Args:     []string{"self-update"},
		UnsetEnv: unsetEnvCopy(),
		Stdout:   outWriter,
		Stderr:   errWriter,
	})
	if (err != nil || code != 0) && isSelfUpdateUnsupportedOutput(stderrBuf.String()+"\n"+stdoutBuf.String()) {
		if err != nil {
			return code, fmt.Errorf("%w: %w", ErrSelfUpdateUnsupported, err)
		}
		return code, fmt.Errorf("%w (exit %d)", ErrSelfUpdateUnsupported, code)
	}
	return code, err
}
