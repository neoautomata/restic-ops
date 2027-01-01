package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/restic"
)

// RewriteOptions controls retroactive exclusion rewriting across repository hosts.
type RewriteOptions struct {
	Hosts             []string
	AllHosts          bool
	RewriteConfigPath string
	UseConfigExcludes bool
	Profile           string
	Tags              []string
	Excludes          []string
	IExcludes         []string
	ExcludeFiles      []string
	IExcludeFiles     []string
	Apply             bool
	Forget            bool
	Prune             bool
}

// Rewrite previews or applies restic rewrite across selected hosts and optionally prunes the repository.
func (s *Service) Rewrite(ctx context.Context, opts RewriteOptions) (int, error) {
	if opts.AllHosts && len(opts.Hosts) > 0 {
		return 2, errors.New("do not combine --all-hosts with --host")
	}
	if !opts.AllHosts && len(opts.Hosts) == 0 {
		return 2, errors.New("specify at least one --host or pass --all-hosts")
	}
	if strings.TrimSpace(opts.Profile) != "" && !opts.UseConfigExcludes {
		return 2, errors.New("--profile requires --use-config-excludes")
	}
	if opts.Forget && !opts.Apply {
		return 2, errors.New("--forget requires --apply")
	}
	if opts.Prune && !opts.Forget {
		return 2, errors.New("--prune requires --forget")
	}

	rewriteCfgPath := strings.TrimSpace(opts.RewriteConfigPath)
	if rewriteCfgPath == "" {
		rewriteCfgPath = strings.TrimSpace(s.cfg.Maintenance.Rewrite.ConfigFile)
	}
	var rewriteCfg *config.RewriteConfig
	if rewriteCfgPath != "" {
		loaded, err := config.LoadRewriteConfig(rewriteCfgPath)
		if err != nil {
			return 1, err
		}
		rewriteCfg = loaded
	}

	var configRules config.ResolvedRewriteRules
	if opts.UseConfigExcludes {
		eff, err := s.cfg.ResolveBackup(opts.Profile)
		if err != nil {
			return 1, err
		}
		configRules = config.RulesFromRuleSet(config.RewriteRuleSet{
			ExcludeCaseInsensitive: eff.ExcludeCaseInsensitive,
			Excludes:               eff.Excludes,
			ExcludeFiles:           eff.ExcludeFiles,
		})
	}

	cliRules := config.RulesFromRuleSet(config.RewriteRuleSet{
		Excludes:      opts.Excludes,
		IExcludes:     opts.IExcludes,
		ExcludeFiles:  opts.ExcludeFiles,
		IExcludeFiles: opts.IExcludeFiles,
	})

	runBody := func(ctx context.Context, stdout, stderr io.Writer) (int, error) {
		if err := s.ensureManagedRestic(ctx, "rewrite", stdout, stderr); err != nil {
			return 1, err
		}

		targetHosts, err := s.resolveRewriteHosts(ctx, opts, stderr)
		if err != nil {
			return 1, err
		}
		if len(targetHosts) == 0 {
			writeLogLine(stdout, "[restic-ops] rewrite: no matching snapshots found in repository\n")
			return 0, nil
		}

		type hostPlan struct {
			host  string
			rules config.ResolvedRewriteRules
		}
		plans := make([]hostPlan, 0, len(targetHosts))
		for _, host := range targetHosts {
			var rules config.ResolvedRewriteRules
			if rewriteCfg != nil {
				hostRules, err := rewriteCfg.ResolveHostRules(host)
				if err != nil {
					return 1, err
				}
				rules = rules.Merge(hostRules)
			}
			rules = rules.Merge(configRules).Merge(cliRules)
			if rules.IsEmpty() {
				writeLogLine(stdout, "[restic-ops] rewrite: skipping host %s (no exclude rules)\n", host)
				continue
			}
			plans = append(plans, hostPlan{host: host, rules: rules})
		}

		if len(plans) == 0 {
			return 1, errors.New("rewrite requires at least one exclude pattern or exclude file for selected hosts")
		}

		mode := "dry-run"
		if opts.Apply {
			mode = "apply"
		}

		wroteRepo := false
		var opErr error
		opCode := 0

		for _, plan := range plans {
			writeLogLine(stdout, "[restic-ops] rewrite (%s): host=%s excludes=%d iexcludes=%d exclude_files=%d iexclude_files=%d\n",
				mode,
				plan.host,
				len(plan.rules.Excludes),
				len(plan.rules.IExcludes),
				len(plan.rules.ExcludeFiles),
				len(plan.rules.IExcludeFiles),
			)
			if opts.Apply {
				wroteRepo = true
			}
			code, err := s.restic.Rewrite(ctx, restic.RewriteArgs{
				Host:          plan.host,
				Tags:          opts.Tags,
				Excludes:      plan.rules.Excludes,
				IExcludes:     plan.rules.IExcludes,
				ExcludeFiles:  plan.rules.ExcludeFiles,
				IExcludeFiles: plan.rules.IExcludeFiles,
				DryRun:        !opts.Apply,
				Verbose:       !opts.Apply,
				Forget:        opts.Forget,
			}, stdout, stderr)
			if err == nil && code != 0 {
				err = fmt.Errorf("restic rewrite for host %q exited with code %d", plan.host, code)
			}
			if err != nil {
				writeLogLine(stderr, "ERROR: restic rewrite for host %q failed (exit %d): %v\n", plan.host, nonZero(code), err)
				opCode = nonZero(code)
				opErr = err
				break
			}
		}

		if opErr == nil && opts.Apply && opts.Forget && opts.Prune {
			writeLogLine(stdout, "[restic-ops] rewrite: running restic prune\n")
			code, pruneErr := s.restic.Prune(ctx, stdout, stderr)
			if pruneErr == nil && code != 0 {
				pruneErr = fmt.Errorf("restic prune exited with code %d", code)
			}
			if pruneErr != nil {
				writeLogLine(stderr, "ERROR: restic prune after rewrite failed (exit %d): %v\n", nonZero(code), pruneErr)
				opCode = nonZero(code)
				opErr = pruneErr
			}
		}

		var chownErr error
		if opts.Apply && wroteRepo && s.cfg.Maintenance.Chown.Enabled && ctx.Err() == nil {
			if cErr := s.chown(ctx, s.cfg.Maintenance.Chown, stdout); cErr != nil {
				writeLogLine(stderr, "ERROR: chown after rewrite failed: %v\n", cErr)
				chownErr = fmt.Errorf("%w: %w", errMaintenanceChown, cErr)
			}
		}

		if opErr != nil {
			return opCode, errors.Join(opErr, chownErr)
		}
		if chownErr != nil {
			return 1, chownErr
		}
		return 0, nil
	}

	if !opts.Apply {
		return runBody(ctx, s.consoleOut, s.consoleErr)
	}

	extra := []lockSpec{{name: repoMaintenanceLock, exclusive: true}}
	return s.runWrappedWithLocks(ctx, "rewrite", extra, true, runBody)
}

func (s *Service) resolveRewriteHosts(ctx context.Context, opts RewriteOptions, stderr io.Writer) ([]string, error) {
	if !opts.AllHosts {
		seen := make(map[string]struct{}, len(opts.Hosts))
		out := make([]string, 0, len(opts.Hosts))
		for _, raw := range opts.Hosts {
			h := strings.TrimSpace(raw)
			if h == "" {
				continue
			}
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			out = append(out, h)
		}
		return out, nil
	}

	snaps, err := s.restic.Snapshots(ctx, nil, stderr)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var out []string
	for _, snap := range snaps {
		h := strings.TrimSpace(snap.Hostname)
		if h == "" {
			continue
		}
		if _, ok := seen[h]; ok {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}
