package restic

import (
	"context"
	"io"
	"strings"
)

// RewriteArgs holds options for building a restic rewrite command.
type RewriteArgs struct {
	Host          string
	Tags          []string
	Excludes      []string
	IExcludes     []string
	ExcludeFiles  []string
	IExcludeFiles []string
	DryRun        bool
	Verbose       bool
	Forget        bool
}

// BuildRewriteArgs constructs the restic subcommand arguments for rewrite.
func BuildRewriteArgs(opts RewriteArgs) []string {
	args := []string{"rewrite"}
	if opts.DryRun {
		args = append(args, "--dry-run")
	}
	if opts.Verbose {
		args = append(args, "--verbose")
	}
	if opts.Forget {
		args = append(args, "--forget")
	}
	if h := strings.TrimSpace(opts.Host); h != "" {
		args = append(args, "--host", h)
	}
	for _, tag := range opts.Tags {
		if t := strings.TrimSpace(tag); t != "" {
			args = append(args, "--tag", t)
		}
	}
	for _, ex := range opts.Excludes {
		if p := strings.TrimSpace(ex); p != "" {
			args = append(args, "--exclude", p)
		}
	}
	for _, ex := range opts.IExcludes {
		if p := strings.TrimSpace(ex); p != "" {
			args = append(args, "--iexclude", p)
		}
	}
	for _, f := range opts.ExcludeFiles {
		if p := strings.TrimSpace(f); p != "" {
			args = append(args, "--exclude-file", p)
		}
	}
	for _, f := range opts.IExcludeFiles {
		if p := strings.TrimSpace(f); p != "" {
			args = append(args, "--iexclude-file", p)
		}
	}
	return args
}

// Rewrite runs restic rewrite with the provided options and streams output.
func (c *Client) Rewrite(ctx context.Context, opts RewriteArgs, stdout, stderr io.Writer) (int, error) {
	return c.Run(ctx, BuildRewriteArgs(opts), nil, stdout, stderr)
}

// Prune runs restic prune and streams output.
func (c *Client) Prune(ctx context.Context, stdout, stderr io.Writer) (int, error) {
	return c.Run(ctx, []string{"prune"}, nil, stdout, stderr)
}
