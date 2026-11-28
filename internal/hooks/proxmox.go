package hooks

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/neoautomata/restic-ops/internal/config"
	"github.com/neoautomata/restic-ops/internal/runner"
)

const (
	defaultQMTimeout   = 2 * time.Minute
	maxQMListLineBytes = 1024 * 1024
	pveConfigPrefix    = "pve-config-"
	pveVMConfigPrefix  = "vm-config-"
)

func (m *Manager) runProxmoxPre(ctx context.Context, cfg config.ProxmoxHookConfig, stdout, stderr io.Writer) error {
	if err := validateFilenameFragment("proxmox config prefix", pveConfigPrefix); err != nil {
		return err
	}
	if err := validateFilenameFragment("proxmox VM config prefix", pveVMConfigPrefix); err != nil {
		return err
	}

	sqliteCfg := config.SQLiteHookConfig{
		Name:          "proxmox-config-db",
		SourceDB:      cfg.ConfigDB,
		BackupDir:     cfg.BackupDir,
		FilePrefix:    pveConfigPrefix,
		FileSuffix:    ".db",
		RetentionDays: cfg.RetentionDays,
		SQLiteBinary:  cfg.SQLiteBinary,
	}
	if err := m.runSQLiteBackup(ctx, sqliteCfg, stdout, stderr); err != nil {
		return err
	}

	if !cfg.DumpVMConfigs {
		return nil
	}

	qmBin := cfg.QMBinary
	if qmBin == "" {
		qmBin = "/usr/sbin/qm"
	}

	var listBuf bytes.Buffer
	listCtx, listCancel := withTimeout(ctx, 0, defaultQMTimeout)
	code, err := m.runHookCommand(listCtx, runner.CommandSpec{
		Name:   qmBin,
		Args:   []string{"list"},
		Stdout: &listBuf,
		Stderr: stderr,
	})
	listCancel()
	if err != nil {
		return fmt.Errorf("qm list failed (exit %d): %w", code, err)
	}

	vmids, err := ParseQMList(listBuf.Bytes())
	if err != nil {
		return err
	}
	dateStr := m.now().Format("2006-01-02")
	cleanDir := filepath.Clean(cfg.BackupDir)

	for _, vmid := range vmids {
		var cfgBuf bytes.Buffer
		cfgCtx, cfgCancel := withTimeout(ctx, 0, defaultQMTimeout)
		code, err := m.runHookCommand(cfgCtx, runner.CommandSpec{
			Name:   qmBin,
			Args:   []string{"config", vmid},
			Stdout: &cfgBuf,
			Stderr: stderr,
		})
		cfgCancel()
		if err != nil {
			return fmt.Errorf("qm config %s failed (exit %d): %w", vmid, code, err)
		}
		dest := filepath.Join(cleanDir, fmt.Sprintf("%s%s-%s", pveVMConfigPrefix, vmid, dateStr))
		if err := writeFileAtomic(cleanDir, dest, cfgBuf.Bytes(), 0o600); err != nil {
			return fmt.Errorf("write VM config %q: %w", dest, err)
		}
		_, _ = fmt.Fprintf(stdout, "[hook:proxmox] wrote %s\n", dest)
	}
	return nil
}

func (m *Manager) runProxmoxPost(cfg config.ProxmoxHookConfig, stdout io.Writer) error {
	retentionDays := cfg.EffectiveRetentionDays()
	_, err1 := PruneOldFiles(cfg.BackupDir, pveConfigPrefix, ".db", retentionDays, m.now(), stdout)
	_, err2 := PruneOldFiles(cfg.BackupDir, pveVMConfigPrefix, "", retentionDays, m.now(), stdout)
	return errors.Join(err1, err2)
}

// ParseQMList extracts numeric VMIDs from qm list tabular output.
func ParseQMList(raw []byte) ([]string, error) {
	var vmids []string
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), maxQMListLineBytes)
	firstLine := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if firstLine {
			firstLine = false
			if strings.HasPrefix(strings.ToUpper(line), "VMID") {
				continue
			}
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if isDigits(fields[0]) {
			vmids = append(vmids, fields[0])
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan qm list output: %w", err)
	}
	return vmids, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
