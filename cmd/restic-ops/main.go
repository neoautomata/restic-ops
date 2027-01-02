package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/neoautomata/restic-ops/examples"
	"github.com/neoautomata/restic-ops/internal/completion"
	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/detect"
	"github.com/neoautomata/restic-ops/internal/ops"
	"github.com/neoautomata/restic-ops/internal/restic"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/selfupdate"
	"github.com/neoautomata/restic-ops/internal/telemetry"
)

const resticMinUnlockAge = 30 * time.Minute

// version stores an optional build-time override set via -ldflags="-X main.version=...".
var version = ""

func effectiveVersion() string {
	info, ok := debug.ReadBuildInfo()
	return resolveVersion(version, info, ok)
}

func resolveVersion(explicit string, info *debug.BuildInfo, hasInfo bool) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if !hasInfo || info == nil {
		return "dev"
	}

	var vcsTime, vcsRev string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.time":
			vcsTime = strings.TrimSpace(setting.Value)
		case "vcs.revision":
			vcsRev = strings.TrimSpace(setting.Value)
		}
	}

	if len(vcsRev) > 7 {
		vcsRev = vcsRev[:7]
	}

	var stamp string
	if vcsTime != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, vcsTime); err == nil {
			stamp = parsed.UTC().Format("2006.01.02_1504")
		}
	}

	switch {
	case stamp != "" && vcsRev != "":
		return stamp + "-" + vcsRev
	case stamp != "":
		return stamp
	case vcsRev != "":
		return "dev-" + vcsRev
	default:
		return "dev"
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

type onceStringFlag struct {
	name        string
	value       string
	set         bool
	rejectEmpty bool
}

func (f *onceStringFlag) String() string { return f.value }

func (f *onceStringFlag) Set(val string) error {
	if f.set {
		return fmt.Errorf("pass --%s only once", f.name)
	}
	if f.rejectEmpty && strings.TrimSpace(val) == "" {
		return fmt.Errorf("--%s must not be empty", f.name)
	}
	f.value = val
	f.set = true
	return nil
}

type onceIntFlag struct {
	name  string
	value int
	set   bool
}

func (f *onceIntFlag) String() string { return strconv.Itoa(f.value) }

func (f *onceIntFlag) Set(val string) error {
	if f.set {
		return fmt.Errorf("pass --%s only once", f.name)
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return fmt.Errorf("parse --%s: %w", f.name, err)
	}
	f.value = n
	f.set = true
	return nil
}

type onceBoolFlag struct {
	name  string
	value bool
	set   bool
}

func (f *onceBoolFlag) String() string   { return strconv.FormatBool(f.value) }
func (f *onceBoolFlag) IsBoolFlag() bool { return true }

func (f *onceBoolFlag) Set(val string) error {
	if f.set {
		return fmt.Errorf("pass --%s only once", f.name)
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		return fmt.Errorf("parse --%s: %w", f.name, err)
	}
	f.value = b
	f.set = true
	return nil
}

type stringListFlag struct {
	name   string
	values []string
}

func (s *stringListFlag) String() string { return strings.Join(s.values, ",") }
func (s *stringListFlag) Set(val string) error {
	if strings.TrimSpace(val) == "" {
		return fmt.Errorf("--%s must not be empty", s.name)
	}
	s.values = append(s.values, val)
	return nil
}

func writeErrf(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	// Diagnostic stderr writes are best-effort because no recovery path exists when stderr fails.
	_, _ = fmt.Fprintf(w, format, args...)
}

func writeStdout(stdout, stderr io.Writer, text string) bool {
	if _, err := io.WriteString(stdout, text); err != nil {
		writeErrf(stderr, "ERROR: write output: %v\n", err)
		return false
	}
	return true
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	globalFlags := flag.NewFlagSet("restic-ops", flag.ContinueOnError)
	globalFlags.SetOutput(stderr)

	configFlag := &onceStringFlag{
		name:        "config",
		value:       config.DefaultConfigPath(),
		rejectEmpty: true,
	}
	versionFlag := &onceBoolFlag{name: "version"}
	quietFlag := &onceBoolFlag{name: "quiet"}

	globalFlags.Var(configFlag, "config", "Path to config.toml")
	globalFlags.Var(versionFlag, "version", "Print restic-ops version and exit")
	globalFlags.Var(quietFlag, "quiet", "Disable console output mirroring while keeping log files and remote logs")
	globalFlags.Usage = func() {
		printUsage(stderr)
	}

	if err := globalFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if versionFlag.value {
		if configFlag.set || quietFlag.set {
			writeErrf(stderr, "ERROR: Do not combine --version with --config or --quiet.\n")
			return 2
		}
		if globalFlags.NArg() > 0 {
			writeErrf(stderr, "ERROR: --version does not accept arguments: %s\n", strings.Join(globalFlags.Args(), " "))
			return 2
		}
		if !writeStdout(stdout, stderr, fmt.Sprintf("restic-ops %s (%s/%s)\n", effectiveVersion(), runtime.GOOS, runtime.GOARCH)) {
			return 1
		}
		return 0
	}

	rest := globalFlags.Args()
	if len(rest) == 0 {
		printUsage(stderr)
		return 2
	}

	configPath := configFlag.value
	quiet := quietFlag.value
	subcmd := rest[0]
	subArgs := rest[1:]

	switch subcmd {
	case "help":
		if _, code, ok := parseSubcommandFlags("help", "Usage: restic-ops help", subArgs, nil, false, stderr); !ok {
			return code
		}
		if !writeStdout(stdout, stderr, usageText()) {
			return 1
		}
		return 0

	case "init-config":
		return runInitConfig(subArgs, stdout, stderr)

	case "completion":
		return runCompletionCommand(subArgs, stdout, stderr)

	case "__complete":
		return runDynamicComplete(configPath, subArgs, stdout, stderr)

	case "validate":
		suggestFlag := &onceBoolFlag{name: "suggest"}
		applyExcludesFlag := &onceBoolFlag{name: "apply-excludes"}
		if _, code, ok := parseSubcommandFlags("validate", "Usage: restic-ops validate [--suggest] [--apply-excludes]", subArgs, func(fs *flag.FlagSet) {
			fs.Var(suggestFlag, "suggest", "Suggest missing config keys, starter excludes, detected directories, and hook improvements")
			fs.Var(applyExcludesFlag, "apply-excludes", "Add missing starter excludes to config.toml and sort backup.excludes alphabetically")
		}, false, stderr); !ok {
			return code
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			writeErrf(stderr, "ERROR: %v\n", err)
			return 1
		}
		code := runValidate(cfg, stdout, stderr)
		if code == 0 && (applyExcludesFlag.value || suggestFlag.value) {
			host := detect.Inspect(detect.DefaultProbe())
			if applyExcludesFlag.value {
				res, applyErr := detect.ApplySuggestedExcludes(configPath, cfg, host)
				if applyErr != nil {
					writeErrf(stderr, "ERROR: %v\n", applyErr)
					return 1
				}
				var msg string
				switch {
				case !res.Changed:
					msg = fmt.Sprintf("backup.excludes in %s is up to date and sorted (%d exclude(s)).\n", configPath, res.Total)
				case len(res.Added) > 0:
					msg = fmt.Sprintf("Updated %s: added %d recommended exclude(s) from template %q and sorted %d total exclude(s).\n", configPath, len(res.Added), res.Template, res.Total)
				default:
					msg = fmt.Sprintf("Updated %s: sorted %d exclude(s) in backup.excludes.\n", configPath, res.Total)
				}
				if !writeStdout(stdout, stderr, msg) {
					return 1
				}
			}
			if suggestFlag.value {
				suggestions := detect.SuggestConfig(cfg, host)
				if !writeStdout(stdout, stderr, detect.FormatSuggestions(suggestions)) {
					return 1
				}
			}
		}
		return code

	case "inspect":
		return runInspectCommand(configPath, subArgs, stdout, stderr)

	case "backup":
		profileFlag := &onceStringFlag{name: "profile", rejectEmpty: true}
		if _, code, ok := parseSubcommandFlags("backup", "Usage: restic-ops backup [--profile <name>]", subArgs, func(fs *flag.FlagSet) {
			fs.Var(profileFlag, "profile", "Named backup profile from [backup.profiles.<name>]")
		}, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Backup(ctx, profileFlag.value)
		})

	case "daily":
		if _, code, ok := parseSubcommandFlags("daily", "Usage: restic-ops daily", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Daily(ctx)
		})

	case "forget":
		if _, code, ok := parseSubcommandFlags("forget", "Usage: restic-ops forget", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Forget(ctx)
		})

	case "check":
		return runCheckCommand(configPath, quiet, subArgs, stdout, stderr)

	case "mirror":
		targetFlag := &onceStringFlag{name: "target", rejectEmpty: true}
		if _, code, ok := parseSubcommandFlags("mirror", "Usage: restic-ops mirror [--target <name>]", subArgs, func(fs *flag.FlagSet) {
			fs.Var(targetFlag, "target", "Run only one named mirror target")
		}, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Mirror(ctx, targetFlag.value)
		})

	case "export-metrics":
		if _, code, ok := parseSubcommandFlags("export-metrics", "Usage: restic-ops export-metrics", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.ExportMetrics(ctx)
		})

	case "unlock-stale":
		if _, code, ok := parseSubcommandFlags("unlock-stale", "Usage: restic-ops unlock-stale", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.UnlockStale(ctx)
		})

	case "self-update":
		if _, code, ok := parseSubcommandFlags("self-update", "Usage: restic-ops self-update", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.SelfUpdate(ctx)
		})

	case "update":
		return runUpdateCommand(configPath, subArgs, stdout, stderr)

	case "tools":
		return runToolsCommand(configPath, quiet, subArgs, stdout, stderr)

	case "audit":
		return runAuditCommand(configPath, quiet, subArgs, stdout, stderr)

	case "rewrite":
		return runRewriteCommand(configPath, quiet, subArgs, stdout, stderr)

	case "restic":
		if len(subArgs) > 0 && subArgs[0] == "--" {
			subArgs = subArgs[1:]
		}
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.ResticPassthrough(ctx, subArgs, stdin, stdout, stderr)
		})

	default:
		writeErrf(stderr, "ERROR: unknown subcommand %q\n\n", subcmd)
		printUsage(stderr)
		return 2
	}
}

func parseSubcommandFlags(
	name string,
	usage string,
	args []string,
	configure func(*flag.FlagSet),
	allowPositional bool,
	stderr io.Writer,
) ([]string, int, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	if configure != nil {
		configure(fs)
	}
	fs.Usage = func() {
		writeErrf(stderr, "%s\n", usage)
		hasFlags := false
		fs.VisitAll(func(*flag.Flag) {
			hasFlags = true
		})
		if hasFlags {
			writeErrf(stderr, "\nFlags:\n")
			fs.PrintDefaults()
		}
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, 0, false
		}
		return nil, 2, false
	}
	if !allowPositional && fs.NArg() > 0 {
		writeErrf(stderr, "ERROR: %s does not accept positional arguments: %s\n", name, strings.Join(fs.Args(), " "))
		fs.Usage()
		return nil, 2, false
	}
	return fs.Args(), 0, true
}

func notifyShutdownContext(parent context.Context) (context.Context, func(), func() os.Signal) {
	ctx, cancel := context.WithCancel(parent)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, shutdownSignals()...)

	var (
		mu       sync.Mutex
		received os.Signal
	)
	done := make(chan struct{})

	go func() {
		select {
		case sig := <-ch:
			// Stop signal capture immediately so a second signal ends the process through the OS default handler.
			signal.Stop(ch)
			mu.Lock()
			received = sig
			mu.Unlock()
			cancel()
		case <-done:
		case <-ctx.Done():
		}
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			signal.Stop(ch)
			close(done)
			cancel()
		})
	}
	getSignal := func() os.Signal {
		mu.Lock()
		defer mu.Unlock()
		return received
	}
	return ctx, stop, getSignal
}

func runWithService(
	configPath string,
	quiet bool,
	stdout, stderr io.Writer,
	action func(ctx context.Context, svc *ops.Service) (int, error),
) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 1
	}
	return runWithLoadedService(cfg, configPath, quiet, stdout, stderr, action)
}

func runWithLoadedService(
	cfg *config.Config,
	configPath string,
	quiet bool,
	stdout, stderr io.Writer,
	action func(ctx context.Context, svc *ops.Service) (int, error),
) int {
	ctx, stop, getSignal := notifyShutdownContext(context.Background())
	defer stop()

	svc, err := buildService(cfg, configPath, quiet, stdout, stderr)
	if err != nil {
		writeErrf(stderr, "ERROR: initialize service: %v\n", err)
		return 1
	}

	code, err := action(ctx, svc)
	return finish(code, err, getSignal(), stderr)
}

func runInitConfig(args []string, stdout, stderr io.Writer) int {
	tmplFlag := &onceStringFlag{name: "template", value: "auto", rejectEmpty: true}
	detectFlag := &onceBoolFlag{name: "detect"}
	configDirFlag := &onceStringFlag{name: "config-dir", rejectEmpty: true}
	outFlag := &onceStringFlag{name: "output", rejectEmpty: true}

	usage := "Usage: restic-ops init-config [--template <name>] [--detect] [--config-dir <dir>] [--output <path>]"
	if _, code, ok := parseSubcommandFlags("init-config", usage, args, func(fs *flag.FlagSet) {
		fs.Var(tmplFlag, "template", fmt.Sprintf("Starter template (auto, %s)", strings.Join(examples.TemplateNames(), ", ")))
		fs.Var(detectFlag, "detect", "Detect template and non-empty directories on this host")
		fs.Var(configDirFlag, "config-dir", "Override the configuration directory inside the generated template")
		fs.Var(outFlag, "output", "Write template to this file instead of stdout")
	}, false, stderr); !ok {
		return code
	}

	tmpl := tmplFlag.value
	detectHost := detectFlag.value
	configDir := configDirFlag.value
	outPath := outFlag.value
	if outFlag.set && strings.TrimSpace(outPath) == "-" {
		writeErrf(stderr, "ERROR: --output cannot be \"-\". Omit --output to write to stdout.\n")
		return 2
	}

	var data []byte
	var err error
	var detectedRes *detect.Result
	opts := detect.RenderOptions{
		TemplateOverride: tmpl,
		ConfigDir:        configDir,
	}
	if detectHost || tmpl == "auto" {
		res := detect.Inspect(detect.DefaultProbe())
		detectedRes = &res
		data, err = detect.RenderConfigWithOptions(res, opts)
	} else if strings.TrimSpace(configDir) != "" {
		res := detect.Result{
			Template: tmpl,
			Reason:   "selected explicitly",
		}
		data, err = detect.RenderConfigWithOptions(res, opts)
	} else {
		data, err = examples.Template(tmpl)
	}
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 2
	}

	if !outFlag.set {
		if _, err := stdout.Write(data); err != nil {
			writeErrf(stderr, "ERROR: write output: %v\n", err)
			return 1
		}
		return 0
	}

	if err := writeFileExclusive(outPath, data, 0o640); err != nil {
		if errors.Is(err, os.ErrExist) {
			writeErrf(stderr, "ERROR: file %q already exists\n", outPath)
			return 1
		}
		writeErrf(stderr, "ERROR: write %q: %v\n", outPath, err)
		return 1
	}

	var b strings.Builder
	if detectedRes != nil {
		selected := detectedRes.Template
		if tmpl != "" && tmpl != "auto" {
			selected = tmpl
		}
		fmt.Fprintf(&b, "Detected template: %s (%s)\n", selected, detectedRes.Reason)
		fmt.Fprintf(&b, "Auto-populated %d existing backup targets\n", len(detectedRes.ExistingTargets))
	}
	fmt.Fprintf(&b, "Wrote starter config to %s\n", outPath)
	fmt.Fprintf(&b, "IMPORTANT: Review and edit %s before scheduling backups.\n", outPath)
	if !writeStdout(stdout, stderr, b.String()) {
		return 1
	}
	return 0
}

func runCompletionCommand(args []string, stdout, stderr io.Writer) int {
	const usage = "Usage: restic-ops completion <bash>"
	if len(args) == 0 {
		writeErrf(stderr, "%s\n", usage)
		return 2
	}
	if args[0] == "-h" || args[0] == "-help" || args[0] == "--help" {
		writeErrf(stderr, "%s\n\nShells:\n  bash  Print Bash tab-completion script to stdout\n", usage)
		return 0
	}

	shell := args[0]
	shellArgs := args[1:]

	switch shell {
	case "bash":
		if _, code, ok := parseSubcommandFlags("completion bash", "Usage: restic-ops completion bash", shellArgs, nil, false, stderr); !ok {
			return code
		}
		if !writeStdout(stdout, stderr, completion.Bash(examples.TemplateNames())) {
			return 1
		}
		return 0
	default:
		writeErrf(stderr, "ERROR: unsupported completion shell %q (expected bash)\n%s\n", shell, usage)
		return 2
	}
}

func runUpdateCommand(configPath string, args []string, stdout, stderr io.Writer) int {
	forceFlag := &onceBoolFlag{name: "force"}
	if _, code, ok := parseSubcommandFlags("update", "Usage: restic-ops update [--force]", args, func(fs *flag.FlagSet) {
		fs.Var(forceFlag, "force", "Re-run install.sh even when the repository has no new changes")
	}, false, stderr); !ok {
		return code
	}

	if runtime.GOOS == "windows" {
		writeErrf(stderr, "ERROR: restic-ops update via install.sh is supported on Unix hosts only.\n")
		return 1
	}

	metaPath := selfupdate.MetadataPath(configPath)
	meta, err := selfupdate.LoadMetadata(metaPath)
	if err != nil {
		if errors.Is(err, selfupdate.ErrNotConfigured) {
			writeErrf(stderr, "ERROR: Self-update is not configured (%s not found). Re-run install.sh from a jj or git repository to enable it.\n", metaPath)
			return 1
		}
		writeErrf(stderr, "ERROR: %v\n", err)
		return 1
	}

	ctx, stop, getSignal := notifyShutdownContext(context.Background())
	defer stop()

	u := &selfupdate.Updater{
		Runner: runner.ExecRunner{},
		Stdout: stdout,
		Stderr: stderr,
	}
	res, err := u.Run(ctx, meta, selfupdate.Options{Force: forceFlag.value})
	if err != nil {
		return finish(1, err, getSignal(), stderr)
	}
	if cfg, cfgErr := config.Load(configPath); cfgErr == nil {
		statePath := selfupdate.StatePath(cfg.Runtime.LogDir)
		prevState, _ := selfupdate.LoadState(statePath)
		now := time.Now().UTC()
		nextState := selfupdate.State{
			VCS:       res.VCS,
			Revision:  res.AfterRev,
			CheckedAt: now,
			UpdatedAt: prevState.UpdatedAt,
		}
		if res.Reinstalled {
			nextState.UpdatedAt = now
		}
		_ = selfupdate.SaveState(statePath, nextState)
	}
	if !res.Reinstalled {
		if !writeStdout(stdout, stderr, fmt.Sprintf("restic-ops is already up to date (%s %s).\n", res.VCS, res.AfterRev)) {
			return 1
		}
		return 0
	}
	if res.Changed {
		if !writeStdout(stdout, stderr, fmt.Sprintf("Updated restic-ops (%s %s -> %s).\n", res.VCS, res.BeforeRev, res.AfterRev)) {
			return 1
		}
	} else {
		if !writeStdout(stdout, stderr, fmt.Sprintf("Reinstalled restic-ops (%s %s).\n", res.VCS, res.AfterRev)) {
			return 1
		}
	}
	return 0
}

func runDynamicComplete(configPath string, args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 || len(args) > 2 {
		return 2
	}
	kind := args[0]
	profile := ""
	if len(args) == 2 {
		profile = args[1]
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return 1
	}

	items := dynamicCompleteItems(cfg, kind, profile)
	if len(items) == 0 {
		return 0
	}
	var b strings.Builder
	for _, item := range items {
		b.WriteString(item)
		b.WriteByte('\n')
	}
	if !writeStdout(stdout, stderr, b.String()) {
		return 1
	}
	return 0
}

func dynamicCompleteItems(cfg *config.Config, kind, profile string) []string {
	switch kind {
	case "profiles":
		return sortedProfileNames(cfg.Backup.Profiles)
	case "mirrors":
		names := make([]string, 0, len(cfg.Mirrors))
		for name, m := range cfg.Mirrors {
			if m.Enabled {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return names
	case "targets":
		report, err := cfg.BuildInspectReport(profile)
		if err != nil {
			return nil
		}
		return uniqueSortedStrings(report.Targets)
	case "hooks":
		report, err := cfg.BuildInspectReport(profile)
		if err != nil {
			return nil
		}
		names := make([]string, 0, len(report.Hooks))
		for _, h := range report.Hooks {
			names = append(names, h.Name)
		}
		return uniqueSortedStrings(names)
	case "dropins":
		report, err := cfg.BuildInspectReport("")
		if err != nil {
			return nil
		}
		names := make([]string, 0, len(report.DropIns))
		for _, d := range report.DropIns {
			names = append(names, d.Name)
		}
		return uniqueSortedStrings(names)
	default:
		return nil
	}
}

func uniqueSortedStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		val := strings.TrimSpace(raw)
		if val == "" {
			continue
		}
		if _, exists := seen[val]; exists {
			continue
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}
	sort.Strings(out)
	return out
}

type syncWriteCloser interface {
	io.WriteCloser
	Sync() error
}

func writeFileExclusive(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	return writeAndSyncFile(f, path, data, os.Remove)
}

func writeAndSyncFile(f syncWriteCloser, path string, data []byte, remove func(string) error) error {
	removeIncomplete := func() error {
		if err := remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove incomplete file %q: %w", path, err)
		}
		return nil
	}
	if _, err := f.Write(data); err != nil {
		// Close before removing the file because the write error already takes precedence.
		_ = f.Close()
		return errors.Join(err, removeIncomplete())
	}
	if err := f.Sync(); err != nil {
		// Close before removing the file because the sync error already takes precedence.
		_ = f.Close()
		return errors.Join(err, removeIncomplete())
	}
	if err := f.Close(); err != nil {
		return errors.Join(err, removeIncomplete())
	}
	return nil
}

func runValidate(cfg *config.Config, stdout, stderr io.Writer) int {
	return runValidateForOS(cfg, runtime.GOOS, stdout, stderr)
}

func runValidateForOS(cfg *config.Config, goos string, stdout, stderr io.Writer) int {
	var errs []error

	// Validate dropin_dir permissions even when callers invoke runValidate directly.
	if dir := strings.TrimSpace(cfg.Runtime.DropInDir); dir != "" {
		if err := config.CheckDropInDirPerm(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}

	profileNames := sortedProfileNames(cfg.Backup.Profiles)
	if goos == "windows" {
		if cfg.Maintenance.Chown.Enabled {
			errs = append(errs, errors.New("maintenance.chown cannot run on Windows"))
		}
		if cfg.Backup.PostChown.Enabled {
			errs = append(errs, errors.New("backup.post_chown cannot run on Windows"))
		}
		for _, name := range profileNames {
			if cfg.Backup.Profiles[name].PostChown.Enabled {
				errs = append(errs, fmt.Errorf("backup.profiles.%s.post_chown cannot run on Windows", name))
			}
		}
	}

	for _, p := range cfg.Backup.ExcludeFiles {
		if err := checkExcludeFile("backup.exclude_files", p); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range profileNames {
		label := fmt.Sprintf("backup.profiles.%s.exclude_files", name)
		for _, p := range cfg.Backup.Profiles[name].ExcludeFiles {
			if err := checkExcludeFile(label, p); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if rewriteCfgPath := strings.TrimSpace(cfg.Maintenance.Rewrite.ConfigFile); rewriteCfgPath != "" {
		if _, err := config.LoadRewriteConfig(rewriteCfgPath); err != nil {
			errs = append(errs, fmt.Errorf("maintenance.rewrite.config_file: %w", err))
		}
	}

	enforcePerm := !cfg.Repository.AllowInsecureSecretPerms
	uriPath := ""
	if strings.TrimSpace(cfg.Repository.URIFile) != "" {
		uriPath = filepath.Clean(cfg.Repository.URIFile)
	}
	for _, p := range cfg.SecretFiles() {
		val, err := config.ReadSecretFile(p, enforcePerm)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if uriPath != "" && p == uriPath && strings.TrimSpace(val) == "" {
			errs = append(errs, fmt.Errorf("repository.uri_file %q is empty", p))
		}
	}

	checkCA := func(label, caFile string) {
		if strings.TrimSpace(caFile) == "" {
			return
		}
		if _, err := telemetry.NewHTTPClient(caFile, false, time.Second); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", label, err))
		}
	}
	checkCA("repository.ca_cert_file", cfg.Repository.CACertFile)
	if cfg.Telemetry.Metrics.Enabled {
		checkCA("telemetry.metrics.ca_cert_file", cfg.Telemetry.Metrics.CACertFile)
	}
	if cfg.Telemetry.Logs.Enabled {
		checkCA("telemetry.logs.ca_cert_file", cfg.Telemetry.Logs.CACertFile)
	}
	if cfg.Hooks.OPNsense.Enabled {
		checkCA("hooks.opnsense.ca_cert_file", cfg.Hooks.OPNsense.CACertFile)
	}
	if cfg.Hooks.VictoriaMetrics.Enabled {
		checkCA("hooks.victoriametrics.ca_cert_file", cfg.Hooks.VictoriaMetrics.CACertFile)
	}
	if cfg.Hooks.VictoriaLogs.Enabled {
		checkCA("hooks.victorialogs.ca_cert_file", cfg.Hooks.VictoriaLogs.CACertFile)
	}

	if cfg.Tools.Managed {
		toolsDir := filepath.Clean(cfg.Tools.Dir)
		if info, err := os.Lstat(toolsDir); err == nil {
			if modeErr := checkToolsDirMode(cfg.Tools.Dir, info.Mode()); modeErr != nil {
				errs = append(errs, modeErr)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("tools.dir %q: %w", cfg.Tools.Dir, err))
		}
	}

	stdoutFailed := false

	checkBin := func(label, bin string) bool {
		if strings.TrimSpace(bin) == "" {
			return false
		}
		if _, err := exec.LookPath(bin); err != nil {
			errs = append(errs, fmt.Errorf("%s binary %q not found: %w", label, bin, err))
			return false
		}
		return true
	}

	checkManagedOrBin := func(tool, label, bin string) bool {
		if cfg.Tools.IsManagedBinary(tool, bin) {
			info, err := os.Lstat(bin)
			if err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					errs = append(errs, fmt.Errorf("managed %s binary %q must not be a symbolic link", tool, bin))
					return false
				}
			} else if errors.Is(err, os.ErrNotExist) {
				if !writeStdout(stdout, stderr, fmt.Sprintf("NOTE: managed %s binary %q does not exist yet. Run \"restic-ops tools sync\" or start a backup to install it.\n", tool, bin)) {
					stdoutFailed = true
				}
				return false
			}
		}
		return checkBin(label, bin)
	}

	resticFound := checkManagedOrBin("restic", "restic", cfg.Repository.ResticBinary)
	for _, s := range cfg.Hooks.SQLite {
		checkBin("sqlite", s.SQLiteBinary)
	}
	if cfg.Hooks.Proxmox.Enabled {
		checkBin("proxmox sqlite", cfg.Hooks.Proxmox.SQLiteBinary)
		if cfg.Hooks.Proxmox.DumpVMConfigs {
			checkBin("proxmox qm", cfg.Hooks.Proxmox.QMBinary)
		}
	}
	if cfg.Hooks.VictoriaMetrics.Enabled && cfg.Hooks.VictoriaMetrics.PodmanContainer != "" {
		checkBin("victoriametrics podman", cfg.Hooks.VictoriaMetrics.PodmanBinary)
	}
	if cfg.Hooks.VictoriaLogs.Enabled && cfg.Hooks.VictoriaLogs.PodmanPod != "" {
		checkBin("victorialogs podman", cfg.Hooks.VictoriaLogs.PodmanBinary)
	}
	for _, h := range cfg.Hooks.Pre {
		label := "pre hook"
		if strings.TrimSpace(h.Name) != "" {
			label = "pre hook " + h.Name
		}
		checkBin(label, h.Command)
	}
	for _, h := range cfg.Hooks.Post {
		label := "post hook"
		if strings.TrimSpace(h.Name) != "" {
			label = "post hook " + h.Name
		}
		checkBin(label, h.Command)
	}

	mirrorNames := make([]string, 0, len(cfg.Mirrors))
	for name := range cfg.Mirrors {
		mirrorNames = append(mirrorNames, name)
	}
	sort.Strings(mirrorNames)
	for _, name := range mirrorNames {
		m := cfg.Mirrors[name]
		if !m.Enabled {
			continue
		}
		checkCA("mirrors."+name+".ca_cert_file", m.CACertFile)
		checkManagedOrBin(m.Type, "mirror "+name, m.Binary)
	}

	if cfg.Repository.AutoUpdate && resticFound && !cfg.Tools.IsManagedBinary("restic", cfg.Repository.ResticBinary) {
		probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		supported, err := restic.NewClient(cfg.Repository, runner.ExecRunner{}).SupportsSelfUpdate(probeCtx)
		cancel()
		if err == nil && !supported {
			writeErrf(stderr, "WARNING: restic binary %q does not include self-update. Set repository.auto_update = false or install an upstream restic release.\n",
				cfg.Repository.ResticBinary)
		}
	}

	if cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration < resticMinUnlockAge {
		writeErrf(stderr, "WARNING: maintenance.stale_locks.exclusive_max_age (%s) is under 30m. Restic unlock only removes locks 30m or older.\n",
			cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration)
	}
	if cfg.Maintenance.StaleLocks.SharedMaxAge.Duration < resticMinUnlockAge {
		writeErrf(stderr, "WARNING: maintenance.stale_locks.shared_max_age (%s) is under 30m. Restic unlock only removes locks 30m or older.\n",
			cfg.Maintenance.StaleLocks.SharedMaxAge.Duration)
	}

	if len(errs) > 0 {
		for _, err := range errs {
			writeErrf(stderr, "ERROR: %v\n", err)
		}
		return 1
	}
	if stdoutFailed {
		return 1
	}

	summary := fmt.Sprintf("Configuration is valid (host=%s, log_dir=%s, lock_dir=%s, auto_update=%t)\n",
		cfg.Runtime.Hostname, cfg.Runtime.LogDir, cfg.Runtime.LockDir, cfg.Repository.AutoUpdate)
	if !writeStdout(stdout, stderr, summary) {
		return 1
	}
	return 0
}

func checkToolsDirMode(rawDir string, mode os.FileMode) error {
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("tools.dir %q must not be a symbolic link", rawDir)
	}
	if mode&os.ModeType != os.ModeDir {
		if mode.IsDir() {
			return fmt.Errorf("tools.dir %q must not be a symbolic link or junction", rawDir)
		}
		return fmt.Errorf("tools.dir %q is not a directory", rawDir)
	}
	return nil
}

func sortedProfileNames(profiles map[string]config.BackupProfile) []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func checkExcludeFile(label, path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%s contains an empty path", label)
	}
	// Open with O_NONBLOCK so a FIFO does not block before Stat rejects it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("%s %q: %w", label, path, err)
	}
	info, statErr := f.Stat()
	closeErr := f.Close()
	if statErr != nil {
		return fmt.Errorf("%s %q: %w", label, path, statErr)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s %q must be a regular file", label, path)
	}
	if closeErr != nil {
		return fmt.Errorf("%s %q: %w", label, path, closeErr)
	}
	return nil
}

func runInspectCommand(configPath string, args []string, stdout, stderr io.Writer) int {
	profileFlag := &onceStringFlag{name: "profile", rejectEmpty: true}
	jsonFlag := &onceBoolFlag{name: "json"}
	hasTargets := stringListFlag{name: "has-target"}
	hasHooks := stringListFlag{name: "has-hook"}
	hasDropIns := stringListFlag{name: "has-dropin"}
	usage := "Usage: restic-ops inspect [--profile <name>] [--json] [--has-target <path>] [--has-hook <name>] [--has-dropin <file>]"
	if _, code, ok := parseSubcommandFlags("inspect", usage, args, func(fs *flag.FlagSet) {
		fs.Var(profileFlag, "profile", "Inspect a named backup profile instead of default")
		fs.Var(jsonFlag, "json", "Print machine-readable JSON output")
		fs.Var(&hasTargets, "has-target", "Check whether a backup target path is configured (repeatable)")
		fs.Var(&hasHooks, "has-hook", "Check whether a hook name is installed (repeatable)")
		fs.Var(&hasDropIns, "has-dropin", "Check whether a conf.d drop-in filename is loaded (repeatable)")
	}, false, stderr); !ok {
		return code
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 1
	}

	return runInspect(cfg, profileFlag.value, jsonFlag.value, hasTargets.values, hasHooks.values, hasDropIns.values, stdout, stderr)
}

func runInspect(
	cfg *config.Config,
	profile string,
	asJSON bool,
	wantTargets, wantHooks, wantDropIns []string,
	stdout, stderr io.Writer,
) int {
	report, err := cfg.BuildInspectReport(profile)
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 1
	}

	if len(wantTargets) > 0 || len(wantHooks) > 0 || len(wantDropIns) > 0 {
		var missing []string
		for _, t := range wantTargets {
			if !report.HasTarget(t) {
				missing = append(missing, fmt.Sprintf("target %q not installed", t))
			}
		}
		for _, h := range wantHooks {
			if !report.HasHook(h) {
				missing = append(missing, fmt.Sprintf("hook %q not installed", h))
			}
		}
		for _, d := range wantDropIns {
			if !report.HasDropIn(d) {
				missing = append(missing, fmt.Sprintf("drop-in %q not loaded", d))
			}
		}
		if len(missing) > 0 {
			for _, m := range missing {
				writeErrf(stderr, "MISSING: %s\n", m)
			}
			return 1
		}
		if asJSON {
			if err := writeJSON(stdout, report); err != nil {
				writeErrf(stderr, "ERROR: encode JSON: %v\n", err)
				return 1
			}
		} else {
			if !writeStdout(stdout, stderr, "OK: all requested targets, hooks, and drop-ins are installed\n") {
				return 1
			}
		}
		return 0
	}

	if asJSON {
		if err := writeJSON(stdout, report); err != nil {
			writeErrf(stderr, "ERROR: encode JSON: %v\n", err)
			return 1
		}
		return 0
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Host: %s\nProfile: %s\nRun hooks: %t\nDrop-in directory: %s (%d loaded)\n",
		report.Hostname, report.Profile, report.RunHooks, report.DropInDir, len(report.DropIns))
	b.WriteString("\nTargets:\n")
	for _, t := range report.Targets {
		fmt.Fprintf(&b, "  - %s\n", t)
	}
	b.WriteString("\nHooks:\n")
	if len(report.Hooks) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, h := range report.Hooks {
		fmt.Fprintf(&b, "  - %s (type=%s, phase=%s, source=%s)\n", h.Name, h.Type, h.Phase, h.Source)
	}
	if len(report.DropIns) > 0 {
		b.WriteString("\nLoaded drop-ins:\n")
		for _, di := range report.DropIns {
			fmt.Fprintf(&b, "  - %s\n", di.Name)
		}
	}
	if !writeStdout(stdout, stderr, b.String()) {
		return 1
	}
	return 0
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func splitArgsAtDoubleDash(args []string) (flagArgs, extraArgs []string) {
	for i, arg := range args {
		if arg == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func parseSubset(raw string) (int, int, error) {
	parts := strings.Split(raw, "/")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid --subset %q (expected N/M)", raw)
	}
	n, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || n < 1 || m < 1 || n > m {
		return 0, 0, fmt.Errorf("invalid --subset %q", raw)
	}
	return n, m, nil
}

func parseShardList(raw string) ([]int, error) {
	parts := strings.Split(raw, ",")
	shards := make([]int, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, part := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid shard number %q", part)
		}
		if _, dup := seen[n]; dup {
			return nil, fmt.Errorf("duplicate shard %d", n)
		}
		seen[n] = struct{}{}
		shards = append(shards, n)
	}
	return shards, nil
}

func runCheckCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	flagArgs, extra := splitArgsAtDoubleDash(args)

	subsetFlag := &onceStringFlag{name: "subset", rejectEmpty: true}
	shardsFlag := &onceStringFlag{name: "shards", rejectEmpty: true}
	countFlag := &onceIntFlag{name: "count"}

	usage := "Usage: restic-ops check [--subset N/M | --shards 1,3,5 [--count M] | --count M] [-- extra restic args...]"
	if _, code, ok := parseSubcommandFlags("check", usage, flagArgs, func(fs *flag.FlagSet) {
		fs.Var(subsetFlag, "subset", "Single shard in N/M format (for example, 3/7)")
		fs.Var(shardsFlag, "shards", "Comma-separated shard numbers to check in order (for example, 1,3,5)")
		fs.Var(countFlag, "count", "Total shard count for --shards or default check (defaults to maintenance.check.subset_count)")
	}, false, stderr); !ok {
		return code
	}

	if countFlag.set && countFlag.value < 1 {
		writeErrf(stderr, "ERROR: --count must be at least 1 (got %d)\n", countFlag.value)
		return 2
	}
	if subsetFlag.set && shardsFlag.set {
		writeErrf(stderr, "ERROR: Use either --subset or --shards, not both.\n")
		return 2
	}
	if subsetFlag.set && countFlag.set {
		writeErrf(stderr, "ERROR: Do not combine --subset with --count.\n")
		return 2
	}

	var subsetNum, subsetCount int
	if subsetFlag.set {
		n, m, err := parseSubset(subsetFlag.value)
		if err != nil {
			writeErrf(stderr, "ERROR: %v\n", err)
			return 2
		}
		subsetNum = n
		subsetCount = m
	}

	var shards []int
	if shardsFlag.set {
		parsed, err := parseShardList(shardsFlag.value)
		if err != nil {
			writeErrf(stderr, "ERROR: %v\n", err)
			return 2
		}
		shards = parsed
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 1
	}

	if len(shards) > 0 {
		effectiveCount := countFlag.value
		if !countFlag.set {
			effectiveCount = cfg.Maintenance.Check.SubsetCount
		}
		for _, shard := range shards {
			if shard < 1 || shard > effectiveCount {
				writeErrf(stderr, "ERROR: shard %d exceeds subset count %d\n", shard, effectiveCount)
				return 2
			}
		}
	}

	return runWithLoadedService(cfg, configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
		if subsetFlag.set {
			return svc.Check(ctx, subsetNum, subsetCount, extra)
		}
		if len(shards) > 0 {
			return svc.CheckShards(ctx, shards, countFlag.value, extra)
		}
		return svc.Check(ctx, 0, countFlag.value, extra)
	})
}

func runToolsCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	const usage = "Usage: restic-ops tools <status|sync|update> [flags]"
	if len(args) == 0 {
		writeErrf(stderr, "%s\n", usage)
		return 2
	}
	if args[0] == "-h" || args[0] == "-help" || args[0] == "--help" {
		writeErrf(stderr, "%s\n\nActions:\n  status [--json]       Show managed tool paths, versions, and cooldown timestamps\n  sync [--tool <name>]  Install missing managed tools and run due cooldown updates\n  update [--tool <name>] Force an immediate update check for managed tools\n", usage)
		return 0
	}

	action := args[0]
	actionArgs := args[1:]

	switch action {
	case "status":
		jsonFlag := &onceBoolFlag{name: "json"}
		if _, code, ok := parseSubcommandFlags("tools status", "Usage: restic-ops tools status [--json]", actionArgs, func(fs *flag.FlagSet) {
			fs.Var(jsonFlag, "json", "Print machine-readable JSON output")
		}, false, stderr); !ok {
			return code
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			writeErrf(stderr, "ERROR: %v\n", err)
			return 1
		}
		svc := ops.NewService(ops.Dependencies{Config: cfg})
		entries := svc.ToolsStatus()
		if jsonFlag.value {
			if err := writeJSON(stdout, entries); err != nil {
				writeErrf(stderr, "ERROR: encode JSON: %v\n", err)
				return 1
			}
			return 0
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Managed tools: %t\nDirectory: %s\nAuto-update: %t (interval=%s)\n\n",
			cfg.Tools.Managed, cfg.Tools.Dir, cfg.Tools.EffectiveAutoUpdate(), cfg.Tools.UpdateInterval.Duration)
		for _, e := range entries {
			state := "missing"
			if e.Installed {
				state = "installed"
			}
			ver := e.Version
			if ver == "" {
				ver = "unknown"
			}
			fmt.Fprintf(&b, "  - %s: %s (version=%s, path=%s)\n", e.Tool, state, ver, e.Path)
			if !e.CheckedAt.IsZero() {
				fmt.Fprintf(&b, "    checked=%s", e.CheckedAt.UTC().Format(time.RFC3339))
				if !e.NextCheckAt.IsZero() {
					fmt.Fprintf(&b, " next_check=%s", e.NextCheckAt.UTC().Format(time.RFC3339))
				}
				b.WriteByte('\n')
			}
		}
		if !writeStdout(stdout, stderr, b.String()) {
			return 1
		}
		return 0

	case "sync", "update":
		toolFlag := &onceStringFlag{name: "tool", rejectEmpty: true}
		subUsage := fmt.Sprintf("Usage: restic-ops tools %s [--tool <restic|rclone|mc>]", action)
		if _, code, ok := parseSubcommandFlags("tools "+action, subUsage, actionArgs, func(fs *flag.FlagSet) {
			fs.Var(toolFlag, "tool", "Target one tool: restic, rclone, or mc")
		}, false, stderr); !ok {
			return code
		}
		if toolFlag.set {
			switch toolFlag.value {
			case "restic", "rclone", "mc":
			default:
				writeErrf(stderr, "ERROR: unsupported --tool %q (expected restic, rclone, or mc)\n", toolFlag.value)
				return 2
			}
		}
		force := action == "update"
		return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.SyncTools(ctx, toolFlag.value, force)
		})

	default:
		writeErrf(stderr, "ERROR: unknown tools action %q\n%s\n", action, usage)
		return 2
	}
}

func buildService(cfg *config.Config, configPath string, quiet bool, stdout, stderr io.Writer) (*ops.Service, error) {
	var consoleOut, consoleErr io.Writer
	if !quiet {
		consoleOut = runner.NewSyncWriter(stdout)
		consoleErr = runner.NewSyncWriter(stderr)
	}

	var metricsClient telemetry.MetricsClient = telemetry.NopMetricsClient{}
	if cfg.Telemetry.Metrics.Enabled {
		hc, err := telemetry.NewHTTPClient(
			cfg.Telemetry.Metrics.CACertFile,
			cfg.Telemetry.Metrics.InsecureTLS,
			cfg.Telemetry.Metrics.Timeout.Duration,
		)
		if err != nil {
			return nil, fmt.Errorf("metrics HTTP client: %w", err)
		}
		mc, err := telemetry.NewVictoriaMetricsClient(cfg.Telemetry.Metrics.Endpoint, cfg.Runtime.Hostname, hc)
		if err != nil {
			return nil, err
		}
		metricsClient = mc
	}

	var logShipper telemetry.LogShipper = telemetry.NopLogShipper{}
	if cfg.Telemetry.Logs.Enabled {
		hc, err := telemetry.NewHTTPClient(
			cfg.Telemetry.Logs.CACertFile,
			cfg.Telemetry.Logs.InsecureTLS,
			cfg.Telemetry.Logs.Timeout.Duration,
		)
		if err != nil {
			return nil, fmt.Errorf("logs HTTP client: %w", err)
		}
		ls, err := telemetry.NewVictoriaLogsClient(
			cfg.Telemetry.Logs.Endpoint,
			cfg.Runtime.Hostname,
			hc,
			cfg.Telemetry.Logs.BatchSize,
			cfg.Telemetry.Logs.FlushInterval.Duration,
			func(err error) {
				if consoleErr != nil {
					writeErrf(consoleErr, "[logs] shipping error: %v\n", err)
				}
			},
		)
		if err != nil {
			return nil, err
		}
		logShipper = ls
	}

	return ops.NewService(ops.Dependencies{
		Config:     cfg,
		ConfigPath: configPath,
		Version:    effectiveVersion(),
		Metrics:    metricsClient,
		Logs:       logShipper,
		ConsoleOut: consoleOut,
		ConsoleErr: consoleErr,
	}), nil
}

func finish(code int, err error, sig os.Signal, stderr io.Writer) int {
	if err != nil && code == 0 {
		code = 1
	}
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
	}
	if sig != nil && (code == 0 || code == 1) {
		if sigCode, ok := signalExitCode(sig); ok {
			return sigCode
		}
	}
	return code
}

func usageText() string {
	return fmt.Sprintf(`Usage: restic-ops [global flags] <subcommand> [subcommand flags]

Global flags:
  --config <path>   Path to config.toml (default: %s)
  --quiet           Write logs to files and remote endpoint without console output
  --version         Print version and exit

Subcommands:
  backup [--profile <name>]
      Run pre-hooks, restic backup, post-hooks, and optional chown
  daily
      Run backup, forget with chown, and parallel check and mirrors
  forget
      Run restic forget and optional chown
  check [--subset N/M | --shards 1,3,5 [--count M] | --count M] [-- extra restic args...]
      Run sharded restic check (defaults to rotating daily shard)
  mirror [--target <name>]
      Run all enabled mirrors in parallel, or run one named mirror
  export-metrics
      Push latest snapshot timestamps and lock count to metrics
  unlock-stale
      Inspect repository locks and unlock stale locks
  self-update
      Run restic self-update and report the updated version
  update [--force]
      Pull the restic-ops jj or git repository and re-run install.sh when changes arrive
  tools <status|sync|update> [--tool <name>] [--json]
      Inspect, install, or update managed restic, rclone, and mc binaries
  audit [usage|large-files] [flags...]
      Inspect per-host storage usage, top directories, and large files
  rewrite [init-config | flags...]
      Preview or apply retroactive restic exclude rewrites across hosts
  restic -- [args...]
      Run interactive restic commands with configured credentials
  inspect [--profile <name>] [--json] [--has-target <path>] [--has-hook <name>] [--has-dropin <file>]
      List or check installed targets, hooks, and conf.d drop-ins
  validate [--suggest] [--apply-excludes]
      Validate configuration, secret files, CA certificates, exclude files, and binaries (optionally suggest improvements or apply starter excludes)
  init-config [--template <name>] [--detect] [--config-dir <dir>] [--output <path>]
      Print or write an embedded starter config.toml
  completion <bash>
      Print shell tab-completion script to stdout
  help
      Print this usage summary
`, config.DefaultConfigPath())
}

func printUsage(w io.Writer) {
	writeErrf(w, "%s", usageText())
}
