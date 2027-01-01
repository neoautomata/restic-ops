package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/neoautomata/restic-ops/examples"
	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/ops"
	"github.com/neoautomata/restic-ops/internal/restic"
)

func auditUsageText() string {
	return `Usage:
  restic-ops audit [usage] [--host <name>]... [--by-dir [--depth <N>] [--top <N>] [--all-snapshots]] [--json]
  restic-ops audit large-files [--host <name>]... [--min-size <size>] [--top <N>] [--all-snapshots] [--json]
`
}

func runAuditCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runAuditUsageCommand(configPath, quiet, nil, stdout, stderr)
	}
	first := args[0]
	if first == "-h" || first == "--help" || first == "help" {
		if !writeStdout(stdout, stderr, auditUsageText()) {
			return 1
		}
		return 0
	}
	if strings.HasPrefix(first, "-") {
		return runAuditUsageCommand(configPath, quiet, args, stdout, stderr)
	}
	switch first {
	case "usage":
		return runAuditUsageCommand(configPath, quiet, args[1:], stdout, stderr)
	case "large-files":
		return runAuditLargeFilesCommand(configPath, quiet, args[1:], stdout, stderr)
	default:
		writeErrf(stderr, "ERROR: unknown audit action %q\n%s", first, auditUsageText())
		return 2
	}
}

func runAuditUsageCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	hostsFlag := &stringListFlag{name: "host"}
	byDirFlag := &onceBoolFlag{name: "by-dir"}
	depthFlag := &onceIntFlag{name: "depth", value: ops.DefaultAuditDirDepth}
	topFlag := &onceIntFlag{name: "top", value: ops.DefaultAuditDirTop}
	allSnapsFlag := &onceBoolFlag{name: "all-snapshots"}
	jsonFlag := &onceBoolFlag{name: "json"}

	usage := "Usage: restic-ops audit usage [--host <name>]... [--by-dir [--depth <N>] [--top <N>] [--all-snapshots]] [--json]"
	if _, code, ok := parseSubcommandFlags("audit usage", usage, args, func(fs *flag.FlagSet) {
		fs.Var(hostsFlag, "host", "Limit output to one host (repeatable)")
		fs.Var(byDirFlag, "by-dir", "Aggregate logical file bytes by directory prefix")
		fs.Var(depthFlag, "depth", "Directory path depth for --by-dir (default 2)")
		fs.Var(topFlag, "top", "Maximum directories to display for --by-dir (default 20)")
		fs.Var(allSnapsFlag, "all-snapshots", "Scan all snapshots per host for --by-dir instead of latest only")
		fs.Var(jsonFlag, "json", "Write JSON report to stdout")
	}, false, stderr); !ok {
		return code
	}

	if !byDirFlag.value {
		if depthFlag.set {
			writeErrf(stderr, "ERROR: --depth requires --by-dir.\n")
			return 2
		}
		if topFlag.set {
			writeErrf(stderr, "ERROR: --top requires --by-dir.\n")
			return 2
		}
		if allSnapsFlag.value {
			writeErrf(stderr, "ERROR: --all-snapshots requires --by-dir.\n")
			return 2
		}
	}
	if depthFlag.value < 1 {
		writeErrf(stderr, "ERROR: --depth must be at least 1.\n")
		return 2
	}
	if topFlag.value < 1 {
		writeErrf(stderr, "ERROR: --top must be at least 1.\n")
		return 2
	}

	var report *ops.AuditUsageReport
	code := runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
		rep, err := svc.AuditUsage(ctx, ops.AuditUsageOptions{
			Hosts:        hostsFlag.values,
			ByDir:        byDirFlag.value,
			Depth:        depthFlag.value,
			Top:          topFlag.value,
			AllSnapshots: allSnapsFlag.value,
		})
		if err != nil {
			return 1, err
		}
		report = rep
		return 0, nil
	})
	if code != 0 {
		return code
	}

	if jsonFlag.value {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			writeErrf(stderr, "ERROR: encode JSON output: %v\n", err)
			return 1
		}
		return 0
	}

	if !writeStdout(stdout, stderr, formatAuditUsageTable(report)) {
		return 1
	}
	return 0
}

// writeTableLine writes a formatted line to a strings.Builder-backed writer.
func writeTableLine(w io.Writer, format string, args ...any) {
	// strings.Builder.Write never returns an error.
	_, _ = fmt.Fprintf(w, format, args...)
}

// flushTable flushes a strings.Builder-backed tabwriter.
func flushTable(tw *tabwriter.Writer) {
	// strings.Builder.Write never returns an error.
	_ = tw.Flush()
}

func formatAuditUsageTable(report *ops.AuditUsageReport) string {
	var b strings.Builder
	if report == nil || len(report.Hosts) == 0 {
		b.WriteString("No matching snapshots found in repository.\n")
		return b.String()
	}

	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	writeTableLine(tw, "HOST\tSNAPSHOTS\tRAW DATA\tLATEST RESTORE\tOLDEST\tNEWEST\n")
	for _, h := range report.Hosts {
		writeTableLine(tw, "%s\t%d\t%s\t%s\t%s\t%s\n",
			h.Hostname,
			h.SnapshotCount,
			restic.FormatBytes(h.RawBytes),
			restic.FormatBytes(h.LatestRestoreBytes),
			h.OldestSnapshotTime.UTC().Format("2006-01-02"),
			h.NewestSnapshotTime.UTC().Format("2006-01-02"),
		)
	}
	flushTable(tw)
	writeTableLine(&b, "\nRepository total raw-data: %s (%d snapshots). Per-host raw-data may overlap on shared blobs.\n",
		restic.FormatBytes(report.RepoTotalRawBytes),
		report.RepoTotalSnapshots,
	)

	if len(report.Directories) > 0 {
		scope := "latest snapshot per host"
		if report.AllSnapshots {
			scope = "all snapshots"
		}
		writeTableLine(&b, "\nTop directories (depth %d, %s):\n", report.DirDepth, scope)
		dtw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
		writeTableLine(dtw, "SIZE\tFILES\tHOST\tDIRECTORY\n")
		for _, d := range report.Directories {
			writeTableLine(dtw, "%s\t%d\t%s\t%s\n",
				restic.FormatBytes(d.Bytes),
				d.FileCount,
				d.Hostname,
				d.Directory,
			)
		}
		flushTable(dtw)
	}
	return b.String()
}

func runAuditLargeFilesCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	hostsFlag := &stringListFlag{name: "host"}
	minSizeFlag := &onceStringFlag{name: "min-size", value: "1GiB", rejectEmpty: true}
	topFlag := &onceIntFlag{name: "top", value: ops.DefaultAuditLargeFilesTop}
	allSnapsFlag := &onceBoolFlag{name: "all-snapshots"}
	jsonFlag := &onceBoolFlag{name: "json"}

	usage := "Usage: restic-ops audit large-files [--host <name>]... [--min-size <size>] [--top <N>] [--all-snapshots] [--json]"
	if _, code, ok := parseSubcommandFlags("audit large-files", usage, args, func(fs *flag.FlagSet) {
		fs.Var(hostsFlag, "host", "Limit output to one host (repeatable)")
		fs.Var(minSizeFlag, "min-size", "Minimum file size threshold (default 1GiB)")
		fs.Var(topFlag, "top", "Maximum files to display, or 0 for unlimited (default 50)")
		fs.Var(allSnapsFlag, "all-snapshots", "Scan all snapshots per host instead of latest only")
		fs.Var(jsonFlag, "json", "Write JSON report to stdout")
	}, false, stderr); !ok {
		return code
	}

	minBytes, err := restic.ParseByteSize(minSizeFlag.value)
	if err != nil {
		writeErrf(stderr, "ERROR: parse --min-size: %v\n", err)
		return 2
	}
	if topFlag.value < 0 {
		writeErrf(stderr, "ERROR: --top must not be negative.\n")
		return 2
	}

	var report *ops.AuditLargeFilesReport
	code := runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
		rep, err := svc.AuditLargeFiles(ctx, ops.AuditLargeFilesOptions{
			Hosts:        hostsFlag.values,
			MinSize:      minBytes,
			Top:          topFlag.value,
			AllSnapshots: allSnapsFlag.value,
		})
		if err != nil {
			return 1, err
		}
		report = rep
		return 0, nil
	})
	if code != 0 {
		return code
	}

	if jsonFlag.value {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			writeErrf(stderr, "ERROR: encode JSON output: %v\n", err)
			return 1
		}
		return 0
	}

	if !writeStdout(stdout, stderr, formatAuditLargeFilesTable(report)) {
		return 1
	}
	return 0
}

func formatAuditLargeFilesTable(report *ops.AuditLargeFilesReport) string {
	var b strings.Builder
	if report == nil || len(report.Files) == 0 {
		threshold := restic.FormatBytes(ops.DefaultAuditMinFileSize)
		if report != nil {
			threshold = restic.FormatBytes(report.MinSizeBytes)
		}
		writeTableLine(&b, "No files >= %s found.\n", threshold)
		return b.String()
	}

	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', 0)
	writeTableLine(tw, "SIZE\tHOST\tSNAPS\tLATEST SNAP\tPATH\n")
	for _, f := range report.Files {
		writeTableLine(tw, "%s\t%s\t%d\t%s\t%s\n",
			restic.FormatBytes(f.Size),
			f.Hostname,
			f.SnapshotCount,
			f.NewestSnapshotID,
			f.Path,
		)
	}
	flushTable(tw)
	scope := "latest snapshot per host"
	if report.AllSnapshots {
		scope = "all snapshots"
	}
	writeTableLine(&b, "\nShowing %d of %d files >= %s across %d snapshots (%s).\n",
		len(report.Files),
		report.TotalMatches,
		restic.FormatBytes(report.MinSizeBytes),
		report.SnapshotsScanned,
		scope,
	)
	return b.String()
}

func runRewriteCommand(configPath string, quiet bool, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "init-config" {
		return runRewriteInitConfig(args[1:], stdout, stderr)
	}

	hostsFlag := &stringListFlag{name: "host"}
	allHostsFlag := &onceBoolFlag{name: "all-hosts"}
	rewriteCfgFlag := &onceStringFlag{name: "rewrite-config", rejectEmpty: true}
	useCfgExcludesFlag := &onceBoolFlag{name: "use-config-excludes"}
	profileFlag := &onceStringFlag{name: "profile", rejectEmpty: true}
	tagsFlag := &stringListFlag{name: "tag"}
	excludesFlag := &stringListFlag{name: "exclude"}
	iexcludesFlag := &stringListFlag{name: "iexclude"}
	excludeFilesFlag := &stringListFlag{name: "exclude-file"}
	iexcludeFilesFlag := &stringListFlag{name: "iexclude-file"}
	applyFlag := &onceBoolFlag{name: "apply"}
	forgetFlag := &onceBoolFlag{name: "forget"}
	pruneFlag := &onceBoolFlag{name: "prune"}

	usage := `Usage:
  restic-ops rewrite init-config [--template <name>] [--host <name>]... [--hosts-dir <dir>] [--output <path>]
  restic-ops rewrite (--host <name>... | --all-hosts) [--rewrite-config <path>] [--use-config-excludes [--profile <name>]] [--exclude <pat>]... [--iexclude <pat>]... [--exclude-file <path>]... [--iexclude-file <path>]... [--tag <tag>]... [--apply [--forget [--prune]]]`

	if _, code, ok := parseSubcommandFlags("rewrite", usage, args, func(fs *flag.FlagSet) {
		fs.Var(hostsFlag, "host", "Rewrite snapshots for one host (repeatable)")
		fs.Var(allHostsFlag, "all-hosts", "Rewrite snapshots across all hosts in the repository")
		fs.Var(rewriteCfgFlag, "rewrite-config", "Path to rewrite exclude TOML config (overrides maintenance.rewrite.config_file)")
		fs.Var(useCfgExcludesFlag, "use-config-excludes", "Include excludes from config.toml [backup] or --profile")
		fs.Var(profileFlag, "profile", "Backup profile name when using --use-config-excludes")
		fs.Var(tagsFlag, "tag", "Filter snapshots by tag (repeatable)")
		fs.Var(excludesFlag, "exclude", "Case-sensitive exclude pattern (repeatable)")
		fs.Var(iexcludesFlag, "iexclude", "Case-insensitive exclude pattern (repeatable)")
		fs.Var(excludeFilesFlag, "exclude-file", "Case-sensitive exclude file path (repeatable)")
		fs.Var(iexcludeFilesFlag, "iexclude-file", "Case-insensitive exclude file path (repeatable)")
		fs.Var(applyFlag, "apply", "Write rewritten snapshots and run optional maintenance.chown (omit for dry-run preview)")
		fs.Var(forgetFlag, "forget", "Delete original snapshots after rewriting (requires --apply)")
		fs.Var(pruneFlag, "prune", "Run restic prune after rewriting (requires --forget). Optional maintenance.chown runs after any --apply rewrite.")
	}, false, stderr); !ok {
		return code
	}

	if allHostsFlag.value && len(hostsFlag.values) > 0 {
		writeErrf(stderr, "ERROR: do not combine --all-hosts with --host.\n")
		return 2
	}
	if !allHostsFlag.value && len(hostsFlag.values) == 0 {
		writeErrf(stderr, "ERROR: specify at least one --host or pass --all-hosts.\n")
		return 2
	}
	if profileFlag.set && !useCfgExcludesFlag.value {
		writeErrf(stderr, "ERROR: --profile requires --use-config-excludes.\n")
		return 2
	}
	if forgetFlag.value && !applyFlag.value {
		writeErrf(stderr, "ERROR: --forget requires --apply.\n")
		return 2
	}
	if pruneFlag.value && !forgetFlag.value {
		writeErrf(stderr, "ERROR: --prune requires --forget.\n")
		return 2
	}

	return runWithService(configPath, quiet, stdout, stderr, func(ctx context.Context, svc *ops.Service) (int, error) {
		return svc.Rewrite(ctx, ops.RewriteOptions{
			Hosts:             hostsFlag.values,
			AllHosts:          allHostsFlag.value,
			RewriteConfigPath: rewriteCfgFlag.value,
			UseConfigExcludes: useCfgExcludesFlag.value,
			Profile:           profileFlag.value,
			Tags:              tagsFlag.values,
			Excludes:          excludesFlag.values,
			IExcludes:         iexcludesFlag.values,
			ExcludeFiles:      excludeFilesFlag.values,
			IExcludeFiles:     iexcludeFilesFlag.values,
			Apply:             applyFlag.value,
			Forget:            forgetFlag.value,
			Prune:             pruneFlag.value,
		})
	})
}

func runRewriteInitConfig(args []string, stdout, stderr io.Writer) int {
	defaultTmpl := "client"
	if runtime.GOOS == "windows" {
		defaultTmpl = "windows"
	}
	tmplFlag := &onceStringFlag{name: "template", value: defaultTmpl, rejectEmpty: true}
	hostsFlag := &stringListFlag{name: "host"}
	hostsDirFlag := &onceStringFlag{name: "hosts-dir", rejectEmpty: true}
	outFlag := &onceStringFlag{name: "output", rejectEmpty: true}

	usage := "Usage: restic-ops rewrite init-config [--template <name>] [--host <name>]... [--hosts-dir <dir>] [--output <path>]"
	if _, code, ok := parseSubcommandFlags("rewrite init-config", usage, args, func(fs *flag.FlagSet) {
		fs.Var(tmplFlag, "template", fmt.Sprintf("Starter template for global excludes (%s)", strings.Join(examples.TemplateNames(), ", ")))
		fs.Var(hostsFlag, "host", "Add a [hosts.<name>] section (repeatable)")
		fs.Var(hostsDirFlag, "hosts-dir", "Set hosts_dir for per-host <hostname>.toml files")
		fs.Var(outFlag, "output", "Write rewrite config to this file instead of stdout")
	}, false, stderr); !ok {
		return code
	}

	if outFlag.set && strings.TrimSpace(outFlag.value) == "-" {
		writeErrf(stderr, "ERROR: --output cannot be \"-\". Omit --output to write to stdout.\n")
		return 2
	}

	tmplData, err := examples.Template(tmplFlag.value)
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 2
	}

	rendered, err := config.RenderStarterRewriteConfig(tmplFlag.value, tmplData, hostsFlag.values, hostsDirFlag.value)
	if err != nil {
		writeErrf(stderr, "ERROR: %v\n", err)
		return 2
	}

	if !outFlag.set {
		if !writeStdout(stdout, stderr, rendered) {
			return 1
		}
		return 0
	}

	if err := writeFileExclusive(outFlag.value, []byte(rendered), 0o640); err != nil {
		if errors.Is(err, os.ErrExist) {
			writeErrf(stderr, "ERROR: file %q already exists\n", outFlag.value)
			return 1
		}
		writeErrf(stderr, "ERROR: write %q: %v\n", outFlag.value, err)
		return 1
	}

	if !writeStdout(stdout, stderr, fmt.Sprintf("Wrote rewrite config from template %q to %s\n", tmplFlag.value, outFlag.value)) {
		return 1
	}
	return 0
}
