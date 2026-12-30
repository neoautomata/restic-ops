package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neoautomata/restic-ops/internal/runner"
)

type fakeRunner struct {
	calls []runner.CommandSpec
	fn    func(spec runner.CommandSpec) (int, error)
}

func (f *fakeRunner) Run(_ context.Context, spec runner.CommandSpec) (int, error) {
	f.calls = append(f.calls, spec)
	return f.fn(spec)
}

func makeFakeRepoDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestParseMetadataAndInstallArgs(t *testing.T) {
	t.Run("valid full metadata", func(t *testing.T) {
		raw := `
repo_dir = "/opt/src/restic-ops"
prefix = "/usr/local/bin"
config_dir = "/etc/restic"
bash_completion_dir = "/usr/share/bash-completion/completions"
template = "server"
systemd = "server"
`
		meta, err := ParseMetadata([]byte(raw))
		if err != nil {
			t.Fatalf("ParseMetadata failed: %v", err)
		}
		wantArgs := []string{
			"--prefix", "/usr/local/bin",
			"--config-dir", "/etc/restic",
			"--bash-completion-dir", "/usr/share/bash-completion/completions",
			"--template", "server",
			"--systemd-server",
		}
		if got := meta.InstallArgs(); !reflect.DeepEqual(got, wantArgs) {
			t.Fatalf("InstallArgs() = %#v, want %#v", got, wantArgs)
		}
	})

	t.Run("client systemd mode", func(t *testing.T) {
		meta, err := ParseMetadata([]byte("repo_dir = \"/srv/restic-ops\"\nsystemd = \"client\"\n"))
		if err != nil {
			t.Fatalf("ParseMetadata failed: %v", err)
		}
		wantArgs := []string{"--systemd-client"}
		if got := meta.InstallArgs(); !reflect.DeepEqual(got, wantArgs) {
			t.Fatalf("InstallArgs() = %#v, want %#v", got, wantArgs)
		}
	})

	t.Run("none systemd mode passes --no-systemd", func(t *testing.T) {
		meta, err := ParseMetadata([]byte("repo_dir = \"/srv/restic-ops\"\nsystemd = \"none\"\n"))
		if err != nil {
			t.Fatalf("ParseMetadata failed: %v", err)
		}
		wantArgs := []string{"--no-systemd"}
		if got := meta.InstallArgs(); !reflect.DeepEqual(got, wantArgs) {
			t.Fatalf("InstallArgs() = %#v, want %#v", got, wantArgs)
		}
	})

	invalidCases := []struct {
		name string
		raw  string
	}{
		{name: "missing repo_dir", raw: "prefix = \"/usr/local/bin\"\nsystemd = \"none\"\n"},
		{name: "relative repo_dir", raw: "repo_dir = \"relative/path\"\nsystemd = \"none\"\n"},
		{name: "relative prefix", raw: "repo_dir = \"/opt/repo\"\nprefix = \"bin\"\nsystemd = \"none\"\n"},
		{name: "relative config_dir", raw: "repo_dir = \"/opt/repo\"\nconfig_dir = \"etc\"\nsystemd = \"none\"\n"},
		{name: "relative bash_completion_dir", raw: "repo_dir = \"/opt/repo\"\nbash_completion_dir = \"comp\"\nsystemd = \"none\"\n"},
		{name: "invalid template", raw: "repo_dir = \"/opt/repo\"\ntemplate = \"windows\"\nsystemd = \"none\"\n"},
		{name: "missing systemd", raw: "repo_dir = \"/opt/repo\"\n"},
		{name: "empty systemd", raw: "repo_dir = \"/opt/repo\"\nsystemd = \"\"\n"},
		{name: "invalid systemd", raw: "repo_dir = \"/opt/repo\"\nsystemd = \"both\"\n"},
		{name: "unknown key", raw: "repo_dir = \"/opt/repo\"\nsystemd = \"none\"\nextra = \"nope\"\n"},
		{name: "invalid toml", raw: "repo_dir = [unclosed"},
	}
	for _, tc := range invalidCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			if _, err := ParseMetadata([]byte(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestLoadMetadataSecurityChecks(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing file returns ErrNotConfigured", func(t *testing.T) {
		_, err := LoadMetadata(filepath.Join(dir, MetadataFileName))
		if !errors.Is(err, ErrNotConfigured) {
			t.Fatalf("err = %v, want ErrNotConfigured", err)
		}
	})

	validFile := filepath.Join(dir, "valid.toml")
	if err := os.WriteFile(validFile, []byte("repo_dir = \"/opt/restic-ops\"\nsystemd = \"none\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if meta, err := LoadMetadata(validFile); err != nil || meta.RepoDir != "/opt/restic-ops" {
		t.Fatalf("LoadMetadata valid = (%+v, %v)", meta, err)
	}

	if runtime.GOOS != "windows" {
		t.Run("reject symlink", func(t *testing.T) {
			sym := filepath.Join(dir, "sym.toml")
			if err := os.Symlink(validFile, sym); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadMetadata(sym); err == nil {
				t.Fatal("expected symlink metadata rejection")
			}
		})

		t.Run("reject world-writable file", func(t *testing.T) {
			loose := filepath.Join(dir, "loose.toml")
			if err := os.WriteFile(loose, []byte("repo_dir = \"/opt/restic-ops\"\nsystemd = \"none\"\n"), 0o666); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(loose, 0o666); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadMetadata(loose); err == nil {
				t.Fatal("expected world-writable metadata rejection")
			}
		})
	}
}

func TestUpdaterPrefersJJAndHandlesStates(t *testing.T) {
	repoDir := makeFakeRepoDir(t)
	meta := &Metadata{
		RepoDir:           repoDir,
		Prefix:            "/usr/local/bin",
		ConfigDir:         "/etc/restic",
		BashCompletionDir: "/usr/share/bash-completion/completions",
		Template:          "client",
		Systemd:           "client",
	}

	t.Run("jj preferred over git and reinstalls when trunk changes", func(t *testing.T) {
		fetched := false
		rebased := false
		fr := &fakeRunner{
			fn: func(spec runner.CommandSpec) (int, error) {
				args := strings.Join(spec.Args, " ")
				switch spec.Name {
				case "jj":
					switch {
					case strings.HasSuffix(args, " root"):
						_, _ = io.WriteString(spec.Stdout, repoDir+"\n")
						return 0, nil
					case strings.Contains(args, "-r @ -T commit_id"):
						if rebased {
							_, _ = io.WriteString(spec.Stdout, "bbbbbbb9999\n")
						} else {
							_, _ = io.WriteString(spec.Stdout, "aaaaaaa1111\n")
						}
						return 0, nil
					case strings.Contains(args, "-r trunk() -T commit_id"):
						if fetched {
							_, _ = io.WriteString(spec.Stdout, "ccccccc2222\n")
						} else {
							_, _ = io.WriteString(spec.Stdout, "aaaaaaa1111\n")
						}
						return 0, nil
					case strings.HasSuffix(args, " git fetch"):
						fetched = true
						return 0, nil
					case strings.Contains(args, "-r @ -T empty"):
						_, _ = io.WriteString(spec.Stdout, "true\n")
						return 0, nil
					case strings.HasSuffix(args, " new trunk()"):
						rebased = true
						return 0, nil
					}
				case "bash":
					return 0, nil
				}
				t.Fatalf("unexpected command: %s %v", spec.Name, spec.Args)
				return 1, errors.New("unexpected")
			},
		}

		u := &Updater{
			Runner:   fr,
			LookPath: func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
			Stdout:   &bytes.Buffer{},
			Stderr:   &bytes.Buffer{},
		}
		res, err := u.Run(context.Background(), meta, Options{})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.VCS != "jj" || !res.Changed || !res.Reinstalled || res.BeforeRev != "aaaaaaa" || res.AfterRev != "ccccccc" {
			t.Fatalf("unexpected result: %+v", res)
		}
		last := fr.calls[len(fr.calls)-1]
		if last.Name != "bash" || last.Args[0] != filepath.Join(repoDir, "install.sh") {
			t.Fatalf("expected final call to bash install.sh, got %+v", last)
		}
		wantTail := meta.InstallArgs()
		if !reflect.DeepEqual(last.Args[1:], wantTail) {
			t.Fatalf("install.sh args = %v, want %v", last.Args[1:], wantTail)
		}
	})

	t.Run("jj no changes skips install.sh", func(t *testing.T) {
		fr := &fakeRunner{
			fn: func(spec runner.CommandSpec) (int, error) {
				args := strings.Join(spec.Args, " ")
				if spec.Name != "jj" {
					t.Fatalf("unexpected non-jj command: %s %v", spec.Name, spec.Args)
				}
				switch {
				case strings.HasSuffix(args, " root"):
					_, _ = io.WriteString(spec.Stdout, repoDir+"\n")
				case strings.Contains(args, "-T commit_id"):
					_, _ = io.WriteString(spec.Stdout, "aaaaaaa1111\n")
				case strings.HasSuffix(args, " git fetch"):
				default:
					t.Fatalf("unexpected jj command: %v", spec.Args)
				}
				return 0, nil
			},
		}

		u := &Updater{
			Runner:   fr,
			LookPath: func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
			Stdout:   &bytes.Buffer{},
			Stderr:   &bytes.Buffer{},
		}
		res, err := u.Run(context.Background(), meta, Options{})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.VCS != "jj" || res.Changed || res.Reinstalled {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("jj dirty working copy fails closed", func(t *testing.T) {
		fetched := false
		fr := &fakeRunner{
			fn: func(spec runner.CommandSpec) (int, error) {
				args := strings.Join(spec.Args, " ")
				switch {
				case strings.HasSuffix(args, " root"):
					_, _ = io.WriteString(spec.Stdout, repoDir+"\n")
				case strings.Contains(args, "-r @ -T commit_id"):
					_, _ = io.WriteString(spec.Stdout, "aaaaaaa1111\n")
				case strings.Contains(args, "-r trunk() -T commit_id"):
					if fetched {
						_, _ = io.WriteString(spec.Stdout, "bbbbbbb2222\n")
					} else {
						_, _ = io.WriteString(spec.Stdout, "aaaaaaa1111\n")
					}
				case strings.HasSuffix(args, " git fetch"):
					fetched = true
				case strings.Contains(args, "-r @ -T empty"):
					_, _ = io.WriteString(spec.Stdout, "false\n")
				default:
					t.Fatalf("unexpected command: %s %v", spec.Name, spec.Args)
				}
				return 0, nil
			},
		}

		u := &Updater{
			Runner:   fr,
			LookPath: func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
			Stdout:   &bytes.Buffer{},
			Stderr:   &bytes.Buffer{},
		}
		if _, err := u.Run(context.Background(), meta, Options{}); err == nil || !strings.Contains(err.Error(), "local changes") {
			t.Fatalf("expected local changes error, got %v", err)
		}
	})

	t.Run("falls back to git when jj is unavailable", func(t *testing.T) {
		pulled := false
		fr := &fakeRunner{
			fn: func(spec runner.CommandSpec) (int, error) {
				args := strings.Join(spec.Args, " ")
				switch spec.Name {
				case "git":
					switch {
					case strings.HasSuffix(args, "rev-parse --show-toplevel"):
						_, _ = io.WriteString(spec.Stdout, repoDir+"\n")
					case strings.HasSuffix(args, "rev-parse HEAD"):
						if pulled {
							_, _ = io.WriteString(spec.Stdout, "2222222abcdef\n")
						} else {
							_, _ = io.WriteString(spec.Stdout, "1111111abcdef\n")
						}
					case strings.HasSuffix(args, "pull --ff-only"):
						pulled = true
					default:
						t.Fatalf("unexpected git command: %v", spec.Args)
					}
					return 0, nil
				case "bash":
					return 0, nil
				}
				t.Fatalf("unexpected command: %s %v", spec.Name, spec.Args)
				return 1, errors.New("unexpected")
			},
		}

		u := &Updater{
			Runner: fr,
			LookPath: func(bin string) (string, error) {
				if bin == "jj" {
					return "", exec.ErrNotFound
				}
				return "/usr/bin/" + bin, nil
			},
			Stdout: &bytes.Buffer{},
			Stderr: &bytes.Buffer{},
		}
		res, err := u.Run(context.Background(), meta, Options{})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.VCS != "git" || !res.Changed || !res.Reinstalled || res.BeforeRev != "1111111" || res.AfterRev != "2222222" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("force runs install.sh even without changes", func(t *testing.T) {
		fr := &fakeRunner{
			fn: func(spec runner.CommandSpec) (int, error) {
				args := strings.Join(spec.Args, " ")
				switch spec.Name {
				case "git":
					switch {
					case strings.HasSuffix(args, "rev-parse --show-toplevel"):
						_, _ = io.WriteString(spec.Stdout, repoDir+"\n")
					case strings.HasSuffix(args, "rev-parse HEAD"):
						_, _ = io.WriteString(spec.Stdout, "1111111abcdef\n")
					case strings.HasSuffix(args, "pull --ff-only"):
					}
					return 0, nil
				case "bash":
					return 0, nil
				}
				return 1, errors.New("unexpected")
			},
		}

		u := &Updater{
			Runner: fr,
			LookPath: func(bin string) (string, error) {
				if bin == "jj" {
					return "", exec.ErrNotFound
				}
				return "/usr/bin/" + bin, nil
			},
			Stdout: &bytes.Buffer{},
			Stderr: &bytes.Buffer{},
		}
		res, err := u.Run(context.Background(), meta, Options{Force: true})
		if err != nil {
			t.Fatalf("Run(Force) failed: %v", err)
		}
		if res.Changed || !res.Reinstalled {
			t.Fatalf("expected Changed=false Reinstalled=true, got %+v", res)
		}
	})
}

func TestUpdaterRealGitIntegration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh integration test is Unix-only")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found in PATH")
	}

	base := t.TempDir()
	remoteDir := filepath.Join(base, "remote.git")
	workDir := filepath.Join(base, "work")
	cloneDir := filepath.Join(base, "clone")
	markerFile := filepath.Join(base, "install-args.txt")

	runShell := func(script string) {
		t.Helper()
		cmd := exec.Command("bash", "-euo", "pipefail", "-c", script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shell setup failed: %v\n%s", err, out)
		}
	}

	runShell(`
git init --bare -q "` + remoteDir + `"
git clone -q "` + remoteDir + `" "` + workDir + `"
git -C "` + workDir + `" config user.email "test@example.com"
git -C "` + workDir + `" config user.name "Test"
cat > "` + workDir + `/install.sh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "` + markerFile + `"
EOF
chmod 0755 "` + workDir + `/install.sh"
git -C "` + workDir + `" add install.sh
git -C "` + workDir + `" commit -q -m "initial"
git -C "` + workDir + `" push -q origin HEAD
git clone -q "` + remoteDir + `" "` + cloneDir + `"
`)

	meta := &Metadata{
		RepoDir:           cloneDir,
		Prefix:            "/opt/bin",
		ConfigDir:         "/etc/restic",
		BashCompletionDir: "/usr/share/bash-completion/completions",
		Template:          "auto",
		Systemd:           "none",
	}
	u := &Updater{
		Runner: runner.ExecRunner{},
		LookPath: func(bin string) (string, error) {
			if bin == "jj" {
				return "", exec.ErrNotFound
			}
			return exec.LookPath(bin)
		},
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
	}

	// First run: already up to date.
	res, err := u.Run(context.Background(), meta, Options{})
	if err != nil {
		t.Fatalf("first Run failed: %v", err)
	}
	if res.VCS != "git" || res.Changed || res.Reinstalled {
		t.Fatalf("first Run = %+v, want git Changed=false Reinstalled=false", res)
	}
	if _, err := os.Stat(markerFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("install.sh should not have run when up to date")
	}

	// Push a new commit to the remote.
	runShell(`
printf 'v2\n' > "` + workDir + `/version.txt"
git -C "` + workDir + `" add version.txt
git -C "` + workDir + `" commit -q -m "v2"
git -C "` + workDir + `" push -q origin HEAD
`)

	// Second run: pulls commit and runs install.sh with saved args.
	res, err = u.Run(context.Background(), meta, Options{})
	if err != nil {
		t.Fatalf("second Run failed: %v", err)
	}
	if res.VCS != "git" || !res.Changed || !res.Reinstalled || res.BeforeRev == res.AfterRev {
		t.Fatalf("second Run = %+v, want Changed=true Reinstalled=true", res)
	}
	gotArgsRaw, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatalf("read markerFile: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(gotArgsRaw)), "\n")
	if !reflect.DeepEqual(gotArgs, meta.InstallArgs()) {
		t.Fatalf("install.sh received args %v, want %v", gotArgs, meta.InstallArgs())
	}
}

func TestStateLoadSaveAndCooldown(t *testing.T) {
	dir := t.TempDir()
	path := StatePath(dir)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	st, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState missing failed: %v", err)
	}
	if !NeedsCheck(st, now, 24*time.Hour, false) {
		t.Fatal("expected zero state to need check")
	}

	saved := State{
		VCS:       "jj",
		Revision:  "abc1234",
		CheckedAt: now,
		UpdatedAt: now,
	}
	if err := SaveState(path, saved); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState failed: %v", err)
	}
	if loaded.VCS != "jj" || loaded.Revision != "abc1234" || !loaded.CheckedAt.Equal(now) {
		t.Fatalf("loaded state mismatch: %+v", loaded)
	}

	if NeedsCheck(loaded, now.Add(23*time.Hour), 24*time.Hour, false) {
		t.Fatal("expected cooldown to skip check before interval elapses")
	}
	if !NeedsCheck(loaded, now.Add(24*time.Hour), 24*time.Hour, false) {
		t.Fatal("expected check to be due at interval boundary")
	}
	if !NeedsCheck(loaded, now.Add(time.Minute), 24*time.Hour, true) {
		t.Fatal("expected force=true to bypass cooldown")
	}

	if runtime.GOOS != "windows" {
		sym := filepath.Join(dir, "sym-state.json")
		if err := os.Symlink(path, sym); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadState(sym); err == nil {
			t.Fatal("expected LoadState to reject symlink")
		}
		if err := SaveState(sym, saved); err == nil {
			t.Fatal("expected SaveState to reject symlink")
		}
	}
}
