package backup

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
)

// pveStorageListLimit is the most backup files the analysis of ONE PVE storage lists
// (all patterns together): a storage is written by hosts and guests that can plant any
// number of matching names, and every one costs a list line and a sample. The walk of a
// storage stops at the first file beyond it. A variable so tests can lower it.
var pveStorageListLimit = 10000

// pveSampleMinFreeBytes is the free space the working directory must keep after a sample
// copy (small or selected backups): below it the copies of that storage stop.
var pveSampleMinFreeBytes int64 = 1 << 30

// stagingFreeBytes returns the space available to the working directory's file system.
var stagingFreeBytes = func(ctx context.Context, dir string, timeout time.Duration) (int64, error) {
	st, err := safefs.Statfs(ctx, dir, timeout)
	if err != nil {
		return 0, err
	}
	_, available, _ := safefs.SpaceUsageFromStatfs(st)
	return available, nil
}

// backupOutputWrap is the writer the list and summary files of the analysis are written
// through; a variable so a test can make the working directory run out of space.
var backupOutputWrap = func(w io.Writer) io.Writer { return w }

type pveStorageEntry struct {
	Name    string
	Path    string
	Type    string
	Content string

	// Runtime status fields from `pvesh get /nodes/<node>/storage`.
	// These are optional and may be nil/empty depending on the data source
	// (e.g. storage.cfg parsing has no runtime status).
	Active  *bool
	Enabled *bool
	Status  string
}

func (s pveStorageEntry) pathKey() string {
	return collectorPathKey(s.Name)
}

type pveRuntimeInfo struct {
	Nodes    []string
	Storages []pveStorageEntry
}

type pveStorageScanResult struct {
	Storage         pveStorageEntry
	MetaDir         string
	DirSamples      []string
	DirSampleErr    error
	DiskUsage       string
	DiskUsageErr    error
	SampleFiles     []FileSummary
	SampleFilesErr  error
	FileSampleLines []string
	FileSampleErr   error
	SkipRemaining   bool
}

// defaultPVEBackupPatterns are the glob patterns used to recognise PVE backup
// files for sampling/analysis and for the opt-in small/selected copy. It includes
// the legacy vzdump compression variants (.lzo from lzop, .xz) so backups produced
// by older or non-default vzdump settings are not silently missed (issue #65).
var defaultPVEBackupPatterns = []string{
	"*.vma",
	"*.vma.gz",
	"*.vma.lz4",
	"*.vma.lzo",
	"*.vma.xz",
	"*.vma.zst",
	"*.tar",
	"*.tar.gz",
	"*.tar.lz4",
	"*.tar.lzo",
	"*.tar.xz",
	"*.tar.zst",
	"*.log",
	"*.notes",
}

// pveACLPrivExcludePatterns are the access-control credential files under
// /etc/pve/priv/ that must be dropped from the flat /etc/pve snapshot when
// BACKUP_PVE_ACL is disabled. They mirror the access-control material listed by
// the pve_access_control restore category (internal/orchestrator/categories.go)
// and the pve*CfgPath constants in internal/orchestrator/restore_access_control.go
// (kept in sync manually: internal/backup cannot import internal/orchestrator).
// The "**/priv/<file>.cfg" form anchors on the priv parent so it matches the
// path candidate "etc/pve/priv/shadow.cfg" (see matchesGlob/globToRegex) without
// touching priv/notifications.cfg (pve_notifications domain), authkey.key or acme/.
var pveACLPrivExcludePatterns = []string{
	"**/priv/shadow.cfg",
	"**/priv/token.cfg",
	"**/priv/tfa.cfg",
}

var errStopWalk = errors.New("stop walk")

// CollectPVEConfigs collects Proxmox VE specific configurations
func (c *Collector) CollectPVEConfigs(ctx context.Context) error {
	c.logger.Info("Collecting PVE configurations")
	state := newCollectionState(c)
	if err := runRecipe(ctx, newPVERecipe(), state); err != nil {
		return err
	}

	c.logger.Info("PVE configuration collection completed")
	return nil
}

func (c *Collector) populatePVEManifest() {
	if c == nil || c.config == nil {
		return
	}
	c.pveManifest = make(map[string]ManifestEntry)

	type manifestLogOpts struct {
		description     string
		disableHint     string
		log             bool
		countNotFound   bool
		notFoundMessage string
		// suppressNotFoundLog suppresses any log output when a file is not found.
		// This is useful for optional files that may not exist on a default installation.
		suppressNotFoundLog bool
	}

	logEntry := func(opts manifestLogOpts, entry ManifestEntry) {
		if !opts.log || strings.TrimSpace(opts.description) == "" {
			return
		}
		switch entry.Status {
		case StatusCollected:
			if entry.Size > 0 {
				c.logger.Info("  %s: collected (%s)", opts.description, FormatBytes(entry.Size))
			} else {
				c.logger.Info("  %s: collected", opts.description)
			}
		case StatusDisabled:
			if strings.TrimSpace(opts.disableHint) != "" {
				c.logger.Info("  %s: disabled (%s=false)", opts.description, opts.disableHint)
			} else {
				c.logger.Info("  %s: disabled", opts.description)
			}
		case StatusSkipped:
			c.logger.Info("  %s: skipped (excluded)", opts.description)
		case StatusNotFound:
			if opts.suppressNotFoundLog {
				return
			}
			if opts.notFoundMessage != "" {
				c.logger.Warning("%s", opts.notFoundMessage)
				return
			}
			if strings.TrimSpace(opts.disableHint) != "" {
				c.logger.Warning("  %s: not configured. If unused, set %s=false to disable.", opts.description, opts.disableHint)
			} else {
				c.logger.Warning("  %s: not configured", opts.description)
			}
		case StatusFailed:
			if strings.TrimSpace(entry.Error) != "" {
				c.logger.Warning("  %s: failed - %s", opts.description, entry.Error)
			} else {
				c.logger.Warning("  %s: failed", opts.description)
			}
		default:
			c.logger.Warning("  %s: failed - unknown status %s", opts.description, entry.Status)
		}
	}

	record := func(src string, enabled bool, opts manifestLogOpts) {
		if src == "" {
			return
		}
		dest := c.targetPathFor(src)
		key := pveManifestKey(c.tempDir, dest)
		entry := c.describePathForManifest(src, dest, enabled)
		c.pveManifest[key] = entry
		if opts.countNotFound && entry.Status == StatusNotFound {
			c.incFilesNotFound()
		}
		logEntry(opts, entry)
	}

	pveConfigPath := c.effectivePVEConfigPath()
	if pveConfigPath == "" {
		return
	}

	c.logger.Info("Collecting PVE configuration files:")

	// VM/CT configuration directories.
	record(filepath.Join(pveConfigPath, "qemu-server"), c.config.BackupVMConfigs, manifestLogOpts{
		description:   "VM configurations",
		disableHint:   "BACKUP_VM_CONFIGS",
		log:           true,
		countNotFound: true,
	})
	record(filepath.Join(pveConfigPath, "lxc"), c.config.BackupVMConfigs, manifestLogOpts{
		description:   "Container configurations",
		disableHint:   "BACKUP_VM_CONFIGS",
		log:           true,
		countNotFound: true,
	})

	// Firewall configuration.
	record(filepath.Join(pveConfigPath, "firewall"), c.config.BackupPVEFirewall, manifestLogOpts{
		description:   "Firewall configuration",
		disableHint:   "BACKUP_PVE_FIREWALL",
		log:           true,
		countNotFound: true,
	})
	if c.config.BackupPVEFirewall {
		nodesDir := filepath.Join(pveConfigPath, "nodes")
		if entries, err := os.ReadDir(nodesDir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				node := strings.TrimSpace(entry.Name())
				if node == "" {
					continue
				}
				record(filepath.Join(nodesDir, node, "host.fw"), true, manifestLogOpts{log: false})
			}
		}
	}

	// Access control configuration (PVE stores ACLs inside user.cfg).
	record(filepath.Join(pveConfigPath, "user.cfg"), c.config.BackupPVEACL, manifestLogOpts{
		description:   "User/ACL configuration",
		disableHint:   "BACKUP_PVE_ACL",
		log:           true,
		countNotFound: true,
	})
	record(filepath.Join(pveConfigPath, "domains.cfg"), c.config.BackupPVEACL, manifestLogOpts{
		description: "Domain configuration",
		disableHint: "BACKUP_PVE_ACL",
		log:         true,
		// domains.cfg may not exist on a default standalone PVE install (built-in realms only).
		// Don't warn or count as "missing" in that case.
		countNotFound:       false,
		suppressNotFoundLog: true,
	})
	// Access-control credential material under priv/ (gated by the same toggle).
	// These are absent on a fresh install with no custom users/tokens/2FA, so a
	// missing file is not an error.
	for _, privFile := range []struct{ name, description string }{
		{"shadow.cfg", "User password hashes"},
		{"token.cfg", "API token secrets"},
		{"tfa.cfg", "TFA secrets"},
	} {
		record(filepath.Join(pveConfigPath, "priv", privFile.name), c.config.BackupPVEACL, manifestLogOpts{
			description:         privFile.description,
			disableHint:         "BACKUP_PVE_ACL",
			log:                 true,
			countNotFound:       false,
			suppressNotFoundLog: true,
		})
	}

	// Scheduled jobs.
	record(filepath.Join(pveConfigPath, "jobs.cfg"), c.config.BackupPVEJobs, manifestLogOpts{
		description:   "Job configuration",
		disableHint:   "BACKUP_PVE_JOBS",
		log:           true,
		countNotFound: true,
	})
	record(filepath.Join(pveConfigPath, "vzdump.cron"), c.config.BackupPVEJobs, manifestLogOpts{
		description:   "VZDump cron",
		disableHint:   "BACKUP_PVE_JOBS",
		log:           true,
		countNotFound: true,
	})

	// Cluster configuration.
	record(c.corosyncSourcePath(), c.config.BackupClusterConfig, manifestLogOpts{
		description:         "Corosync configuration",
		disableHint:         "BACKUP_CLUSTER_CONFIG",
		log:                 true,
		countNotFound:       !c.standalonePVE,
		suppressNotFoundLog: c.standalonePVE,
	})
	record(filepath.Join(c.effectivePVEClusterPath(), "config.db"), true, manifestLogOpts{
		description:     "PVE configuration database",
		log:             true,
		countNotFound:   true,
		notFoundMessage: "PVE configuration database: file not found; database not backed up.",
	})
	record(c.systemPath("/etc/corosync/authkey"), c.config.BackupClusterConfig, manifestLogOpts{
		description:         "Corosync authkey",
		disableHint:         "BACKUP_CLUSTER_CONFIG",
		log:                 true,
		countNotFound:       !c.standalonePVE,
		suppressNotFoundLog: c.standalonePVE,
	})

	// VZDump configuration.
	record(c.effectiveVzdumpConfigPath(), c.config.BackupVZDumpConfig, manifestLogOpts{
		description:   "VZDump configuration",
		disableHint:   "BACKUP_VZDUMP_CONFIG",
		log:           true,
		countNotFound: true,
	})
}

func pveManifestKey(tempDir, dest string) string {
	if tempDir == "" || dest == "" {
		return filepath.ToSlash(dest)
	}
	rel, err := filepath.Rel(tempDir, dest)
	if err != nil {
		return filepath.ToSlash(dest)
	}
	rel = strings.TrimSpace(rel)
	if rel == "" || rel == "." {
		return filepath.ToSlash(dest)
	}
	return filepath.ToSlash(rel)
}

func (c *Collector) describePathForManifest(src, dest string, enabled bool) ManifestEntry {
	if !enabled {
		return ManifestEntry{Status: StatusDisabled}
	}
	if c.shouldExclude(src) || c.shouldExclude(dest) {
		return ManifestEntry{Status: StatusSkipped}
	}

	info, err := c.depLstat(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ManifestEntry{Status: StatusNotFound}
		}
		return ManifestEntry{Status: StatusFailed, Error: err.Error()}
	}
	if filepath.Clean(src) == filepath.Join(c.effectivePVEClusterPath(), "config.db") {
		// A recovery database must resolve to a regular file. Generic snapshot
		// entries may be directories or symlinks, including in dry-run mode.
		info, err = os.Stat(src)
		if err != nil {
			return ManifestEntry{Status: StatusFailed, Error: err.Error()}
		}
		if !info.Mode().IsRegular() {
			return ManifestEntry{Status: StatusFailed, Error: syscall.EINVAL.Error()}
		}
	}

	if c.dryRun {
		if info.Mode().IsRegular() {
			return ManifestEntry{Status: StatusCollected, Size: info.Size()}
		}
		return ManifestEntry{Status: StatusCollected}
	}

	if _, err := os.Lstat(dest); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ManifestEntry{Status: StatusFailed, Error: "not present in temp directory after collection"}
		}
		return ManifestEntry{Status: StatusFailed, Error: err.Error()}
	}

	if info.Mode().IsRegular() {
		return ManifestEntry{Status: StatusCollected, Size: info.Size()}
	}
	return ManifestEntry{Status: StatusCollected}
}

func (c *Collector) collectPVEConfigSnapshot(ctx context.Context) error {
	pveConfigPath := c.effectivePVEConfigPath()
	var extraExclude []string
	if !c.config.BackupVMConfigs {
		extraExclude = append(extraExclude, "qemu-server", "lxc")
	}
	if !c.config.BackupPVEFirewall {
		extraExclude = append(extraExclude, "firewall", "host.fw")
	}
	if !c.config.BackupPVEACL {
		extraExclude = append(extraExclude, "user.cfg", "domains.cfg")
		// ACLs/users are not just user.cfg/domains.cfg: the credential material
		// lives under priv/ (password hashes, API token secrets, TFA secrets).
		// Exclude it too so the toggle removes the whole access-control domain.
		extraExclude = append(extraExclude, pveACLPrivExcludePatterns...)
	}
	if !c.config.BackupPVEJobs {
		extraExclude = append(extraExclude, "jobs.cfg", "vzdump.cron")
	}
	if !c.config.BackupClusterConfig {
		extraExclude = append(extraExclude, "corosync.conf")
	}

	if len(extraExclude) > 0 {
		c.logger.Debug("PVE config exclusions enabled (disabled features): %s", strings.Join(extraExclude, ", "))
	}
	return c.withTemporaryExcludes(extraExclude, func() error {
		return c.safeCopyDir(ctx,
			pveConfigPath,
			c.targetPathFor(pveConfigPath),
			"PVE configuration")
	})
}

func (c *Collector) collectPVEClusterSnapshot(ctx context.Context, clustered bool) error {
	clusterPath := c.effectivePVEClusterPath()
	configDB := filepath.Join(clusterPath, "config.db")
	target := c.targetPathFor(configDB)

	// The core pmxcfs database contains credentials even when their flat files
	// are excluded. Only an explicit database exclusion removes that copy.
	if !c.config.BackupPVEACL && !c.shouldExclude(configDB) && !c.shouldExclude(target) {
		c.logger.Warning("PVE access control: BACKUP_PVE_ACL=false does not exclude secrets stored in config.db. To exclude this database and its sidecars, add config.db* to BACKUP_EXCLUDE_PATTERNS.")
	}

	if c.config.BackupClusterConfig {
		corosyncPath := c.corosyncSourcePath()
		if err := c.safeCopyFile(ctx, corosyncPath, c.targetPathFor(corosyncPath), "Corosync configuration"); err != nil {
			c.logger.Warning("Failed to copy corosync.conf: %v", err)
		}
		if clustered {
			// Never put the live database or WAL beside the independent snapshot.
			// Capture the database once, after the ordinary directory snapshot.
			var databaseFiles []string
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				databaseFiles = append(databaseFiles, configDB+suffix, target+suffix)
			}
			err := c.withTemporaryExcludes(databaseFiles, func() error {
				return c.safeCopyDir(ctx, clusterPath, c.targetPathFor(clusterPath), "PVE cluster data")
			})
			if err != nil {
				c.logger.Warning("Failed to copy cluster data: %v", err)
			}
		} else {
			c.logger.Debug("Cluster not confirmed; skipping cluster data directory snapshot")
		}
		authkeySrc := c.systemPath("/etc/corosync/authkey")
		if err := c.safeCopyFile(ctx, authkeySrc, c.targetPathFor(authkeySrc), "Corosync authkey"); err != nil {
			c.logger.Warning("Failed to copy Corosync authkey: %v", err)
		}
	} else {
		c.logger.Skip("PVE cluster backup disabled")
		c.logger.Skip("Corosync configuration")
	}

	// config.db also backs standalone pmxcfs. BACKUP_CLUSTER_CONFIG controls
	// only cluster artifacts; explicit file exclusions still govern the database.
	if _, err := os.Stat(configDB); err == nil {
		c.logger.Debug("Copying PVE configuration database %s to %s", configDB, target)
		if err := c.snapshotSQLiteDB(ctx, configDB, target); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.logger.Debug("%v", err)
			c.logger.Info("PVE configuration database: falling back to a raw copy, which can tear mid-write and misses WAL data not yet checkpointed")
			c.logger.Warning("PVE configuration database: sqlite snapshot failed")
			// safeCopyFile intentionally accepts symlinks and dry-run paths.
			// Neither may turn a known invalid database into a collected file.
			if info, statErr := os.Stat(configDB); statErr == nil && !info.Mode().IsRegular() {
				return nil
			}
			if err := c.safeCopyFile(ctx, configDB, target, "PVE configuration database"); err != nil {
				c.logger.Warning("Failed to copy PVE configuration database %s: %v", configDB, err)
			}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		c.logger.Warning("Failed to stat PVE configuration database %s: %v", configDB, err)
	}
	return nil
}

func (c *Collector) collectPVEFirewallSnapshot(ctx context.Context) error {
	pveConfigPath := c.effectivePVEConfigPath()
	if c.config.BackupPVEFirewall {
		firewallSrc := filepath.Join(pveConfigPath, "firewall")
		if info, err := os.Stat(firewallSrc); err == nil {
			if info.IsDir() {
				if err := c.safeCopyDir(ctx,
					firewallSrc,
					c.targetPathFor(firewallSrc),
					"PVE firewall directory"); err != nil {
					c.logger.Warning("Failed to copy firewall directory: %v", err)
				}
			} else {
				if err := c.safeCopyFile(ctx,
					firewallSrc,
					c.targetPathFor(firewallSrc),
					"PVE firewall configuration"); err != nil {
					c.logger.Warning("Failed to copy firewall file: %v", err)
				}
			}
		} else if errors.Is(err, os.ErrNotExist) {
			c.logger.Debug("PVE firewall configuration not found (no rules configured) - skipping")
		} else {
			c.logger.Warning("Failed to access firewall configuration %s: %v", firewallSrc, err)
		}
	} else {
		c.logger.Skip("PVE firewall backup disabled.")
	}

	return nil
}

func (c *Collector) collectPVEVZDumpSnapshot(ctx context.Context) error {
	if c.config.BackupVZDumpConfig {
		c.logger.Info("Collecting VZDump backup configuration")
		vzdumpPath := c.effectiveVzdumpConfigPath()
		if err := c.safeCopyFile(ctx,
			vzdumpPath,
			c.targetPathFor(vzdumpPath),
			"VZDump configuration"); err != nil {
			c.logger.Warning("Failed to copy VZDump configuration: %v", err)
		}
	} else {
		c.logger.Skip("VZDump configuration backup disabled.")
	}

	return nil
}

// pveRuntimeCommandsApply reports whether the PVE runtime commands may run. Under
// SYSTEM_ROOT_PREFIX they would run in this system, not in the host mounted under the
// prefix: pvesh, pveum, pvecm, pvesm, pvenode and pveversion answer for this system's own
// /etc/pve and daemons, crontab and systemctl for its own schedules (measured on a Debian 13
// appliance: the container's timers and no root crontab, then exit 9 on the missing
// pveversion). The host's PVE files are read from under the prefix instead, and its crontabs
// and systemd units by the system recipe. The skip is logged once per run.
func (c *Collector) pveRuntimeCommandsApply() bool {
	if !c.hostRootPrefixActive() {
		return true
	}
	if !c.pveRuntimeSkipLogged {
		c.pveRuntimeSkipLogged = true
		c.logger.Info("PVE runtime commands - skipped under SYSTEM_ROOT_PREFIX, they would describe this system, not the host")
	}
	return false
}

func (c *Collector) collectPVECoreRuntime(ctx context.Context, commandsDir string, info *pveRuntimeInfo) error {
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	// pveversion is critical when it is installed. One that runs and fails is a broken PVE
	// toolchain. A missing one is pve-manager purged while pve-cluster, qemu-server and
	// pve-container stay (the ISO installer marks them manual), with /etc/pve still mounted
	// and holding the guest configuration: measured on PVE 9.2.2, failing on it there ended
	// the run at exit 9 with no archive, so it is skipped with a warning.
	if _, lookErr := c.depLookPath("pveversion"); lookErr != nil {
		c.logger.Warning("PVE version - skipped, pveversion is not installed")
	} else if err := c.safeCmdOutput(ctx,
		commandSpec("pveversion", "-v"),
		filepath.Join(commandsDir, "pveversion.txt"),
		"PVE version",
		true); err != nil {
		return fmt.Errorf("failed to get PVE version (critical): %w", err)
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pvenode", "config", "get"),
		filepath.Join(commandsDir, "node_config.txt"),
		"Node configuration",
		false); err != nil {
		return err
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pvesh", "get", "/version", "--output-format=json"),
		filepath.Join(commandsDir, "api_version.json"),
		"API version",
		false); err != nil {
		return err
	}

	if nodeData, err := c.captureCommandOutput(ctx,
		commandSpec("pvesh", "get", "/nodes", "--output-format=json"),
		filepath.Join(commandsDir, "nodes_status.json"),
		"node status",
		false); err != nil {
		c.logger.Warning("Failed to get node status: %v", err)
	} else if len(nodeData) > 0 {
		var nodes []struct {
			Node string `json:"node"`
		}
		if err := json.Unmarshal(nodeData, &nodes); err != nil {
			c.logger.Debug("Failed to parse node status JSON: %v", err)
		} else {
			for _, n := range nodes {
				if trimmed := strings.TrimSpace(n.Node); trimmed != "" {
					info.Nodes = append(info.Nodes, trimmed)
				}
			}
		}
	}

	return nil
}

func (c *Collector) collectPVEACLRuntime(ctx context.Context, commandsDir string) error {
	if !c.config.BackupPVEACL || !c.pveRuntimeCommandsApply() {
		return nil
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pveum", "user", "list", "--output-format=json"),
		filepath.Join(commandsDir, "pve_users.json"),
		"PVE users",
		false); err != nil {
		return err
	}
	if err := c.safeCmdOutput(ctx,
		commandSpec("pveum", "group", "list", "--output-format=json"),
		filepath.Join(commandsDir, "pve_groups.json"),
		"PVE groups",
		false); err != nil {
		return err
	}
	if err := c.safeCmdOutput(ctx,
		commandSpec("pveum", "role", "list", "--output-format=json"),
		filepath.Join(commandsDir, "pve_roles.json"),
		"PVE roles",
		false); err != nil {
		return err
	}
	if err := c.safeCmdOutput(ctx,
		commandSpec("pveum", "pool", "list", "--output-format=json"),
		filepath.Join(commandsDir, "pools.json"),
		"PVE resource pools",
		false); err != nil {
		return err
	}
	return nil
}

func (c *Collector) collectPVEClusterRuntime(ctx context.Context, commandsDir string, clustered bool) error {
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	if clustered && c.config.BackupClusterConfig {
		if err := c.safeCmdOutput(ctx,
			commandSpec("pvecm", "status"),
			filepath.Join(commandsDir, "cluster_status.txt"),
			"Cluster status",
			false); err != nil {
			return err
		}
		if err := c.safeCmdOutput(ctx,
			commandSpec("pvecm", "nodes"),
			filepath.Join(commandsDir, "cluster_nodes.txt"),
			"Cluster nodes",
			false); err != nil {
			return err
		}
		if err := c.safeCmdOutput(ctx,
			commandSpec("pvesh", "get", "/cluster/ha/status", "--output-format=json"),
			filepath.Join(commandsDir, "ha_status.json"),
			"HA status",
			false); err != nil {
			return err
		}
		if err := c.safeCmdOutput(ctx,
			commandSpec("pvesh", "get", "/cluster/mapping/pci", "--output-format=json"),
			filepath.Join(commandsDir, "mapping_pci.json"),
			"PCI resource mappings",
			false); err != nil {
			return err
		}
		if err := c.safeCmdOutput(ctx,
			commandSpec("pvesh", "get", "/cluster/mapping/usb", "--output-format=json"),
			filepath.Join(commandsDir, "mapping_usb.json"),
			"USB resource mappings",
			false); err != nil {
			return err
		}
		if err := c.safeCmdOutput(ctx,
			commandSpec("pvesh", "get", "/cluster/mapping/dir", "--output-format=json"),
			filepath.Join(commandsDir, "mapping_dir.json"),
			"Directory resource mappings",
			false); err != nil {
			return err
		}
	} else if clustered && !c.config.BackupClusterConfig {
		c.logger.Debug("Skipping cluster runtime commands: BACKUP_CLUSTER_CONFIG=false (clustered=%v)", clustered)
	}
	return nil
}

func (c *Collector) collectPVEStorageRuntime(ctx context.Context, commandsDir string, info *pveRuntimeInfo) error {
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	hostname, _ := os.Hostname()
	nodeName := shortHostname(hostname)
	if nodeName == "" {
		nodeName = hostname
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pvesh", "get", fmt.Sprintf("/nodes/%s/disks/list", nodeName), "--output-format=json"),
		filepath.Join(commandsDir, "disks_list.json"),
		"Disks list",
		false); err != nil {
		return err
	}

	storageJSONPath := filepath.Join(commandsDir, "storage_status.json")
	if storageData, err := c.captureCommandOutput(ctx,
		commandSpec("pvesh", "get", fmt.Sprintf("/nodes/%s/storage", nodeName), "--output-format=json"),
		storageJSONPath,
		"Storage status",
		false); err != nil {
		c.logger.Warning("Failed to query storage status: %v", err)
	} else if len(storageData) > 0 {
		storages, err := parseNodeStorageList(storageData)
		if err != nil {
			c.logger.Warning("Failed to parse storage status JSON: %v", err)
		} else {
			info.Storages = append(info.Storages, storages...)
			sort.Slice(info.Storages, func(i, j int) bool {
				return info.Storages[i].Name < info.Storages[j].Name
			})
		}
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pvesm", "status"),
		filepath.Join(commandsDir, "pvesm_status.txt"),
		"Storage manager status",
		false); err != nil {
		return err
	}

	return nil
}

func (c *Collector) finalizePVERuntimeInfo(info *pveRuntimeInfo) {
	hostname, _ := os.Hostname()
	if len(info.Nodes) == 0 {
		if short := shortHostname(hostname); short != "" {
			info.Nodes = append(info.Nodes, short)
		} else if hostname != "" {
			info.Nodes = append(info.Nodes, hostname)
		} else {
			info.Nodes = append(info.Nodes, "localhost")
		}
	} else {
		slices.Sort(info.Nodes)
	}
}

func parseNodeStorageList(data []byte) ([]pveStorageEntry, error) {
	parseOptionalBool := func(value any) *bool {
		if value == nil {
			return nil
		}
		switch v := value.(type) {
		case bool:
			b := v
			return &b
		case float64:
			b := v != 0
			return &b
		case string:
			s := strings.ToLower(strings.TrimSpace(v))
			if s == "" {
				return nil
			}
			switch s {
			case "1", "true", "yes", "on":
				b := true
				return &b
			case "0", "false", "no", "off":
				b := false
				return &b
			default:
				return nil
			}
		default:
			return nil
		}
	}

	var raw []struct {
		Storage string `json:"storage"`
		Name    string `json:"name"`
		Path    string `json:"path"`
		Type    string `json:"type"`
		Content string `json:"content"`
		Active  any    `json:"active"`
		Enabled any    `json:"enabled"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	entries := make([]pveStorageEntry, 0, len(raw))
	for _, item := range raw {
		name := strings.TrimSpace(item.Storage)
		if name == "" {
			name = strings.TrimSpace(item.Name)
		}
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		entries = append(entries, pveStorageEntry{
			Name:    name,
			Path:    strings.TrimSpace(item.Path),
			Type:    strings.TrimSpace(item.Type),
			Content: strings.TrimSpace(item.Content),
			Active:  parseOptionalBool(item.Active),
			Enabled: parseOptionalBool(item.Enabled),
			Status:  strings.TrimSpace(item.Status),
		})
	}
	return entries, nil
}

func (c *Collector) collectPVEQEMUConfigs(ctx context.Context) error {
	vmConfigDir := filepath.Join(c.effectivePVEConfigPath(), "qemu-server")
	if stat, err := os.Stat(vmConfigDir); err == nil && stat.IsDir() {
		if err := c.safeCopyDir(ctx,
			vmConfigDir,
			c.targetPathFor(vmConfigDir),
			"VM configurations"); err != nil {
			return fmt.Errorf("failed to copy VM configs: %w", err)
		}
	}
	return nil
}

func (c *Collector) collectPVELXCConfigs(ctx context.Context) error {
	lxcConfigDir := filepath.Join(c.effectivePVEConfigPath(), "lxc")
	if stat, err := os.Stat(lxcConfigDir); err == nil && stat.IsDir() {
		if err := c.safeCopyDir(ctx,
			lxcConfigDir,
			c.targetPathFor(lxcConfigDir),
			"Container configurations"); err != nil {
			return fmt.Errorf("failed to copy container configs: %w", err)
		}
	}
	return nil
}

func (c *Collector) collectPVEGuestInventory(ctx context.Context) error {
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	commandsDir, err := c.ensureCommandsDir("pve")
	if err != nil {
		return err
	}

	hostname, _ := os.Hostname()
	nodeName := shortHostname(hostname)
	if nodeName == "" {
		nodeName = hostname
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pvesh", "get", fmt.Sprintf("/nodes/%s/qemu", nodeName), "--output-format=json"),
		filepath.Join(commandsDir, "qemu_vms.json"),
		"QEMU VMs list",
		false); err != nil {
		return err
	}

	if err := c.safeCmdOutput(ctx,
		commandSpec("pvesh", "get", fmt.Sprintf("/nodes/%s/lxc", nodeName), "--output-format=json"),
		filepath.Join(commandsDir, "lxc_containers.json"),
		"LXC containers list",
		false); err != nil {
		return err
	}

	return nil
}

func (c *Collector) collectPVEBackupJobDefinitions(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	jobsDir := c.pveJobsDir()
	if err := c.ensureDir(jobsDir); err != nil {
		return fmt.Errorf("failed to create jobs directory: %w", err)
	}

	if _, err := c.captureCommandOutput(ctx,
		commandSpec("pvesh", "get", "/cluster/backup", "--output-format=json"),
		filepath.Join(jobsDir, "backup_jobs.json"),
		"backup jobs",
		false); err != nil {
		return err
	}
	return nil
}

func (c *Collector) collectPVEBackupJobHistory(ctx context.Context, nodes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	jobsDir := c.pveJobsDir()
	if err := c.ensureDir(jobsDir); err != nil {
		return fmt.Errorf("failed to create jobs directory: %w", err)
	}

	seen := make(map[string]struct{})
	var firstErr error
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		node = strings.TrimSpace(node)
		if node == "" {
			continue
		}
		if _, ok := seen[node]; ok {
			continue
		}
		seen[node] = struct{}{}
		outputPath := filepath.Join(jobsDir, fmt.Sprintf("%s_backup_history.json", node))
		if _, err := c.captureCommandOutput(ctx,
			commandSpec("pvesh", "get", fmt.Sprintf("/nodes/%s/tasks", node), "--output-format=json", "--typefilter=vzdump"),
			outputPath,
			fmt.Sprintf("%s backup history", node),
			false); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *Collector) collectPVEVZDumpCronSnapshot(ctx context.Context) error {
	if err := c.safeCopyFile(ctx,
		c.systemPath("/etc/cron.d/vzdump"),
		filepath.Join(c.tempDir, "etc/cron.d/vzdump"),
		"VZDump cron schedule"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *Collector) effectivePVEConfigPath() string {
	if path := strings.TrimSpace(c.config.PVEConfigPath); path != "" {
		return c.systemPath(path)
	}
	return c.systemPath("/etc/pve")
}

// snapshotSQLiteDB captures a live SQLite database consistently via sqlite3's
// ".backup" dot-command (the online-backup API): it takes a shared lock, reads
// base+WAL as one coherent snapshot, and writes a plain journal-less database
// file - exactly what a verbatim restore wants. The 5s busy timeout rides out a
// pmxcfs commit holding the write lock. Any failure is the caller's cue to fall
// back to a raw copy, loudly.
func (c *Collector) snapshotSQLiteDB(ctx context.Context, src, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.shouldSkipCopy(src, dest) {
		return nil
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		c.logger.Warning("PVE configuration database: not a regular file %s", src)
		return &os.PathError{Op: "stat", Path: src, Err: syscall.EINVAL}
	}
	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would capture PVE configuration database via sqlite3 .backup: %s", dest)
		c.incFilesProcessed()
		return nil
	}
	if _, err := c.depLookPath("sqlite3"); err != nil {
		return fmt.Errorf("sqlite3 not available: %w", err)
	}
	if strings.ContainsAny(dest, `"`+"\n") {
		return fmt.Errorf("destination %q not representable in a sqlite3 dot-command", dest)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	// Publish only a successfully completed snapshot. A failed SQLite process
	// may leave a partial database; it must not survive a failed raw fallback
	// and then be mistaken for a collected artifact by the manifest.
	snapshot, err := os.CreateTemp(filepath.Dir(dest), ".config.db-snapshot-*")
	if err != nil {
		return err
	}
	snapshotPath := snapshot.Name()
	defer func() {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(snapshotPath + suffix)
		}
	}()
	if err := snapshot.Close(); err != nil {
		return err
	}
	out, err := c.depRunCommand(ctx, "sqlite3", "-readonly", "-cmd", ".timeout 5000", src, fmt.Sprintf(".backup %q", snapshotPath))
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%s: %w", msg, err)
		}
		return err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(dest + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			c.logger.Warning("PVE configuration database: cannot remove %s", filepath.Base(dest+suffix))
			c.logger.Debug("    Path: %s", dest+suffix)
			c.logger.Debug("    Error: %s", safefs.SystemErrorText(err))
			return err
		}
	}
	if err := os.Rename(snapshotPath, dest); err != nil {
		return err
	}
	c.incFilesProcessed()
	if info, statErr := os.Stat(dest); statErr == nil {
		c.addBytesCollected(info.Size())
	}
	c.logger.Debug("Successfully captured PVE configuration database via sqlite3 .backup: %s", dest)
	return nil
}

func (c *Collector) effectivePVEClusterPath() string {
	if path := strings.TrimSpace(c.config.PVEClusterPath); path != "" {
		return c.systemPath(path)
	}
	return c.systemPath("/var/lib/pve-cluster")
}

// targetPathFor is where a PVE source lands in the archive: its canonical host path,
// whatever PVE_CONFIG_PATH, PVE_CLUSTER_PATH, COROSYNC_CONFIG_PATH, VZDUMP_CONFIG_PATH,
// CEPH_CONFIG_PATH or SYSTEM_ROOT_PREFIX pointed the read at, so the restore categories
// (./etc/pve/, ./var/lib/pve-cluster/, ...) find it. It used to copy the source path as it
// was: under SYSTEM_ROOT_PREFIX=/host, /etc/pve landed in the archive as ./host/etc/pve and
// no restore category matched it.
func (c *Collector) targetPathFor(src string) string {
	clean := filepath.Clean(src)
	switch clean {
	case filepath.Clean(c.effectiveCorosyncConfigPath()):
		return filepath.Join(c.tempDir, "etc/pve/corosync.conf")
	case filepath.Clean(c.effectiveVzdumpConfigPath()):
		return filepath.Join(c.tempDir, "etc/vzdump.conf")
	}
	if rel, ok := pathRelWithin(c.effectivePVEConfigPath(), clean); ok {
		return filepath.Join(c.tempDir, "etc/pve", rel)
	}
	if rel, ok := pathRelWithin(c.effectivePVEClusterPath(), clean); ok {
		return filepath.Join(c.tempDir, "var/lib/pve-cluster", rel)
	}
	for _, cephRoot := range c.cephConfigPaths() {
		if rel, ok := pathRelWithin(cephRoot, clean); ok {
			return filepath.Join(c.tempDir, "etc/ceph", rel)
		}
	}
	if c.hostRootPrefixActive() {
		if rel, ok := pathRelWithin(c.config.SystemRootPrefix, clean); ok {
			clean = filepath.Join(string(os.PathSeparator), rel)
		}
	}
	if filepath.IsAbs(clean) {
		clean = strings.TrimPrefix(clean, string(os.PathSeparator))
	}
	clean = strings.Trim(clean, string(os.PathSeparator))
	if clean == "" || clean == "." {
		clean = "pve"
	}
	return filepath.Join(c.tempDir, clean)
}

// pathRelWithin returns path relative to root when path is root or lies under it.
func pathRelWithin(root, path string) (string, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	return rel, true
}

func (c *Collector) pveInfoDir() string {
	return filepath.Join(c.tempDir, "var/lib/pve-cluster/info")
}

func (c *Collector) pveJobsDir() string {
	return filepath.Join(c.pveInfoDir(), "jobs")
}

func (c *Collector) pveSchedulesDir() string {
	return filepath.Join(c.pveInfoDir(), "schedules")
}

func (c *Collector) pveReplicationDir() string {
	return filepath.Join(c.pveInfoDir(), "replication")
}

func (c *Collector) pveDatastoresBaseDir() string {
	return filepath.Join(c.pveInfoDir(), "datastores")
}

func (c *Collector) pveCephDir() string {
	return filepath.Join(c.pveInfoDir(), "ceph")
}

func (c *Collector) pveStorageIOTimeout() time.Duration {
	if c.config != nil && c.config.FsIoTimeoutSeconds > 0 {
		return time.Duration(c.config.FsIoTimeoutSeconds) * time.Second
	}
	return 0
}

func (c *Collector) collectPVEScheduleCrontab(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	schedulesDir := c.pveSchedulesDir()
	if err := c.ensureDir(schedulesDir); err != nil {
		return fmt.Errorf("failed to create schedules directory: %w", err)
	}

	if _, err := c.captureCommandOutput(ctx,
		commandSpec("crontab", "-l"),
		filepath.Join(schedulesDir, "root_crontab.txt"),
		"root crontab",
		false); err != nil {
		return fmt.Errorf("collectPVEScheduleCrontab: %w", err)
	}
	return nil
}

func (c *Collector) collectPVEScheduleTimers(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	schedulesDir := c.pveSchedulesDir()
	if err := c.ensureDir(schedulesDir); err != nil {
		return fmt.Errorf("failed to create schedules directory: %w", err)
	}
	if _, err := c.captureCommandOutput(ctx,
		commandSpec("systemctl", "list-timers", "--all", "--no-pager"),
		filepath.Join(schedulesDir, "systemd_timers.txt"),
		"systemd timers",
		false); err != nil {
		return fmt.Errorf("collectPVEScheduleTimers: %w", err)
	}
	return nil
}

func (c *Collector) collectPVEScheduleCronFiles(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cronDir := c.systemPath("/etc/cron.d")
	if entries, err := os.ReadDir(cronDir); err == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			lower := strings.ToLower(name)
			if strings.Contains(lower, "pve") || strings.Contains(lower, "proxmox") || strings.Contains(lower, "vzdump") {
				src := filepath.Join(cronDir, name)
				dest := filepath.Join(c.tempDir, "etc/cron.d", name)
				if err := c.safeCopyFile(ctx, src, dest, fmt.Sprintf("cron job %s", name)); err != nil {
					c.logger.Debug("Failed to copy cron job %s: %v", name, err)
				}
			}
		}
	}
	return nil
}

func (c *Collector) collectPVEReplicationDefinitions(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	repDir := c.pveReplicationDir()
	if err := c.ensureDir(repDir); err != nil {
		return fmt.Errorf("failed to create replication directory: %w", err)
	}

	if _, err := c.captureCommandOutput(ctx,
		commandSpec("pvesh", "get", "/cluster/replication", "--output-format=json"),
		filepath.Join(repDir, "replication_jobs.json"),
		"replication jobs",
		false); err != nil {
		return err
	}
	return nil
}

func (c *Collector) collectPVEReplicationStatus(ctx context.Context, nodes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	repDir := c.pveReplicationDir()
	if err := c.ensureDir(repDir); err != nil {
		return fmt.Errorf("failed to create replication directory: %w", err)
	}

	seen := make(map[string]struct{})
	var firstErr error
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		node = strings.TrimSpace(node)
		if node == "" {
			continue
		}
		if _, ok := seen[node]; ok {
			continue
		}
		seen[node] = struct{}{}
		outputPath := filepath.Join(repDir, fmt.Sprintf("%s_replication_status.json", node))
		if _, err := c.captureCommandOutput(ctx,
			commandSpec("pvesh", "get", fmt.Sprintf("/nodes/%s/replication", node), "--output-format=json"),
			outputPath,
			fmt.Sprintf("%s replication status", node),
			false); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *Collector) resolvePVEStorages(storages []pveStorageEntry) []pveStorageEntry {
	return c.augmentStoragesWithConfig(storages)
}

func (c *Collector) formatPVEStorageRuntime(storage pveStorageEntry) string {
	parts := make([]string, 0, 3)
	if storage.Active != nil {
		parts = append(parts, fmt.Sprintf("active=%v", *storage.Active))
	}
	if storage.Enabled != nil {
		parts = append(parts, fmt.Sprintf("enabled=%v", *storage.Enabled))
	}
	if status := strings.TrimSpace(storage.Status); status != "" {
		parts = append(parts, "status="+status)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, " ") + ")"
}

func (c *Collector) pveStorageUnavailableReason(storage pveStorageEntry) string {
	if storage.Enabled != nil && !*storage.Enabled {
		return "enabled=false"
	}
	if storage.Active != nil && !*storage.Active {
		return "active=false"
	}
	if status := strings.ToLower(strings.TrimSpace(storage.Status)); status != "" {
		switch status {
		case "available", "active", "ok":
		case "unknown", "inactive", "disabled", "unavailable", "error":
			return "status=" + status
		}
	}
	return ""
}

func describePVEOptionalBool(v *bool) string {
	if v == nil {
		return "unknown"
	}
	if *v {
		return "true"
	}
	return "false"
}

func (c *Collector) logPVEStorageSkipDetails(storage pveStorageEntry, reason string, err error) {
	if err != nil {
		c.logger.Debug(
			"PVE datastore skip details: name=%s path=%s type=%s content=%s active=%s enabled=%s status=%s reason=%s err=%v",
			storage.Name,
			storage.Path,
			storage.Type,
			storage.Content,
			describePVEOptionalBool(storage.Active),
			describePVEOptionalBool(storage.Enabled),
			strings.TrimSpace(storage.Status),
			reason,
			err,
		)
		return
	}
	c.logger.Debug(
		"PVE datastore skip details: name=%s path=%s type=%s content=%s active=%s enabled=%s status=%s reason=%s",
		storage.Name,
		storage.Path,
		storage.Type,
		storage.Content,
		describePVEOptionalBool(storage.Active),
		describePVEOptionalBool(storage.Enabled),
		strings.TrimSpace(storage.Status),
		reason,
	)
}

func (c *Collector) preparePVEStorageScan(ctx context.Context, storage pveStorageEntry, baseDir string, ioTimeout time.Duration) (*pveStorageScanResult, error) {
	if storage.Path == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if reason := c.pveStorageUnavailableReason(storage); reason != "" {
		status := strings.TrimPrefix(reason, "status=")
		switch {
		case reason == "enabled=false" || status == "disabled":
			c.logger.Skip(
				"PVE datastore %s ignored: disabled in Proxmox. Not scanning %s for vzdump backup files (PVE config backup continues).",
				storage.Name, storage.Path,
			)
		case reason == "active=false" || status == "inactive" || status == "unavailable":
			c.logger.Warning(
				"PVE datastore %s skipped: storage is offline. Not scanning %s for vzdump backup files. Mount/activate it, or disable it in Proxmox if unused.",
				storage.Name, storage.Path,
			)
		default:
			if strings.HasPrefix(reason, "status=") {
				c.logger.Warning(
					"PVE datastore %s skipped: Proxmox reports storage status %q. Not scanning %s for vzdump backup files. Fix storage status, or disable it in Proxmox if unused.",
					storage.Name, status, storage.Path,
				)
			} else {
				c.logger.Warning(
					"PVE datastore %s skipped: Proxmox reports the storage is not available. Not scanning %s for vzdump backup files. Fix storage status, or disable it in Proxmox if unused.",
					storage.Name, storage.Path,
				)
			}
		}
		c.logPVEStorageSkipDetails(storage, reason, nil)
		return nil, nil
	}

	c.logger.Info("Probing datastore %s (path=%s)%s", storage.Name, storage.Path, c.formatPVEStorageRuntime(storage))
	stat, err := safefs.Stat(ctx, c.systemPath(storage.Path), ioTimeout)
	if err != nil {
		if errors.Is(err, safefs.ErrTimeout) {
			c.logger.Warning("PVE datastore %s skipped: filesystem probe timed out for %s (%v). Not scanning for vzdump backup files.", storage.Name, storage.Path, err)
			c.logPVEStorageSkipDetails(storage, "filesystem_probe_timeout", err)
		} else if c.hostRootPrefixActive() {
			c.logPVEStorageNotVisible(storage, err)
		} else {
			c.logger.Warning("PVE datastore %s skipped: path %s not accessible (%v). Not scanning for vzdump backup files.", storage.Name, storage.Path, err)
			c.logPVEStorageSkipDetails(storage, "path_not_accessible", err)
		}
		return nil, nil
	}
	if !stat.IsDir() {
		c.logger.Warning("PVE datastore %s skipped: path %s is not a directory. Not scanning for vzdump backup files.", storage.Name, storage.Path)
		c.logPVEStorageSkipDetails(storage, "path_not_directory", nil)
		return nil, nil
	}
	if c.pveStorageMountNotCarried(storage, stat) {
		c.logPVEStorageNotVisible(storage, nil)
		return nil, nil
	}

	metaDir := filepath.Join(baseDir, storage.pathKey())
	if err := c.ensureDir(metaDir); err != nil {
		return nil, fmt.Errorf("failed to create metadata directory for %s: %w", storage.Name, err)
	}

	return &pveStorageScanResult{
		Storage: storage,
		MetaDir: metaDir,
	}, nil
}

// pveMountStorageTypes are the storage types whose path is always a mount point the PVE
// host mounts itself (under /mnt/pve).
var pveMountStorageTypes = map[string]bool{"nfs": true, "cifs": true, "cephfs": true, "glusterfs": true}

// pveStorageMountNotCarried reports a network storage seen under SYSTEM_ROOT_PREFIX as the
// bare mount point it leaves on the host root: the bind of the host root does not carry the
// separate mount, so the directory sits on the prefix root's own filesystem and reads empty.
// A storage "dir" on a separate host disk looks the same and cannot be told apart here.
func (c *Collector) pveStorageMountNotCarried(storage pveStorageEntry, info os.FileInfo) bool {
	if !c.hostRootPrefixActive() || !pveMountStorageTypes[strings.ToLower(strings.TrimSpace(storage.Type))] {
		return false
	}
	rootInfo, err := os.Stat(c.config.SystemRootPrefix)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	rootSt, rootOK := rootInfo.Sys().(*syscall.Stat_t)
	return ok && rootOK && st.Dev == rootSt.Dev
}

// logPVEStorageNotVisible reports a storage the host has but this system cannot see under
// SYSTEM_ROOT_PREFIX. It is not a fault of the storage, so it is not a warning: an appliance
// with a network storage would otherwise end every run with one.
func (c *Collector) logPVEStorageNotVisible(storage pveStorageEntry, err error) {
	c.logger.Info("PVE datastore %s skipped: path %s not visible under SYSTEM_ROOT_PREFIX (a separate mount is not carried into this system). Not scanning for vzdump backup files.", storage.Name, storage.Path)
	c.logPVEStorageSkipDetails(storage, "path_not_visible_under_prefix", err)
}

func (c *Collector) collectPVEStorageMetadataJSONStep(ctx context.Context, result *pveStorageScanResult, ioTimeout time.Duration) error {
	if result == nil || result.SkipRemaining {
		return nil
	}
	storage := result.Storage
	formatRuntime := c.formatPVEStorageRuntime(storage)

	meta := struct {
		Name              string        `json:"name"`
		Path              string        `json:"path"`
		Type              string        `json:"type"`
		Content           string        `json:"content,omitempty"`
		ScannedAt         time.Time     `json:"scanned_at"`
		SampleDirectories []string      `json:"sample_directories,omitempty"`
		DiskUsage         string        `json:"disk_usage,omitempty"`
		SampleFiles       []FileSummary `json:"sample_files,omitempty"`
	}{
		Name:      storage.Name,
		Path:      storage.Path,
		Type:      storage.Type,
		Content:   storage.Content,
		ScannedAt: time.Now(),
	}

	dirSamples, dirSampleErr := c.sampleDirectoriesBounded(ctx, c.systemPath(storage.Path), 2, 20, ioTimeout)
	if errors.Is(dirSampleErr, safefs.ErrTimeout) {
		c.logger.Warning("Skipping datastore %s (path=%s)%s: directory sampling timed out (%v)", storage.Name, storage.Path, formatRuntime, dirSampleErr)
		result.SkipRemaining = true
		return nil
	}
	if isContextCancellationError(ctx, dirSampleErr) {
		return dirSampleErr
	}
	if dirSampleErr != nil {
		c.logger.Debug("Directory sample for datastore %s failed: %v", storage.Name, dirSampleErr)
	}
	result.DirSamples = dirSamples
	result.DirSampleErr = dirSampleErr
	if len(dirSamples) > 0 {
		meta.SampleDirectories = dirSamples
	}

	diskUsageText, diskUsageErr := c.describeDiskUsage(ctx, c.systemPath(storage.Path), ioTimeout)
	if errors.Is(diskUsageErr, safefs.ErrTimeout) {
		c.logger.Warning("Skipping datastore %s (path=%s)%s: disk usage probe timed out (%v)", storage.Name, storage.Path, formatRuntime, diskUsageErr)
		result.SkipRemaining = true
		return nil
	}
	if isContextCancellationError(ctx, diskUsageErr) {
		return diskUsageErr
	}
	if diskUsageErr != nil {
		c.logger.Debug("Disk usage summary for %s failed: %v", storage.Name, diskUsageErr)
	} else {
		meta.DiskUsage = diskUsageText
	}
	result.DiskUsage = diskUsageText
	result.DiskUsageErr = diskUsageErr

	includePatterns := c.config.PxarFileIncludePatterns
	if len(includePatterns) == 0 {
		// Same default set as the analysis scan; keep them unified so legacy
		// variants stay in sync (issue #65).
		includePatterns = defaultPVEBackupPatterns
	}
	excludePatterns := c.config.PxarFileExcludePatterns

	fileSummaries, sampleFileErr := c.sampleFilesBounded(ctx, c.systemPath(storage.Path), includePatterns, excludePatterns, 3, 100, ioTimeout)
	if errors.Is(sampleFileErr, safefs.ErrTimeout) {
		c.logger.Warning("Skipping datastore %s (path=%s)%s: file sampling timed out (%v)", storage.Name, storage.Path, formatRuntime, sampleFileErr)
		result.SkipRemaining = true
		return nil
	}
	if isContextCancellationError(ctx, sampleFileErr) {
		return sampleFileErr
	}
	if sampleFileErr != nil {
		c.logger.Debug("Backup file sample for %s failed: %v", storage.Name, sampleFileErr)
	} else if len(fileSummaries) > 0 {
		meta.SampleFiles = fileSummaries
	}
	result.SampleFiles = fileSummaries
	result.SampleFilesErr = sampleFileErr

	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal metadata for %s: %w", storage.Name, err)
	}

	if err := c.writeReportFile(filepath.Join(result.MetaDir, "metadata.json"), metaBytes); err != nil {
		return err
	}

	return nil
}

func (c *Collector) collectPVEStorageMetadataTextStep(ctx context.Context, result *pveStorageScanResult, ioTimeout time.Duration) error {
	if result == nil || result.SkipRemaining {
		return nil
	}
	storage := result.Storage
	formatRuntime := c.formatPVEStorageRuntime(storage)

	readPath := c.systemPath(storage.Path)
	fileSampleLines, fileSampleErr := c.sampleMetadataFileStats(ctx, readPath, 3, 10, ioTimeout)
	if errors.Is(fileSampleErr, safefs.ErrTimeout) {
		c.logger.Warning("Skipping datastore %s (path=%s)%s: metadata sampling timed out (%v)", storage.Name, storage.Path, formatRuntime, fileSampleErr)
		result.SkipRemaining = true
		return nil
	}
	if isContextCancellationError(ctx, fileSampleErr) {
		return fileSampleErr
	}
	if fileSampleErr != nil {
		c.logger.Debug("General file sampling for %s failed: %v", storage.Name, fileSampleErr)
	}
	if readPath != storage.Path {
		// The sample lines name files by their full path: report the host's, not the prefix's.
		hostRoot := filepath.Clean(storage.Path)
		for i, line := range fileSampleLines {
			fileSampleLines[i] = strings.Replace(line, " "+readPath, " "+hostRoot, 1)
		}
	}
	result.FileSampleLines = fileSampleLines
	result.FileSampleErr = fileSampleErr

	if err := c.writeDatastoreMetadataText(
		result.MetaDir,
		storage,
		result.DirSamples,
		result.DirSampleErr,
		result.DiskUsage,
		result.DiskUsageErr,
		fileSampleLines,
		fileSampleErr,
	); err != nil {
		c.logger.Warning("Failed to write metadata.txt for %s: %v", storage.Name, err)
	}
	return nil
}

func (c *Collector) collectPVEStorageBackupAnalysisStep(ctx context.Context, result *pveStorageScanResult, ioTimeout time.Duration) error {
	if result == nil || result.SkipRemaining {
		return nil
	}
	c.logger.Info("Analyzing PVE backup files in datastore: %s", result.Storage.Name)
	return c.collectDetailedPVEBackups(ctx, result.Storage, result.MetaDir, ioTimeout)
}

func (c *Collector) writePVEStorageSummary(ctx context.Context, storages []pveStorageEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(storages) == 0 {
		return nil
	}

	var summary strings.Builder
	summary.WriteString("# PVE datastores detected on ")
	summary.WriteString(time.Now().Format(time.RFC3339))
	summary.WriteString("\n# Format: TYPE|NAME|PATH|CONTENT\n\n")

	for _, storage := range storages {
		fmt.Fprintf(&summary, "%s|%s|%s|%s\n",
			storage.Type,
			storage.Name,
			storage.Path,
			storage.Content)
	}
	fmt.Fprintf(&summary, "\n# Total datastores processed: %d\n", len(storages))

	return c.writeReportFile(filepath.Join(c.pveDatastoresBaseDir(), "detected_datastores.txt"), []byte(summary.String()))
}

func (c *Collector) collectDetailedPVEBackups(ctx context.Context, storage pveStorageEntry, metaDir string, ioTimeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	analysisDir := filepath.Join(metaDir, "backup_analysis")
	if err := c.ensureDir(analysisDir); err != nil {
		return fmt.Errorf("failed to create backup analysis directory: %w", err)
	}

	patterns := c.config.PxarFileIncludePatterns
	if len(patterns) == 0 {
		patterns = defaultPVEBackupPatterns
	}

	writers := c.newPatternWriters(storage, analysisDir, patterns)
	if len(writers) == 0 {
		c.logger.Debug("No valid backup patterns for datastore %s", storage.Name)
		return nil
	}
	c.logger.Info("Scanning for PVE backup files in datastore: %s (optimized single scan)", storage.Name)
	defer func() {
		for _, w := range writers {
			if err := w.Close(); err != nil {
				c.logger.Debug("Failed to close writer for pattern %s: %v", w.pattern, err)
				c.NoteStagingWriteError(err)
			}
		}
	}()

	var totalFiles int64
	var totalSize int64
	var matchedNames int64
	// listStopped records that the walk stopped at pveStorageListLimit; samplesStopped
	// that the sample copies stopped for lack of free space (reported once).
	listStopped, samplesStopped := false, false

	storageKey := storage.pathKey()

	var smallDir string
	if c.config.BackupSmallPVEBackups && c.config.MaxPVEBackupSizeBytes > 0 {
		smallDir = filepath.Join(c.tempDir, "var/lib/pve-cluster/small_backups", storageKey)
		if err := c.ensureDir(smallDir); err != nil {
			c.logger.Warning("Cannot create small backups directory %s: %v", smallDir, err)
			smallDir = ""
		}
	}

	includePattern := strings.TrimSpace(c.config.PVEBackupIncludePattern)
	var includeDir string
	if includePattern != "" {
		includeDir = filepath.Join(c.tempDir, "var/lib/pve-cluster/selected_backups", storageKey)
		if err := c.ensureDir(includeDir); err != nil {
			c.logger.Warning("Cannot create selected backups directory %s: %v", includeDir, err)
			includeDir = ""
		}
	}

	type dirItem struct {
		path string
	}
	readPath := c.systemPath(storage.Path)
	stack := []dirItem{{path: readPath}}

walk:
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}

		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if c.shouldExclude(item.path) {
			continue
		}
		staging, err := c.isStagingDirPath(ctx, item.path, ioTimeout)
		if err != nil {
			return err
		}
		if staging {
			continue
		}

		entries, err := safefs.ReadDir(ctx, item.path, ioTimeout)
		if err != nil {
			if errors.Is(err, safefs.ErrTimeout) {
				return err
			}
			c.logger.Debug("Skipping %s: %v", item.path, err)
			continue
		}

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}

			name := entry.Name()
			fullPath := filepath.Join(item.path, name)
			if c.shouldExclude(fullPath) {
				continue
			}
			if entry.IsDir() {
				stack = append(stack, dirItem{path: fullPath})
				continue
			}

			matchedWriters := make([]*patternWriter, 0, 2)
			for _, w := range writers {
				if matchPattern(name, w.pattern) {
					matchedWriters = append(matchedWriters, w)
				}
			}
			if len(matchedWriters) == 0 {
				continue
			}
			// A matching name counts before its stat: a name whose stat fails still
			// costs a stat, and a writer can plant any number of them.
			if matchedNames >= int64(pveStorageListLimit) {
				listStopped = true
				break walk
			}
			matchedNames++

			info, err := safefs.Stat(ctx, fullPath, ioTimeout)
			if err != nil {
				if errors.Is(err, safefs.ErrTimeout) {
					return err
				}
				c.logger.Debug("Failed to stat %s: %v", fullPath, err)
				continue
			}

			for _, w := range matchedWriters {
				if err := w.Write(fullPath, info); err != nil {
					c.logger.Debug("Failed to log %s for pattern %s: %v", fullPath, w.pattern, err)
					c.NoteStagingWriteError(err)
				}
			}
			if spaceErr := c.StagingNoSpaceErr(); spaceErr != nil {
				return spaceErr
			}

			totalFiles++
			totalSize += info.Size()

			if smallDir != "" && info.Size() <= c.config.MaxPVEBackupSizeBytes && !samplesStopped {
				if c.sampleFitsStaging(ctx, storage, info.Size(), ioTimeout, &samplesStopped) {
					if err := c.copyBackupSampleUpTo(ctx, fullPath, readPath, smallDir, fmt.Sprintf("small PVE backup %s", name), info.Size()); err != nil {
						c.logger.Debug("Failed to copy small backup %s: %v", fullPath, err)
						c.NoteStagingWriteError(err)
					}
				}
			}
			// The include pattern matches the host's path, not the prefix's. filepath.Rel
			// and Join clean both sides, so a storage.cfg path written with a trailing
			// slash ("path /var/lib/vz/") cannot put "//" in the middle and break a
			// pattern such as "vz/dump".
			hostPath := fullPath
			if rel, err := filepath.Rel(readPath, fullPath); err == nil {
				hostPath = filepath.Join(storage.Path, rel)
			}
			if includeDir != "" && strings.Contains(hostPath, includePattern) && !samplesStopped {
				if c.sampleFitsStaging(ctx, storage, info.Size(), ioTimeout, &samplesStopped) {
					if err := c.copyBackupSampleUpTo(ctx, fullPath, readPath, includeDir, fmt.Sprintf("selected PVE backup %s", name), info.Size()); err != nil {
						c.logger.Debug("Failed to copy pattern backup %s: %v", fullPath, err)
						c.NoteStagingWriteError(err)
					}
				}
			}
		}
	}

	stoppedAt := 0
	if listStopped {
		stoppedAt = pveStorageListLimit
	}
	if err := c.writePatternSummaryUpTo(storage, analysisDir, writers, totalFiles, totalSize, stoppedAt); err != nil {
		c.NoteStagingWriteError(err)
		return err
	}
	for _, w := range writers {
		if w.count == 0 {
			continue
		}
		c.logger.Info("Found %d backup files (%s) in datastore: %s", w.count, describePatternForLog(w.pattern), storage.Name)
	}
	if listStopped {
		c.logger.Info("PVE storage %s: more than %d backup files, list stopped", storage.Name, pveStorageListLimit)
	}
	return nil
}

// sampleFitsStaging reports whether a sample of size bytes can be copied and still leave
// pveSampleMinFreeBytes free in the working directory. The first copy that cannot sets
// *stopped and logs it, so the storage's remaining samples are not tried. A file system
// that cannot be measured does not stop the copies.
func (c *Collector) sampleFitsStaging(ctx context.Context, storage pveStorageEntry, size int64, ioTimeout time.Duration, stopped *bool) bool {
	if c.dryRun {
		return true // nothing is copied, nothing to measure
	}
	free, err := stagingFreeBytes(ctx, c.tempDir, ioTimeout)
	if err != nil {
		c.logger.Debug("Cannot measure the free space of %s, sample copies go on: %v", c.tempDir, err)
		return true
	}
	if free-size >= pveSampleMinFreeBytes {
		return true
	}
	c.logger.Debug("PVE storage %s: free=%d size=%d floor=%d, sample copies stop", storage.Name, free, size, pveSampleMinFreeBytes)
	*stopped = true
	c.logger.Warning("PVE storage %s: backup files not copied, less than 1 GB free in %s", storage.Name, c.tempDir)
	return false
}

func (c *Collector) newPatternWriters(storage pveStorageEntry, analysisDir string, patterns []string) []*patternWriter {
	writers := make([]*patternWriter, 0, len(patterns))
	seen := make(map[string]struct{})
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if _, ok := seen[pattern]; ok {
			continue
		}
		seen[pattern] = struct{}{}
		pw, err := newPatternWriter(storage.Name, storage.Path, analysisDir, pattern, c.dryRun)
		if err != nil {
			c.logger.Warning("Failed to prepare writer for pattern %s: %v", pattern, err)
			continue
		}
		pw.readRoot = c.systemPath(storage.Path)
		writers = append(writers, pw)
	}
	return writers
}

type patternWriter struct {
	pattern     string
	storageName string
	storagePath string
	// readRoot is where storagePath is read from, under SYSTEM_ROOT_PREFIX; empty means
	// storagePath itself.
	readRoot   string
	filePath   string
	file       *os.File
	writer     *bufio.Writer
	count      int64
	totalSize  int64
	errorCount int64
}

func newPatternWriter(storageName, storagePath, analysisDir, pattern string, dryRun bool) (*patternWriter, error) {
	clean := cleanPatternName(pattern)
	filename := fmt.Sprintf("%s_%s_list.txt", collectorPathKey(storageName), clean)
	filePath := filepath.Join(analysisDir, filename)

	// In dry-run mode, create a writer without an actual file
	if dryRun {
		return &patternWriter{
			pattern:     pattern,
			storageName: storageName,
			storagePath: storagePath,
			filePath:    filePath,
			file:        nil,
			writer:      nil,
		}, nil
	}

	file, err := createBackupOutputFile(filePath)
	if err != nil {
		return nil, err
	}
	writer := bufio.NewWriter(backupOutputWrap(file))
	header := fmt.Sprintf("# PVE backup files matching pattern: %s\n# Datastore: %s (%s)\n# Generated on: %s\n# Format: permissions size date path\n\n",
		pattern,
		storageName,
		storagePath,
		time.Now().Format(time.RFC3339),
	)
	if _, err := writer.WriteString(header); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &patternWriter{
		pattern:     pattern,
		storageName: storageName,
		storagePath: storagePath,
		filePath:    filePath,
		file:        file,
		writer:      writer,
	}, nil
}

func (pw *patternWriter) Write(path string, info os.FileInfo) error {
	// In dry-run mode, writer will be nil - just count without writing
	if pw.writer == nil {
		pw.count++
		pw.totalSize += info.Size()
		return nil
	}

	root := pw.storagePath
	if pw.readRoot != "" {
		root = pw.readRoot
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		rel = path
	}
	line := fmt.Sprintf("%s %10s %s %s\n",
		info.Mode().String(),
		FormatBytes(info.Size()),
		info.ModTime().Format(time.RFC3339),
		rel,
	)
	if _, err := pw.writer.WriteString(line); err != nil {
		pw.errorCount++
		return err
	}
	pw.count++
	pw.totalSize += info.Size()
	return nil
}

func (pw *patternWriter) Close() error {
	var err error
	if pw.writer != nil {
		if flushErr := pw.writer.Flush(); flushErr != nil {
			err = flushErr
		}
	}
	if pw.file != nil {
		if closeErr := pw.file.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}
	pw.writer = nil
	pw.file = nil
	return err
}

func cleanPatternName(pattern string) string {
	clean := strings.ReplaceAll(pattern, "*", "")
	clean = strings.ReplaceAll(clean, ".", "_")
	clean = strings.ReplaceAll(clean, "/", "_")
	if clean == "" {
		return "all"
	}
	return clean
}

func describePatternForLog(pattern string) string {
	trimmed := strings.Trim(pattern, "*")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" {
		return pattern
	}
	return trimmed
}

func matchPattern(name, pattern string) bool {
	matched, err := filepath.Match(pattern, name)
	if err != nil {
		return false
	}
	return matched
}

// isStagingDirPath reports whether path is the staging directory, however it was reached
// (an alias, a symlinked parent, SYSTEM_ROOT_PREFIX): the two are compared as directories.
// The stat is bounded like the rest of the walk; only its timeout is an error.
func (c *Collector) isStagingDirPath(ctx context.Context, path string, timeout time.Duration) (bool, error) {
	if c.tempDir == "" {
		return false, nil
	}
	info, err := safefs.Stat(ctx, path, timeout)
	if errors.Is(err, safefs.ErrTimeout) {
		return false, err
	}
	if err != nil {
		return false, nil
	}
	c.stagingRoot()
	return c.stagingInfo != nil && os.SameFile(info, c.stagingInfo), nil
}

// copyBackupSample stores src under destDir at its path below readRoot, so two samples
// with one file name never share a staging file. A symlink anywhere between destDir and
// the sample's parent refuses the copy: it would be followed as a directory.
func (c *Collector) copyBackupSample(ctx context.Context, src, readRoot, destDir, description string) error {
	return c.copyBackupSampleUpTo(ctx, src, readRoot, destDir, description, -1)
}

// copyBackupSampleUpTo is copyBackupSample reading at most admitted bytes of src (the size
// it was admitted at); a negative admitted is no limit. A file that grew past it fails and
// leaves no copy.
func (c *Collector) copyBackupSampleUpTo(ctx context.Context, src, readRoot, destDir, description string, admitted int64) error {
	rel, err := filepath.Rel(readRoot, src)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("sample %s is not below %s", src, readRoot)
	}
	if err := c.ensureDir(destDir); err != nil {
		return err
	}
	dest := filepath.Join(destDir, rel)
	cur := destDir
	for part := range strings.SplitSeq(filepath.Dir(rel), string(os.PathSeparator)) {
		if part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if fi, err := os.Lstat(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("sample %s: %s is a symlink in the backup", src, cur)
		}
	}
	return c.safeCopyFileUpTo(ctx, src, dest, description, admitted)
}

func (c *Collector) writePatternSummary(storage pveStorageEntry, analysisDir string, writers []*patternWriter, totalFiles, totalSize int64) (err error) {
	return c.writePatternSummaryUpTo(storage, analysisDir, writers, totalFiles, totalSize, 0)
}

// writePatternSummaryUpTo is writePatternSummary for a list that stopped at stoppedAt files
// (0: it did not stop).
func (c *Collector) writePatternSummaryUpTo(storage pveStorageEntry, analysisDir string, writers []*patternWriter, totalFiles, totalSize int64, stoppedAt int) (err error) {
	// Skip file creation in dry-run mode
	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would write backup summary for datastore: %s", storage.Name)
		return nil
	}

	summaryPath := filepath.Join(analysisDir, fmt.Sprintf("%s_backup_summary.txt", storage.pathKey()))
	file, err := createBackupOutputFile(summaryPath)
	if err != nil {
		return err
	}
	defer closeIntoErr(&err, file, "close PVE backup summary")

	writer := bufio.NewWriter(backupOutputWrap(file))
	writeSummaryf := func(format string, args ...any) error {
		_, err := fmt.Fprintf(writer, format, args...)
		return err
	}
	if err := writeSummaryf("# PVE Backup Files Summary for datastore: %s\n", storage.Name); err != nil {
		return err
	}
	if err := writeSummaryf("# Path: %s\n", storage.Path); err != nil {
		return err
	}
	if stoppedAt > 0 {
		if err := writeSummaryf("# List stopped at %d files\n", stoppedAt); err != nil {
			return err
		}
	}
	if err := writeSummaryf("# Generated on: %s\n\n", time.Now().Format(time.RFC3339)); err != nil {
		return err
	}

	for _, w := range writers {
		if err := writeSummaryf("## Files matching pattern: %s\n", w.pattern); err != nil {
			return err
		}
		if w.count == 0 {
			if _, err := fmt.Fprintln(writer, "  No files found"); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(writer); err != nil {
				return err
			}
			continue
		}
		if err := writeSummaryf("  Files: %d\n", w.count); err != nil {
			return err
		}
		if w.errorCount > 0 {
			if err := writeSummaryf("  Successfully analyzed: %d\n", w.count-w.errorCount); err != nil {
				return err
			}
			if err := writeSummaryf("  Files with errors: %d\n", w.errorCount); err != nil {
				return err
			}
		}
		if err := writeSummaryf("  Total size: %s\n\n", FormatBytes(w.totalSize)); err != nil {
			return err
		}
	}

	if _, err := fmt.Fprintln(writer, "## Overall Summary"); err != nil {
		return err
	}
	if err := writeSummaryf("Total backup files: %d\n", totalFiles); err != nil {
		return err
	}
	if err := writeSummaryf("Total backup size: %s\n", FormatBytes(totalSize)); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	return nil
}

func (c *Collector) collectPVECephConfigSnapshot(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if !c.isCephConfigured(ctx) {
		c.logger.Warning("Skipping Ceph collection: not detected. If unused, set BACKUP_CEPH_CONFIG=false to disable.")
		return nil
	}

	c.logger.Debug("Collecting Ceph cluster information")

	cephDir := c.pveCephDir()
	if err := c.ensureDir(cephDir); err != nil {
		return fmt.Errorf("failed to create ceph directory: %w", err)
	}

	for _, cephPath := range c.cephConfigPaths() {
		if info, err := os.Stat(cephPath); err == nil && info.IsDir() {
			if err := c.safeCopyDir(ctx,
				cephPath,
				c.targetPathFor(cephPath),
				fmt.Sprintf("Ceph configuration (%s)", cephPath)); err != nil {
				c.logger.Debug("Failed to copy Ceph configuration from %s: %v", cephPath, err)
			}
		}
	}
	return nil
}

func (c *Collector) collectPVECephRuntime(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cephDir := c.pveCephDir()
	if err := c.ensureDir(cephDir); err != nil {
		return fmt.Errorf("failed to create ceph directory: %w", err)
	}

	if c.config.HostBackupMode && c.hostRootPrefixActive() {
		// The Ceph CLI talks to the live cluster over the pmxcfs socket, which is not
		// reachable from the appliance container, so ceph -s would fail and write
		// nothing. Emit a positive marker so the missing runtime files read as "not
		// applicable in host-backup mode", not "collection broke"; the Ceph
		// configuration itself is captured from the file tree (issue #255).
		c.logger.Info("Ceph runtime status unavailable in host-backup mode (cluster socket not reachable from the appliance); Ceph configuration captured from %s", c.effectivePVEConfigPath())
		return nil
	}

	if _, err := c.depLookPath("ceph"); err != nil {
		c.logger.Debug("Ceph CLI not available, skipping Ceph command outputs")
		return nil
	}

	commands := []struct {
		cmd  CommandSpec
		file string
		desc string
	}{
		{commandSpec("ceph", "-s"), "ceph_status.txt", "Ceph status"},
		{commandSpec("ceph", "osd", "df"), "ceph_osd_df.txt", "Ceph OSD DF"},
		{commandSpec("ceph", "osd", "tree"), "ceph_osd_tree.txt", "Ceph OSD tree"},
		{commandSpec("ceph", "mon", "stat"), "ceph_mon_stat.txt", "Ceph mon stat"},
		{commandSpec("ceph", "pg", "stat"), "ceph_pg_stat.txt", "Ceph PG stat"},
		{commandSpec("ceph", "health", "detail"), "ceph_health.txt", "Ceph health"},
	}

	for _, command := range commands {
		if _, err := c.captureCommandOutput(ctx,
			command.cmd,
			filepath.Join(cephDir, command.file),
			command.desc,
			false); err != nil {
			return err
		}
	}

	return nil
}

func (c *Collector) createPVECoreAliases(ctx context.Context) error {
	baseInfoDir := c.pveInfoDir()
	if err := c.ensureDir(baseInfoDir); err != nil {
		return fmt.Errorf("failed to prepare PVE info directory: %w", err)
	}

	aliasMap := []struct {
		source string
		target string
	}{
		{
			source: filepath.Join(c.proxsaveCommandsDir("pve"), "nodes_status.json"),
			target: filepath.Join(baseInfoDir, "nodes_status.json"),
		},
		{
			source: filepath.Join(c.proxsaveCommandsDir("pve"), "storage_status.json"),
			target: filepath.Join(baseInfoDir, "storage_status.json"),
		},
		{
			source: filepath.Join(c.proxsaveCommandsDir("pve"), "pve_users.json"),
			target: filepath.Join(baseInfoDir, "user_list.json"),
		},
		{
			source: filepath.Join(c.proxsaveCommandsDir("pve"), "pve_groups.json"),
			target: filepath.Join(baseInfoDir, "group_list.json"),
		},
		{
			source: filepath.Join(c.proxsaveCommandsDir("pve"), "pve_roles.json"),
			target: filepath.Join(baseInfoDir, "role_list.json"),
		},
	}

	for _, entry := range aliasMap {
		if err := c.copyIfExists(ctx, entry.source, entry.target, "PVE info alias"); err != nil {
			c.logger.Debug("Skipping alias for %s: %v", entry.source, err)
		}
	}
	return nil
}

func (c *Collector) createPVEBackupHistoryAggregate(ctx context.Context) error {
	jobsDir := c.pveJobsDir()
	if err := c.ensureDir(jobsDir); err == nil {
		aggregatedHistory := filepath.Join(jobsDir, "backup_history.json")
		if err := c.aggregateBackupHistory(ctx, jobsDir, aggregatedHistory); err != nil {
			c.logger.Debug("Failed to aggregate backup history: %v", err)
		}
	} else {
		return fmt.Errorf("failed to prepare jobs directory for aliases: %w", err)
	}
	return nil
}

func (c *Collector) createPVEReplicationAggregate(ctx context.Context) error {
	replicationDir := c.pveReplicationDir()
	if err := c.ensureDir(replicationDir); err == nil {
		aggregatedStatus := filepath.Join(replicationDir, "replication_status.json")
		if err := c.aggregateReplicationStatus(ctx, replicationDir, aggregatedStatus); err != nil {
			c.logger.Debug("Failed to aggregate replication status: %v", err)
		}
		// Ensure replication_jobs.json exists by copying the collected one if present
		sourceJobs := filepath.Join(replicationDir, "replication_jobs.json")
		if _, err := os.Stat(sourceJobs); err != nil {
			// replication_jobs.json was not yet created; attempt to copy from temp path used earlier
			backupJobsPath := filepath.Join(c.pveJobsDir(), "replication_jobs.json")
			_ = c.copyIfExists(ctx, backupJobsPath, sourceJobs, "replication jobs alias")
		}
	} else {
		return fmt.Errorf("failed to prepare replication directory for aliases: %w", err)
	}
	return nil
}

func (c *Collector) createPVEVersionInfo(ctx context.Context) error {
	baseInfoDir := c.pveInfoDir()
	if err := c.ensureDir(baseInfoDir); err != nil {
		return fmt.Errorf("failed to prepare PVE info directory: %w", err)
	}
	if err := c.writePVEVersionInfo(ctx, baseInfoDir); err != nil {
		return err
	}
	return nil
}

func (c *Collector) copyIfExists(ctx context.Context, source, target, description string) error {
	if _, err := os.Stat(source); err != nil {
		return err
	}
	return c.safeCopyFile(ctx, source, target, description)
}

func (c *Collector) aggregateBackupHistory(ctx context.Context, jobsDir, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return err
	}

	var buffers []json.RawMessage
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, "_backup_history.json") {
			continue
		}
		path := filepath.Join(jobsDir, name)
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			c.logger.Debug("Failed to read %s: %v", path, readErr)
			continue
		}
		buffers = append(buffers, json.RawMessage(data))
	}

	var output []byte
	if len(buffers) == 0 {
		output = []byte("[]")
	} else if len(buffers) == 1 {
		output = buffers[0]
	} else {
		output = []byte("[\n")
		for i, buf := range buffers {
			output = append(output, buf...)
			if i < len(buffers)-1 {
				output = append(output, []byte(",\n")...)
			}
		}
		output = append(output, []byte("\n]")...)
	}

	return c.writeReportFile(target, output)
}

func (c *Collector) aggregateReplicationStatus(ctx context.Context, replicationDir, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(replicationDir)
	if err != nil {
		return err
	}

	var buffers []json.RawMessage
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, "_replication_status.json") {
			continue
		}
		path := filepath.Join(replicationDir, name)
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			c.logger.Debug("Failed to read %s: %v", path, readErr)
			continue
		}
		buffers = append(buffers, json.RawMessage(data))
	}

	var output []byte
	if len(buffers) == 0 {
		output = []byte("[]")
	} else if len(buffers) == 1 {
		output = buffers[0]
	} else {
		output = []byte("[\n")
		for i, buf := range buffers {
			output = append(output, buf...)
			if i < len(buffers)-1 {
				output = append(output, []byte(",\n")...)
			}
		}
		output = append(output, []byte("\n]")...)
	}
	return c.writeReportFile(target, output)
}

func (c *Collector) writePVEVersionInfo(ctx context.Context, baseInfoDir string) error {
	if !c.pveRuntimeCommandsApply() {
		return nil
	}
	versionFile := filepath.Join(baseInfoDir, "pve_version.txt")
	if err := c.safeCmdOutput(ctx, commandSpec("pveversion"), versionFile, "PVE version info", false); err != nil {
		return err
	}
	return nil
}

func (c *Collector) augmentStoragesWithConfig(storages []pveStorageEntry) []pveStorageEntry {
	configEntries := c.parseStorageConfigEntries()
	if len(configEntries) == 0 {
		return storages
	}

	merged := make(map[string]pveStorageEntry, len(storages)+len(configEntries))
	for _, entry := range storages {
		name := strings.ToLower(strings.TrimSpace(entry.Name))
		if name == "" {
			continue
		}
		merged[name] = entry
	}

	for _, entry := range configEntries {
		key := strings.ToLower(strings.TrimSpace(entry.Name))
		if key == "" {
			continue
		}
		existing, ok := merged[key]
		if !ok {
			merged[key] = entry
			continue
		}
		if strings.TrimSpace(existing.Path) == "" && strings.TrimSpace(entry.Path) != "" {
			existing.Path = entry.Path
		}
		if strings.TrimSpace(existing.Type) == "" && strings.TrimSpace(entry.Type) != "" {
			existing.Type = entry.Type
		}
		if strings.TrimSpace(existing.Content) == "" && strings.TrimSpace(entry.Content) != "" {
			existing.Content = entry.Content
		}
		merged[key] = existing
	}

	result := make([]pveStorageEntry, 0, len(merged))
	for _, entry := range merged {
		result = append(result, entry)
	}
	slices.SortFunc(result, func(a, b pveStorageEntry) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return result
}

func (c *Collector) parseStorageConfigEntries() []pveStorageEntry {
	storageCfg := filepath.Join(c.effectivePVEConfigPath(), "storage.cfg")
	file, err := os.Open(storageCfg)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	var (
		entries []pveStorageEntry
		current *pveStorageEntry
	)

	flushCurrent := func() {
		if current == nil {
			return
		}
		if strings.TrimSpace(current.Name) != "" {
			entries = append(entries, *current)
		}
		current = nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		if idx := strings.Index(trimmed, ":"); idx > 0 {
			kind := strings.TrimSpace(trimmed[:idx])
			name := strings.TrimSpace(trimmed[idx+1:])
			if kind != "" && name != "" && !strings.Contains(kind, " ") {
				flushCurrent()
				current = &pveStorageEntry{
					Name: name,
					Type: kind,
				}
				continue
			}
		}

		if current == nil {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		key := fields[0]
		value := strings.TrimSpace(trimmed[len(key):])
		value = strings.Trim(value, "\"")
		switch key {
		case "path":
			current.Path = value
		case "content":
			current.Content = strings.ReplaceAll(value, " ", "")
		}
	}
	if err := scanner.Err(); err != nil {
		c.logger.Debug("Failed to parse storage.cfg: %v", err)
	}
	flushCurrent()
	return entries
}

func (c *Collector) describeDiskUsage(ctx context.Context, path string, ioTimeout time.Duration) (string, error) {
	stat, err := safefs.Statfs(ctx, path, ioTimeout)
	if err != nil {
		return "", err
	}
	total, available, used := safefs.SpaceUsageFromStatfs(stat)
	if total <= 0 {
		return "", fmt.Errorf("invalid filesystem statistics for %s", path)
	}
	return fmt.Sprintf("Used: %s / Total: %s (Free: %s)",
		FormatBytes(used),
		FormatBytes(total),
		FormatBytes(available),
	), nil
}

func (c *Collector) sampleMetadataFileStats(ctx context.Context, root string, maxDepth, limit int, ioTimeout time.Duration) ([]string, error) {
	lines := make([]string, 0, limit)
	if limit <= 0 || maxDepth <= 0 {
		return lines, nil
	}

	root = filepath.Clean(root)
	type dirItem struct {
		path  string
		depth int
	}
	stack := []dirItem{{path: root, depth: 0}}

	for len(stack) > 0 && len(lines) < limit {
		if err := ctx.Err(); err != nil {
			return lines, err
		}

		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		entries, err := safefs.ReadDir(ctx, item.path, ioTimeout)
		if err != nil {
			return lines, err
		}

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return lines, err
			}

			full := filepath.Join(item.path, entry.Name())
			if entry.IsDir() {
				if item.depth+1 >= maxDepth {
					continue
				}
				stack = append(stack, dirItem{path: full, depth: item.depth + 1})
				continue
			}

			info, err := safefs.Stat(ctx, full, ioTimeout)
			if err != nil {
				if errors.Is(err, safefs.ErrTimeout) {
					return lines, err
				}
				continue
			}
			lines = append(lines, fmt.Sprintf("%s %d %s",
				info.ModTime().Format(time.RFC3339),
				info.Size(),
				full,
			))
			if len(lines) >= limit {
				break
			}
		}
	}

	return lines, nil
}

func (c *Collector) writeDatastoreMetadataText(
	metaDir string,
	storage pveStorageEntry,
	dirSamples []string,
	dirErr error,
	diskUsage string,
	diskErr error,
	fileSamples []string,
	fileErr error,
) error {
	var builder strings.Builder
	metadataErrors := 0

	fmt.Fprintf(&builder, "# Datastore: %s\n", storage.Name)
	fmt.Fprintf(&builder, "# Path: %s\n", storage.Path)
	if storage.Type != "" {
		fmt.Fprintf(&builder, "# Type: %s\n", storage.Type)
	}
	if storage.Content != "" {
		fmt.Fprintf(&builder, "# Content: %s\n", storage.Content)
	}
	fmt.Fprintf(&builder, "# Scanned on: %s\n\n", time.Now().Format(time.RFC3339))

	builder.WriteString("## Directory Structure (max 2 levels):\n")
	if len(dirSamples) == 0 {
		metadataErrors++
		builder.WriteString("# Error: Unable to scan directory structure\n")
		if dirErr != nil {
			fmt.Fprintf(&builder, "# CAUSE: %v\n", dirErr)
		}
		builder.WriteString("\n")
	} else {
		limit := dirSamples
		if len(limit) > 20 {
			limit = limit[:20]
		}
		for _, rel := range limit {
			if rel == "" || rel == "." {
				builder.WriteString(storage.Path)
			} else {
				builder.WriteString(filepath.Join(storage.Path, filepath.FromSlash(rel)))
			}
			builder.WriteByte('\n')
		}
		if len(dirSamples) > len(limit) {
			builder.WriteString("# ... output truncated ...\n")
		}
		builder.WriteString("\n")
	}

	builder.WriteString("## Disk Usage:\n")
	if diskUsage == "" {
		metadataErrors++
		builder.WriteString("# Error: Unable to calculate disk usage\n")
		if diskErr != nil {
			fmt.Fprintf(&builder, "# CAUSE: %v\n", diskErr)
		}
		builder.WriteString("\n")
	} else {
		builder.WriteString(diskUsage)
		builder.WriteString("\n\n")
	}

	builder.WriteString("## File Types (sample):\n")
	if len(fileSamples) == 0 {
		metadataErrors++
		builder.WriteString("# No sample files available\n")
		if fileErr != nil {
			fmt.Fprintf(&builder, "# CAUSE: %v\n", fileErr)
		}
		builder.WriteString("\n")
	} else {
		for _, line := range fileSamples {
			builder.WriteString(line)
			builder.WriteByte('\n')
		}
		builder.WriteString("\n")
	}

	if metadataErrors > 0 {
		builder.WriteString("## Data Quality Notes\n")
		fmt.Fprintf(&builder, "WARNING: Metadata collection encountered %d issue(s)\n", metadataErrors)
		builder.WriteString("This datastore information may be incomplete\n")
	}

	return c.writeReportFile(filepath.Join(metaDir, "metadata.txt"), []byte(builder.String()))
}

// pveClusterDetectionError keeps an observable fact separate from its system
// cause and state details. The validation brick chooses their visible levels;
// callers still retain the original cause through errors.Is/errors.As.
type pveClusterDetectionError struct {
	reason string
	cause  error
	detail string
}

func (e *pveClusterDetectionError) Error() string {
	if e.cause != nil {
		return e.reason + ": " + e.cause.Error()
	}
	return e.reason
}

func (e *pveClusterDetectionError) Unwrap() error { return e.cause }

// isClusteredPVE returns true for a configured cluster, false with no error only
// for a consistently observed standalone node, and an error for unknown state.
// Topology only affects cluster diagnostics; it never gates the core database.
func (c *Collector) isClusteredPVE(ctx context.Context) (clustered bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = fmt.Errorf("PVE cluster state is unknown: %w", resultErr)
		}
	}()

	inspect := func(path string) (os.FileInfo, error) {
		info, err := c.depStat(path)
		if errors.Is(err, os.ErrNotExist) {
			// A dangling Corosync symlink is residual cluster evidence, not
			// known absence. Preserve it rather than following it to ENOENT.
			return c.depLstat(path)
		}
		return info, err
	}
	configPaths := []string{c.effectiveCorosyncConfigPath(), c.systemPath("/etc/corosync/corosync.conf")}
	// overrideIsDir records that COROSYNC_CONFIG_PATH was a directory; the final
	// recheck then accepts a directory there, and still rejects a file.
	overrideIsDir := false
	for i, path := range configPaths {
		if info, err := inspect(path); err == nil {
			if i == 0 && info.IsDir() && filepath.Clean(path) != filepath.Clean(configPaths[1]) {
				// COROSYNC_CONFIG_PATH names a directory (issue 362). It is a
				// configuration mistake, not cluster evidence: say so and read
				// the standard Corosync path instead of ending as unknown.
				warn := c.logger.Debug
				if c.config.BackupClusterConfig {
					warn = c.logger.Warning
				}
				if strings.TrimSpace(c.config.CorosyncConfigPath) == "" {
					// An empty variable means the default path: never blame the
					// variable for a directory the operator did not name.
					c.logger.Debug("Corosync configuration: COROSYNC_CONFIG_PATH is empty, default %s", path)
					c.logger.Debug("Corosync configuration: %s is a directory", path)
					warn("Corosync configuration - %s is a directory, not a file; reading %s", path, configPaths[1])
				} else {
					c.logger.Debug("Corosync configuration: COROSYNC_CONFIG_PATH=%s", c.config.CorosyncConfigPath)
					c.logger.Debug("Corosync configuration: %s is a directory", path)
					warn("COROSYNC_CONFIG_PATH - points to a directory, not to corosync.conf; reading %s", configPaths[1])
				}
				overrideIsDir = true
				continue
			}
			if !info.Mode().IsRegular() {
				return false, &pveClusterDetectionError{reason: "cannot inspect " + path, cause: syscall.EINVAL}
			}
			// Even an incomplete configuration is cluster evidence. Never hide
			// missing cluster artifacts merely because parsing would fail.
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, &pveClusterDetectionError{reason: "cannot inspect " + path, cause: err}
		}
	}
	if c.hostRootPrefixActive() {
		// systemctl/pvecm address this namespace; a prefixed filesystem may
		// describe another host. Combining those observations is unsupported.
		return false, errors.ErrUnsupported
	}

	if _, err := c.depLookPath("pvecm"); err == nil {
		output, err := c.depRunCommand(ctx, "pvecm", "status")
		if err == nil && strings.Contains(string(output), "Cluster information") {
			return true, nil
		}
		if err != nil && !isPvecmMissingCorosyncConfig(string(output)) {
			return false, &pveClusterDetectionError{reason: "pvecm status failed", cause: err}
		}
		if err == nil {
			return false, &pveClusterDetectionError{reason: "pvecm status returned unrecognized output"}
		}
	} else {
		return false, &pveClusterDetectionError{reason: "cannot inspect pvecm", cause: err}
	}

	authkey := c.systemPath("/etc/corosync/authkey")
	if _, err := inspect(authkey); err == nil {
		return false, &pveClusterDetectionError{reason: "authkey found without Corosync configuration"}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, &pveClusterDetectionError{reason: "cannot inspect " + authkey, cause: err}
	}
	if _, err := c.depLookPath("systemctl"); err != nil {
		return false, &pveClusterDetectionError{reason: "systemctl unavailable", cause: err}
	}
	type serviceState struct{ active, sub, pid string }
	service := func(name string) (serviceState, error) {
		out, err := c.depRunCommand(ctx, "systemctl", "show", name, "--property=ActiveState,SubState,MainPID", "--no-pager")
		if err != nil {
			return serviceState{}, &pveClusterDetectionError{reason: "cannot query " + name, cause: err}
		}
		values := make(map[string]string)
		for line := range strings.SplitSeq(string(out), "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				values[key] = value
			}
		}
		state := serviceState{values["ActiveState"], values["SubState"], values["MainPID"]}
		valid := state.active == "inactive" && state.sub == "dead" && state.pid == "0"
		if name == "pve-cluster.service" {
			pid, err := strconv.ParseUint(state.pid, 10, 32)
			valid = err == nil && pid > 0 && state.active == "active" && state.sub == "running"
		}
		if !valid {
			return state, &pveClusterDetectionError{reason: "unexpected state for " + name, detail: fmt.Sprintf("State: %s/%s; PID: %s", state.active, state.sub, state.pid)}
		}
		return state, nil
	}
	corosync, err := service("corosync.service")
	if err != nil {
		return false, err
	}
	pmxcfs, err := service("pve-cluster.service")
	if err != nil {
		return false, err
	}

	readFile := os.ReadFile
	if c.deps.ReadFile != nil {
		readFile = c.deps.ReadFile
	}
	mountEvidence := func() (string, error) {
		data, err := readFile("/proc/self/mountinfo")
		if err != nil {
			return "", &pveClusterDetectionError{reason: "cannot read pmxcfs mount information", cause: err}
		}
		unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
		for line := range strings.SplitSeq(string(data), "\n") {
			left, right, ok := strings.Cut(line, " - ")
			fields, fs := strings.Fields(left), strings.Fields(right)
			if !ok || len(fields) < 6 || len(fs) < 3 {
				continue
			}
			if unescape.Replace(fields[4]) != c.effectivePVEConfigPath() {
				continue
			}
			if (fs[0] == "fuse" || fs[0] == "fuse.pmxcfs") && (fs[1] == "/dev/fuse" || fs[1] == "pmxcfs") && strings.Contains(","+fields[5]+",", ",rw,") {
				return line, nil
			}
		}
		return "", &pveClusterDetectionError{reason: "PVE configuration path is not mounted as pmxcfs"}
	}
	mount, err := mountEvidence()
	if err != nil {
		return false, err
	}
	cmdlinePath := filepath.Join("/proc", pmxcfs.pid, "cmdline")
	cmdline, err := readFile(cmdlinePath)
	if err != nil {
		return false, &pveClusterDetectionError{reason: "cannot inspect pmxcfs process", cause: err}
	}
	args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	if len(args) == 0 || filepath.Base(args[0]) != "pmxcfs" {
		return false, &pveClusterDetectionError{reason: "pmxcfs process is not running in normal mode"}
	}
	for _, arg := range args[1:] {
		// Normal service mode has no arguments. Permit foreground/debug only;
		// forced-local (-l), combined flags and unknown modes remain uncertain.
		if arg != "-f" && arg != "-d" && arg != "--foreground" && arg != "--debug" {
			return false, &pveClusterDetectionError{reason: "pmxcfs process is not running in normal mode"}
		}
	}
	membersPath := filepath.Join(c.effectivePVEConfigPath(), ".members")
	membersData, err := readFile(membersPath)
	if err != nil {
		return false, &pveClusterDetectionError{reason: "cannot read pmxcfs membership", cause: err}
	}
	var members struct {
		Nodename string          `json:"nodename"`
		Version  *uint64         `json:"version"`
		Cluster  json.RawMessage `json:"cluster"`
		Nodelist json.RawMessage `json:"nodelist"`
	}
	if err := json.Unmarshal(membersData, &members); err != nil || strings.TrimSpace(members.Nodename) == "" || members.Version == nil {
		return false, &pveClusterDetectionError{reason: "invalid pmxcfs membership data"}
	}
	if len(members.Cluster) > 0 || len(members.Nodelist) > 0 {
		return false, &pveClusterDetectionError{reason: "pmxcfs membership contains cluster evidence"}
	}
	nodesDir := filepath.Join(c.effectivePVEConfigPath(), "nodes")
	entries, err := os.ReadDir(nodesDir)
	if err != nil {
		return false, &pveClusterDetectionError{reason: "cannot inspect " + nodesDir, cause: err}
	}
	nodes := 0
	for _, entry := range entries {
		if entry.IsDir() {
			nodes++
			if entry.Name() != members.Nodename {
				return false, &pveClusterDetectionError{reason: "PVE node directories contain conflicting cluster evidence"}
			}
		}
	}
	if nodes != 1 {
		return false, &pveClusterDetectionError{reason: "PVE node directories contain conflicting cluster evidence"}
	}

	// Recheck mutable observations before suppressing any diagnostics. This is
	// evidence about the current configuration, never proof of its history.
	for i, path := range append(configPaths, authkey) {
		if info, err := inspect(path); err == nil {
			if i == 0 && overrideIsDir && info.IsDir() {
				continue
			}
			return false, &pveClusterDetectionError{reason: "Corosync configuration changed"}
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, &pveClusterDetectionError{reason: "cannot inspect " + path, cause: err}
		}
	}
	again, err := readFile(membersPath)
	if err != nil {
		return false, &pveClusterDetectionError{reason: "cannot read pmxcfs membership", cause: err}
	}
	if !bytes.Equal(again, membersData) {
		return false, &pveClusterDetectionError{reason: "pmxcfs membership changed during detection"}
	}
	for name, before := range map[string]serviceState{"corosync.service": corosync, "pve-cluster.service": pmxcfs} {
		after, err := service(name)
		if err != nil {
			return false, err
		}
		if after != before {
			return false, &pveClusterDetectionError{reason: "PVE service state changed during detection"}
		}
	}
	again, err = readFile(cmdlinePath)
	if err != nil {
		return false, &pveClusterDetectionError{reason: "cannot inspect pmxcfs process", cause: err}
	}
	if !bytes.Equal(again, cmdline) {
		return false, &pveClusterDetectionError{reason: "pmxcfs process is not running in normal mode"}
	}
	mountAgain, err := mountEvidence()
	if err != nil {
		return false, err
	}
	if mountAgain != mount {
		return false, &pveClusterDetectionError{reason: "PVE configuration path is not mounted as pmxcfs"}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, nil
}

func shortHostname(host string) string {
	if idx := strings.Index(host, "."); idx > 0 {
		return host[:idx]
	}
	return host
}

func (c *Collector) effectiveCorosyncConfigPath() string {
	corosyncPath := strings.TrimSpace(c.config.CorosyncConfigPath)
	if corosyncPath == "" {
		return filepath.Join(c.effectivePVEConfigPath(), "corosync.conf")
	}
	if filepath.IsAbs(corosyncPath) {
		// Honor SystemRootPrefix for an absolute override, like effectivePVEConfigPath.
		return c.systemPath(corosyncPath)
	}
	return filepath.Join(c.effectivePVEConfigPath(), corosyncPath)
}

// corosyncSourcePath is the corosync.conf that the dedicated copy and the PVE manifest
// read. A COROSYNC_CONFIG_PATH naming a directory (issue 362) falls back to the file
// under the PVE configuration path: the one the /etc/pve snapshot archives at the same
// destination, so a standalone node stays silent and a cluster reports its real size.
func (c *Collector) corosyncSourcePath() string {
	path := c.effectiveCorosyncConfigPath()
	if info, err := c.depStat(path); err == nil && info.IsDir() {
		return filepath.Join(c.effectivePVEConfigPath(), "corosync.conf")
	}
	return path
}

// effectiveVzdumpConfigPath resolves the vzdump.conf source, honoring an optional
// SystemRootPrefix for the default and for absolute overrides (mirroring corosync).
func (c *Collector) effectiveVzdumpConfigPath() string {
	vzdumpPath := strings.TrimSpace(c.config.VzdumpConfigPath)
	if vzdumpPath == "" {
		return c.systemPath("/etc/vzdump.conf")
	}
	if filepath.IsAbs(vzdumpPath) {
		return c.systemPath(vzdumpPath)
	}
	return filepath.Join(c.effectivePVEConfigPath(), vzdumpPath)
}

func isPvecmMissingCorosyncConfig(output string) bool {
	if output == "" {
		return false
	}
	lower := strings.ToLower(output)
	return strings.Contains(lower, "corosync config") && strings.Contains(lower, "does not exist")
}

func (c *Collector) isServiceActive(ctx context.Context, service string) bool {
	if service == "" {
		return false
	}
	if _, err := c.depLookPath("systemctl"); err != nil {
		return false
	}
	if _, err := c.depRunCommand(ctx, "systemctl", "is-active", service); err == nil {
		return true
	}
	return false
}

func (c *Collector) isCephConfigured(ctx context.Context) bool {
	for _, path := range c.cephConfigPaths() {
		if c.cephHasClusterConfig(path) || cephHasKeyring(path) {
			return true
		}
	}
	if c.cephServiceActive(ctx) {
		return true
	}
	if c.cephStorageConfigured(ctx) {
		return true
	}
	if c.cephStatusAvailable(ctx) {
		return true
	}
	if c.cephProcessesRunning(ctx) {
		return true
	}
	return false
}

func (c *Collector) cephConfigPaths() []string {
	paths := make([]string, 0, 3)
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		abs := path
		if !filepath.IsAbs(path) {
			abs = filepath.Clean(filepath.Join("/", path))
		}
		abs = c.systemPath(abs)
		if slices.Contains(paths, abs) {
			return
		}
		paths = append(paths, abs)
	}

	if c.config.CephConfigPath != "" {
		add(c.config.CephConfigPath)
	}
	// add() applies systemPath itself, so feed it the UN-prefixed pve config path;
	// effectivePVEConfigPath() is already prefixed and would double-prefix to
	// PREFIX/PREFIX/etc/pve/ceph.
	pveConfigRoot := strings.TrimSpace(c.config.PVEConfigPath)
	pveConfigRoot = cmp.Or(pveConfigRoot, "/etc/pve")
	add(filepath.Join(pveConfigRoot, "ceph"))
	add("/etc/ceph")
	return paths
}

func (c *Collector) cephHasClusterConfig(path string) bool {
	confPath := filepath.Join(path, "ceph.conf")
	data, err := c.readSystemFileFollowingSymlinks(confPath)
	if err != nil {
		return false
	}
	content := strings.ToLower(string(data))
	for _, key := range []string{"fsid", "mon_host", "mon_initial_members"} {
		if strings.Contains(content, key) {
			return true
		}
	}
	return false
}

// readSystemFileFollowingSymlinks reads a system file that may be reached through
// an absolute symlink into another subtree. Both the real-root and the
// SYSTEM_ROOT_PREFIX cases resolve through safefs.ReadFileInRoot, which re-anchors
// an absolute symlink target under the root (so /etc/ceph/ceph.conf ->
// /etc/pve/ceph.conf reads ROOT/etc/pve/ceph.conf instead of escaping) and stays
// confined at the syscall level via os.Root. On a real root the confinement root is
// "/", so re-anchoring is a no-op that resolves to the same absolute file a plain
// os.ReadFile would, while keeping the read out of a raw variable sink (structural
// gosec G304 remedy, not a suppression). Read-only; never writes under the root.
// This is the read side of the fix; copySymlinkFile keeps storing link targets
// verbatim so a restore onto a real host recreates the link correctly (issue #255).
func (c *Collector) readSystemFileFollowingSymlinks(path string) ([]byte, error) {
	root := strings.TrimSpace(c.config.SystemRootPrefix)
	root = cmp.Or(root, string(filepath.Separator))
	cleanRoot := filepath.Clean(root)
	rel := path
	switch {
	case path == cleanRoot:
		rel = "/"
	case strings.HasPrefix(path, cleanRoot+string(filepath.Separator)):
		rel = strings.TrimPrefix(path, cleanRoot)
	}
	return safefs.ReadFileInRoot(cleanRoot, rel)
}

func cephHasKeyring(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	found := false
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".keyring") {
			found = true
			return errStopWalk
		}
		return nil
	})
	if errors.Is(err, errStopWalk) {
		return true
	}
	return found
}

func (c *Collector) cephServiceActive(ctx context.Context) bool {
	hostname, _ := os.Hostname()
	short := shortHostname(hostname)
	services := []string{
		"ceph.target",
		"ceph-mon",
		"ceph-osd",
		"ceph-mds",
		"ceph-mgr",
	}
	if short != "" {
		services = append(services,
			fmt.Sprintf("ceph-mon@%s", short),
			fmt.Sprintf("ceph-osd@%s", short),
			fmt.Sprintf("ceph-mds@%s", short),
			fmt.Sprintf("ceph-mgr@%s", short))
	}
	if hostname != "" && hostname != short {
		services = append(services,
			fmt.Sprintf("ceph-mon@%s", hostname),
			fmt.Sprintf("ceph-osd@%s", hostname),
			fmt.Sprintf("ceph-mds@%s", hostname),
			fmt.Sprintf("ceph-mgr@%s", hostname))
	}
	for _, svc := range services {
		if c.isServiceActive(ctx, svc) {
			return true
		}
	}
	return false
}

func (c *Collector) cephStorageConfigured(ctx context.Context) bool {
	if _, err := c.depLookPath("pvesm"); err != nil {
		return false
	}
	output, err := c.depRunCommand(ctx, "pvesm", "status")
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(output))
	return strings.Contains(lower, "cephfs") || strings.Contains(lower, "rbd")
}

func (c *Collector) cephStatusAvailable(ctx context.Context) bool {
	if _, err := c.depLookPath("ceph"); err != nil {
		return false
	}
	statusCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := c.depRunCommand(statusCtx, "ceph", "-s"); err == nil {
		return true
	}
	return false
}

func (c *Collector) cephProcessesRunning(ctx context.Context) bool {
	if _, err := c.depLookPath("pgrep"); err != nil {
		return false
	}
	if _, err := c.depRunCommand(ctx, "pgrep", "-f", "ceph-"); err == nil {
		return true
	}
	return false
}
