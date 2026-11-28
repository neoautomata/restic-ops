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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/neoautomata/restic-ops/examples"
	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/detect"
	"github.com/neoautomata/restic-ops/internal/ops"
	"github.com/neoautomata/restic-ops/internal/runner"
	"github.com/neoautomata/restic-ops/internal/telemetry"
)

const resticMinUnlockAge = 30 * time.Minute

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	globalFlags := flag.NewFlagSet("restic-ops", flag.ContinueOnError)
	globalFlags.SetOutput(stderr)

	configPath := globalFlags.String("config", config.DefaultConfigPath(), "Path to config.toml")
	showVersion := globalFlags.Bool("version", false, "Print restic-ops version and exit")
	quiet := globalFlags.Bool("quiet", false, "Disable console output mirroring while keeping log files and remote logs")
	globalFlags.Usage = func() {
		printUsage(stderr)
	}

	if err := globalFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "restic-ops %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	}

	rest := globalFlags.Args()
	if len(rest) == 0 {
		printUsage(stderr)
		return 2
	}

	subcmd := rest[0]
	subArgs := rest[1:]

	switch subcmd {
	case "help":
		if _, code, ok := parseSubcommandFlags("help", "Usage: restic-ops help", subArgs, nil, false, stderr); !ok {
			return code
		}
		printUsage(stdout)
		return 0

	case "init-config":
		return runInitConfig(subArgs, stdout, stderr)

	case "validate":
		if _, code, ok := parseSubcommandFlags("validate", "Usage: restic-ops validate", subArgs, nil, false, stderr); !ok {
			return code
		}
		cfg, err := config.Load(*configPath)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return 1
		}
		return runValidate(cfg, stdout, stderr)

	case "inspect":
		return runInspectCommand(*configPath, subArgs, stdout, stderr)

	case "backup":
		var profile string
		if _, code, ok := parseSubcommandFlags("backup", "Usage: restic-ops backup [--profile <name>]", subArgs, func(fs *flag.FlagSet) {
			fs.StringVar(&profile, "profile", "", "Named backup profile from [backup.profiles.<name>]")
		}, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Backup(ctx, profile)
		})

	case "daily":
		if _, code, ok := parseSubcommandFlags("daily", "Usage: restic-ops daily", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Daily(ctx)
		})

	case "forget":
		if _, code, ok := parseSubcommandFlags("forget", "Usage: restic-ops forget", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Forget(ctx)
		})

	case "check":
		return runCheckCommand(*configPath, *quiet, subArgs, stdout, stderr)

	case "mirror":
		var target string
		if _, code, ok := parseSubcommandFlags("mirror", "Usage: restic-ops mirror [--target <name>]", subArgs, func(fs *flag.FlagSet) {
			fs.StringVar(&target, "target", "", "Run only one named mirror target")
		}, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.Mirror(ctx, target)
		})

	case "export-metrics":
		if _, code, ok := parseSubcommandFlags("export-metrics", "Usage: restic-ops export-metrics", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.ExportMetrics(ctx)
		})

	case "unlock-stale":
		if _, code, ok := parseSubcommandFlags("unlock-stale", "Usage: restic-ops unlock-stale", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.UnlockStale(ctx)
		})

	case "self-update":
		if _, code, ok := parseSubcommandFlags("self-update", "Usage: restic-ops self-update", subArgs, nil, false, stderr); !ok {
			return code
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.SelfUpdate(ctx)
		})

	case "restic":
		if len(subArgs) > 0 && subArgs[0] == "--" {
			subArgs = subArgs[1:]
		}
		return runWithService(*configPath, *quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
			return svc.ResticPassthrough(ctx, subArgs, stdin, stdout, stderr)
		})

	default:
		_, _ = fmt.Fprintf(stderr, "ERROR: unknown subcommand %q\n\n", subcmd)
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
		_, _ = fmt.Fprintln(stderr, usage)
		hasFlags := false
		fs.VisitAll(func(*flag.Flag) {
			hasFlags = true
		})
		if hasFlags {
			_, _ = fmt.Fprintln(stderr, "\nFlags:")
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
		_, _ = fmt.Fprintf(stderr, "ERROR: %s does not accept positional arguments: %s\n", name, strings.Join(fs.Args(), " "))
		fs.Usage()
		return nil, 2, false
	}
	return fs.Args(), 0, true
}

func runWithService(
	configPath string,
	quiet bool,
	stdout, stderr io.Writer,
	action func(ctx context.Context, svc *ops.Service) (int, error),
) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()

	svc, err := buildService(cfg, quiet, stdout, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: initialize service: %v\n", err)
		return 1
	}

	code, err := action(ctx, svc)
	return finish(code, err, stderr)
}

func runInitConfig(args []string, stdout, stderr io.Writer) int {
	var (
		tmpl       string
		detectHost bool
		configDir  string
		outPath    string
	)
	usage := "Usage: restic-ops init-config [--template <name>] [--detect] [--config-dir <dir>] [--output <path>]"
	if _, code, ok := parseSubcommandFlags("init-config", usage, args, func(fs *flag.FlagSet) {
		fs.StringVar(&tmpl, "template", "auto", fmt.Sprintf("Starter template (auto, %s)", strings.Join(examples.TemplateNames(), ", ")))
		fs.BoolVar(&detectHost, "detect", false, "Detect template and non-empty directories on this host")
		fs.StringVar(&configDir, "config-dir", "", "Override the configuration directory inside the generated template")
		fs.StringVar(&outPath, "output", "", "Write template to this file instead of stdout")
	}, false, stderr); !ok {
		return code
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
		_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 2
	}

	if outPath == "" {
		if _, err := stdout.Write(data); err != nil {
			_, _ = fmt.Fprintf(stderr, "ERROR: write output: %v\n", err)
			return 1
		}
		return 0
	}

	if err := writeFileExclusive(outPath, data, 0o640); err != nil {
		if errors.Is(err, os.ErrExist) {
			_, _ = fmt.Fprintf(stderr, "ERROR: file %q already exists\n", outPath)
			return 1
		}
		_, _ = fmt.Fprintf(stderr, "ERROR: write %q: %v\n", outPath, err)
		return 1
	}

	if detectedRes != nil {
		selected := detectedRes.Template
		if tmpl != "" && tmpl != "auto" {
			selected = tmpl
		}
		_, _ = fmt.Fprintf(stdout, "Detected template: %s (%s)\n", selected, detectedRes.Reason)
		_, _ = fmt.Fprintf(stdout, "Auto-populated %d existing backup targets\n", len(detectedRes.ExistingTargets))
	}
	_, _ = fmt.Fprintf(stdout, "Wrote starter config to %s\n", outPath)
	_, _ = fmt.Fprintf(stdout, "IMPORTANT: Review and edit %s before scheduling backups.\n", outPath)
	return 0
}

func writeFileExclusive(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func runValidate(cfg *config.Config, stdout, stderr io.Writer) int {
	var errs []error

	if dir := strings.TrimSpace(cfg.Runtime.DropInDir); dir != "" {
		if err := config.CheckDropInDirPerm(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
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

	checkBin := func(label, bin string) {
		if strings.TrimSpace(bin) == "" {
			return
		}
		if _, err := exec.LookPath(bin); err != nil {
			errs = append(errs, fmt.Errorf("%s binary %q not found: %w", label, bin, err))
		}
	}

	checkBin("restic", cfg.Repository.ResticBinary)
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
		checkBin("mirror "+name, m.Binary)
	}

	if cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration < resticMinUnlockAge {
		_, _ = fmt.Fprintf(stderr, "WARNING: maintenance.stale_locks.exclusive_max_age (%s) is under 30m. Restic unlock only removes locks 30m or older.\n",
			cfg.Maintenance.StaleLocks.ExclusiveMaxAge.Duration)
	}
	if cfg.Maintenance.StaleLocks.SharedMaxAge.Duration < resticMinUnlockAge {
		_, _ = fmt.Fprintf(stderr, "WARNING: maintenance.stale_locks.shared_max_age (%s) is under 30m. Restic unlock only removes locks 30m or older.\n",
			cfg.Maintenance.StaleLocks.SharedMaxAge.Duration)
	}

	if len(errs) > 0 {
		for _, err := range errs {
			_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
		}
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "Configuration is valid (host=%s, log_dir=%s, lock_dir=%s, auto_update=%t)\n",
		cfg.Runtime.Hostname, cfg.Runtime.LogDir, cfg.Runtime.LockDir, cfg.Repository.AutoUpdate)
	return 0
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func runInspectCommand(configPath string, args []string, stdout, stderr io.Writer) int {
	var (
		profile     string
		asJSON      bool
		wantTargets stringListFlag
		wantHooks   stringListFlag
		wantDropIns stringListFlag
	)
	usage := "Usage: restic-ops inspect [--profile <name>] [--json] [--has-target <path>] [--has-hook <name>] [--has-dropin <file>]"
	if _, code, ok := parseSubcommandFlags("inspect", usage, args, func(fs *flag.FlagSet) {
		fs.StringVar(&profile, "profile", "", "Inspect a named backup profile instead of default")
		fs.BoolVar(&asJSON, "json", false, "Print machine-readable JSON output")
		fs.Var(&wantTargets, "has-target", "Check whether a backup target path is configured (repeatable)")
		fs.Var(&wantHooks, "has-hook", "Check whether a hook name is installed (repeatable)")
		fs.Var(&wantDropIns, "has-dropin", "Check whether a conf.d drop-in filename is loaded (repeatable)")
	}, false, stderr); !ok {
		return code
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}

	return runInspect(cfg, profile, asJSON, wantTargets, wantHooks, wantDropIns, stdout, stderr)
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
		_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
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
				_, _ = fmt.Fprintf(stderr, "MISSING: %s\n", m)
			}
			return 1
		}
		if asJSON {
			if err := writeJSON(stdout, report); err != nil {
				_, _ = fmt.Fprintf(stderr, "ERROR: encode JSON: %v\n", err)
				return 1
			}
		} else {
			_, _ = fmt.Fprintln(stdout, "OK: all requested targets, hooks, and drop-ins are installed")
		}
		return 0
	}

	if asJSON {
		if err := writeJSON(stdout, report); err != nil {
			_, _ = fmt.Fprintf(stderr, "ERROR: encode JSON: %v\n", err)
			return 1
		}
		return 0
	}

	_, _ = fmt.Fprintf(stdout, "Host: %s\nProfile: %s\nRun hooks: %t\nDrop-in directory: %s (%d loaded)\n",
		report.Hostname, report.Profile, report.RunHooks, report.DropInDir, len(report.DropIns))
	_, _ = fmt.Fprintln(stdout, "\nTargets:")
	for _, t := range report.Targets {
		_, _ = fmt.Fprintf(stdout, "  - %s\n", t)
	}
	_, _ = fmt.Fprintln(stdout, "\nHooks:")
	if len(report.Hooks) == 0 {
		_, _ = fmt.Fprintln(stdout, "  (none)")
	}
	for _, h := range report.Hooks {
		_, _ = fmt.Fprintf(stdout, "  - %s (type=%s, phase=%s, source=%s)\n", h.Name, h.Type, h.Phase, h.Source)
	}
	if len(report.DropIns) > 0 {
		_, _ = fmt.Fprintln(stdout, "\nLoaded drop-ins:")
		for _, di := range report.DropIns {
			_, _ = fmt.Fprintf(stdout, "  - %s\n", di.Name)
		}
	}
	return 0
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func runCheckCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	var (
		subsetStr string
		shardsStr string
		countFlag int
		countSet  bool
	)
	usage := "Usage: restic-ops check [--subset N/M | --shards 1,3,5 [--count M]] [-- extra restic args...]"
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&subsetStr, "subset", "", "Single shard in N/M format (for example, 3/7)")
	fs.StringVar(&shardsStr, "shards", "", "Comma-separated shard numbers to check in order (for example, 1,3,5)")
	fs.IntVar(&countFlag, "count", 0, "Total shard count for --shards or default check (defaults to maintenance.check.subset_count)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, usage)
		_, _ = fmt.Fprintln(stderr, "\nFlags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "count" {
			countSet = true
		}
	})

	if countFlag < 0 {
		_, _ = fmt.Fprintf(stderr, "ERROR: --count must not be negative (got %d)\n", countFlag)
		return 2
	}
	if subsetStr != "" && shardsStr != "" {
		_, _ = fmt.Fprintln(stderr, "ERROR: use either --subset or --shards, not both")
		return 2
	}
	if subsetStr != "" && countSet {
		_, _ = fmt.Fprintln(stderr, "ERROR: do not combine --subset with --count")
		return 2
	}

	var subsetNum, subsetCount int
	if subsetStr != "" {
		parts := strings.Split(subsetStr, "/")
		if len(parts) != 2 {
			_, _ = fmt.Fprintf(stderr, "ERROR: invalid --subset %q (expected N/M)\n", subsetStr)
			return 2
		}
		n, err1 := strconv.Atoi(parts[0])
		m, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || n < 1 || m < 1 || n > m {
			_, _ = fmt.Fprintf(stderr, "ERROR: invalid --subset %q\n", subsetStr)
			return 2
		}
		subsetNum = n
		subsetCount = m
	}

	var shards []int
	if shardsStr != "" {
		for _, raw := range strings.Split(shardsStr, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(raw))
			if err != nil || n < 1 {
				_, _ = fmt.Fprintf(stderr, "ERROR: invalid shard number %q\n", raw)
				return 2
			}
			shards = append(shards, n)
		}
	}

	extra := fs.Args()

	cfg, err := config.Load(configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return 1
	}

	if len(shards) > 0 {
		effectiveCount := countFlag
		if effectiveCount <= 0 {
			effectiveCount = cfg.Maintenance.Check.SubsetCount
		}
		for _, shard := range shards {
			if shard < 1 || shard > effectiveCount {
				_, _ = fmt.Fprintf(stderr, "ERROR: shard %d exceeds subset count %d\n", shard, effectiveCount)
				return 2
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()

	svc, err := buildService(cfg, quiet, stdout, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: initialize service: %v\n", err)
		return 1
	}

	if subsetStr != "" {
		code, err := svc.Check(ctx, subsetNum, subsetCount, extra)
		return finish(code, err, stderr)
	}
	if len(shards) > 0 {
		code, err := svc.CheckShards(ctx, shards, countFlag, extra)
		return finish(code, err, stderr)
	}
	code, err := svc.Check(ctx, 0, countFlag, extra)
	return finish(code, err, stderr)
}

func buildService(cfg *config.Config, quiet bool, stdout, stderr io.Writer) (*ops.Service, error) {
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
					_, _ = fmt.Fprintf(consoleErr, "[logs] shipping error: %v\n", err)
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
		Metrics:    metricsClient,
		Logs:       logShipper,
		ConsoleOut: consoleOut,
		ConsoleErr: consoleErr,
	}), nil
}

func finish(code int, err error, stderr io.Writer) int {
	if err != nil && code == 0 {
		code = 1
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ERROR: %v\n", err)
	}
	return code
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage: restic-ops [global flags] <subcommand> [subcommand flags]

Global flags:
  --config <path>   Path to config.toml (default: %s)
  --quiet           Write logs to files and remote endpoint without console output
  --version         Print version and exit

Subcommands:
  backup [--profile <name>]              Run pre-hooks, restic backup, post-hooks, and optional chown
  daily                                  Run backup, forget with chown, then parallel check and mirrors
  forget                                 Run restic forget and optional chown
  check [--subset N/M | --shards 1,3,5]  Run sharded restic check (defaults to rotating daily shard)
  mirror [--target <name>]               Run all enabled mirrors in parallel, or one named mirror
  export-metrics                         Push latest snapshot timestamps and lock count to metrics
  unlock-stale                           Inspect repository locks and unlock stale locks
  self-update                            Run restic self-update and report the updated version
  restic -- [args...]                    Run interactive restic commands with configured credentials
  inspect [--has-target|--has-hook|...]  List or check installed targets, hooks, and conf.d drop-ins
  validate                               Check configuration syntax, secret files, CA certificates, and binaries
  init-config [--template <name>]        Print or write an embedded starter config.toml
  help                                   Print this usage summary
`, config.DefaultConfigPath())
}
