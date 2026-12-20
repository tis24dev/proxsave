// Package orchestrator coordinates backup, restore, decrypt, and related workflows.
package orchestrator

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

func (w *restoreUIWorkflowRun) prepareBundleAndPlan() (fallbackToFullRestore bool, err error) {
	if err := w.prepareBundle(); err != nil {
		return false, err
	}

	fallbackToFullRestore, err = w.planPreparedBundle()
	if err != nil {
		return fallbackToFullRestore, err
	}
	return fallbackToFullRestore, nil
}

func (w *restoreUIWorkflowRun) planPreparedBundle() (bool, error) {
	w.detectTargetSystem()
	fallbackToFullRestore, err := w.analyzeArchive()
	if err != nil {
		return false, err
	}
	if err := w.confirmCompatibility(); err != nil || fallbackToFullRestore {
		return fallbackToFullRestore, err
	}
	if err := w.selectRestorePlan(); err != nil {
		return false, err
	}
	return false, w.configurePlanForRuntime()
}

func (w *restoreUIWorkflowRun) prepareBundle() error {
	candidate, prepared, err := prepareRestoreBundleFunc(w.ctx, w.cfg, w.logger, w.version, w.ui)
	if err != nil {
		return err
	}
	w.candidate = candidate
	w.prepared = prepared
	w.logger.Info("Restore target: system root (/); files will be written back to their original paths")
	warnLegacyImmutableGuards(w.logger)
	return nil
}

func (w *restoreUIWorkflowRun) detectTargetSystem() {
	w.systemType = restoreSystem.DetectCurrentSystem()
	w.logger.Info("Detected system type: %s", GetSystemTypeString(w.systemType))
}

func (w *restoreUIWorkflowRun) analyzeArchive() (bool, error) {
	available, decisionInfo, err := analyzeRestoreArchiveFunc(w.prepared.ArchivePath, w.logger)
	if err == nil {
		w.availableCategories = available
		w.decisionInfo = ensureRestoreDecisionInfo(decisionInfo)
		return false, nil
	}

	if errors.Is(err, errUnsafeRestoreArchive) {
		// Not a failure to analyze: a full restore would write the very entries flagged.
		return false, err
	}

	w.logger.Warning("Could not analyze categories: %v", err)
	w.availableCategories = nil
	w.decisionInfo = fallbackRestoreDecisionInfoFromManifest(w.candidate.Manifest)
	w.logger.Info("Falling back to full restore mode")
	return true, nil
}

func ensureRestoreDecisionInfo(info *RestoreDecisionInfo) *RestoreDecisionInfo {
	if info != nil {
		return info
	}
	return &RestoreDecisionInfo{}
}

func (w *restoreUIWorkflowRun) confirmCompatibility() error {
	warn := ValidateCompatibility(w.systemType, w.decisionInfo.BackupType)
	if warn == nil {
		return nil
	}
	w.logger.Warning("Compatibility check: %v", warn)
	proceed, err := w.ui.ConfirmCompatibility(w.ctx, warn)
	if err != nil {
		return err
	}
	if !proceed {
		return ErrRestoreAborted
	}
	return nil
}

func (w *restoreUIWorkflowRun) selectRestorePlan() error {
	categories, mode, err := w.selectModeAndCategories()
	if err != nil {
		return err
	}
	if mode == RestoreModeCustom {
		categories, err = maybeAddRecommendedCategoriesForTFA(w.ctx, w.ui, w.logger, categories, w.availableCategories)
		if err != nil {
			return err
		}
	}
	w.mode = mode
	w.plan = PlanRestore(w.decisionInfo.ClusterPayload, categories, w.systemType, mode)
	return nil
}

func (w *restoreUIWorkflowRun) selectModeAndCategories() ([]Category, RestoreMode, error) {
	for {
		mode, err := w.ui.SelectRestoreMode(w.ctx, w.systemType)
		if err != nil {
			return nil, mode, err
		}
		if mode != RestoreModeCustom {
			return GetCategoriesForMode(mode, w.systemType, w.availableCategories), mode, nil
		}

		categories, err := w.ui.SelectCategories(w.ctx, w.availableCategories, w.systemType)
		if errors.Is(err, errRestoreBackToMode) {
			continue
		}
		return categories, mode, err
	}
}

func (w *restoreUIWorkflowRun) configurePlanForRuntime() error {
	if err := w.selectPBSRestoreBehavior(); err != nil {
		return err
	}
	if err := w.selectClusterRestoreMode(); err != nil {
		return err
	}
	w.warnAccessControlHostnameMismatch()
	w.collapseStagingWhenUnavailable()
	return nil
}

func (w *restoreUIWorkflowRun) selectPBSRestoreBehavior() error {
	if !w.planNeedsPBSBehavior() {
		return nil
	}
	behavior, err := w.ui.SelectPBSRestoreBehavior(w.ctx)
	if err != nil {
		return err
	}
	w.plan.PBSRestoreBehavior = behavior
	w.logger.Info("PBS restore behavior: %s", behavior.DisplayName())
	return nil
}

func (w *restoreUIWorkflowRun) planNeedsPBSBehavior() bool {
	return w.plan.SystemType.SupportsPBS() &&
		(w.plan.HasCategoryID("pbs_host") ||
			w.plan.HasCategoryID("datastore_pbs") ||
			w.plan.HasCategoryID("pbs_remotes") ||
			w.plan.HasCategoryID("pbs_jobs") ||
			w.plan.HasCategoryID("pbs_notifications") ||
			w.plan.HasCategoryID("pbs_access_control") ||
			w.plan.HasCategoryID("pbs_tape"))
}

func (w *restoreUIWorkflowRun) selectClusterRestoreMode() error {
	if !w.plan.NeedsClusterRestore || !w.plan.ClusterBackup {
		return nil
	}
	w.logger.Info("PVE configuration database - in the backup: SAFE exports it, RECOVERY writes it to this host")
	choice, err := w.ui.SelectClusterRestoreMode(w.ctx)
	if err != nil {
		return err
	}
	return w.applyClusterRestoreChoice(choice)
}

func (w *restoreUIWorkflowRun) applyClusterRestoreChoice(choice ClusterRestoreMode) error {
	switch choice {
	case ClusterRestoreAbort:
		return ErrRestoreAborted
	case ClusterRestoreSafe:
		w.plan.ApplyClusterSafeMode(true)
		w.logger.Info("Selected SAFE cluster restore: /var/lib/pve-cluster will be exported only, not written to system")
	case ClusterRestoreRecovery:
		w.plan.ApplyClusterSafeMode(false)
		w.logger.Warning("Selected RECOVERY cluster restore: full cluster database will be restored; ensure other nodes are isolated")
		return w.refuseRecoveryOnQuorateCluster()
	default:
		return fmt.Errorf("invalid cluster restore mode selected")
	}
	return nil
}

// clusterRecoveryQuorumTimeout bounds the pvecm status probe; it is the timeout the
// post-apply cluster health check gives the same command.
const clusterRecoveryQuorumTimeout = 3 * time.Second

// clusterRecoveryRefusedError stops a RECOVERY on a member of a quorate cluster.
type clusterRecoveryRefusedError struct {
	nodes string
}

func (e *clusterRecoveryRefusedError) Error() string {
	return fmt.Sprintf("Cluster RECOVERY refused - quorate cluster, %s nodes online: its copy would replace the restored config.db", e.nodes)
}

// clusterRecoveryQuorumUnknownError stops a RECOVERY whose quorum cannot be read while
// corosync is not shown to be stopped.
type clusterRecoveryQuorumUnknownError struct {
	reason   string
	corosync string
}

func (e *clusterRecoveryQuorumUnknownError) Error() string {
	return fmt.Sprintf("Cluster RECOVERY refused - quorum unknown (%s), corosync %s: in a quorate cluster, its copy would replace the restored config.db", e.reason, e.corosync)
}

// refuseRecoveryOnQuorateCluster probes the quorum before any restore step runs. On a
// member of a quorate cluster with other nodes online, the config.db RECOVERY writes
// is thrown away: when pve-cluster starts again, pmxcfs syncs from the cluster leader
// and the restored database is replaced by the leader's copy, while the restore would
// still report success. A standalone node (no corosync.conf), a node alone in its
// cluster, and a node without quorum proceed as before. A node whose quorum cannot be
// read, pvecm missing included, goes to refuseUnknownQuorumUnlessCorosyncStopped.
func (w *restoreUIWorkflowRun) refuseRecoveryOnQuorateCluster() error {
	if _, clustered := detectCorosyncConfig(); !clustered {
		return nil
	}
	info, available, message := pvecmQuorumStatus(w.ctx, clusterRecoveryQuorumTimeout)
	if !available {
		return w.refuseUnknownQuorumUnlessCorosyncStopped("pvecm not available")
	}
	if message != "" {
		return w.refuseUnknownQuorumUnlessCorosyncStopped(message)
	}
	if !info.Quorate {
		return nil
	}
	nodes, err := strconv.Atoi(strings.TrimSpace(info.Nodes))
	if err != nil {
		return w.refuseUnknownQuorumUnlessCorosyncStopped("node count unreadable")
	}
	if nodes > 1 {
		return &clusterRecoveryRefusedError{nodes: info.Nodes}
	}
	return nil
}

// refuseUnknownQuorumUnlessCorosyncStopped decides a RECOVERY whose quorum could not be
// read. pvecm also fails when pmxcfs is down (no /etc/pve/corosync.conf) while corosync
// is up and quorate with its peers: pve-cluster would then start again, sync from the
// leader and drop the restored config.db. So the restore proceeds only on proof that
// corosync is stopped, "inactive" or "failed" from systemctl, which is also the state of
// the documented isolation (systemctl stop corosync). Any other state, or a state that
// cannot be read, refuses.
func (w *restoreUIWorkflowRun) refuseUnknownQuorumUnlessCorosyncStopped(reason string) error {
	state, message, available := systemctlServiceState(w.ctx, "corosync", clusterRecoveryQuorumTimeout)
	switch {
	case !available:
		return &clusterRecoveryQuorumUnknownError{reason: reason, corosync: "state unknown (systemctl not available)"}
	case state == "inactive" || state == "failed":
		w.logger.Warning("Cluster RECOVERY - quorum unknown (%s), corosync %s, proceeding", reason, state)
		return nil
	case state == "":
		return &clusterRecoveryQuorumUnknownError{reason: reason, corosync: "state unknown (" + message + ")"}
	default:
		return &clusterRecoveryQuorumUnknownError{reason: reason, corosync: state}
	}
}

func (w *restoreUIWorkflowRun) warnAccessControlHostnameMismatch() {
	if !w.plan.HasCategoryID("pve_access_control") && !w.plan.HasCategoryID("pbs_access_control") {
		return
	}
	currentHost, err := os.Hostname()
	backupHost := strings.TrimSpace(w.decisionInfo.BackupHostname)
	if err != nil || backupHost == "" || strings.TrimSpace(currentHost) == "" {
		return
	}
	if !accessControlHostIsOurs(backupHost, currentHost, w.runHostname) {
		w.logger.Warning("Access control/TFA: backup hostname=%s current hostname=%s; WebAuthn users may require re-enrollment if the UI origin (FQDN/port) changes", backupHost, currentHost)
	}
}

// unresolvedRunHostname is what resolveHostname in package main stamps when the
// machine cannot name itself at all. It names no host, so it never counts as this
// machine's identity: two machines that both failed to resolve must not look like
// one. internal/storage refuses the same sentinel, for the same reason; the two
// constants are kept separate so this package does not depend on a storage detail.
const unresolvedRunHostname = "unknown"

// accessControlHostIsOurs reports whether the restored bundle was written by THIS
// machine. It applies the rule retention uses (hostOwnsName in internal/storage):
// the backup's host is ours when it equals, once spelling is normalised, one of the
// names this machine answers to. Those names are what os.Hostname() reports (the
// kernel short name, usually "pve") and what this run resolved as its own write-side
// identity (resolveHostname in package main, which prefers "hostname -f", usually
// "pve.home.arpa"). The second one is the very function that stamped the hostname
// into the archive, so both sides of the comparison are spelled by the same
// resolver.
//
// There is deliberately no fold to the first label. "pve" and "pve.siteB.example"
// are two machines unless this machine answers to both, and folding them would
// silence this warning on exactly the cross-host restore it exists for: that is when
// the UI origin, and so the WebAuthn credential binding, has really changed and an
// admin can be locked out of the web UI.
//
// An empty runHost leaves the set at os.Hostname() alone, which is the strict rule
// this check had before it learned about the run identity: a missing plumb warns
// more, never less.
//
// It stays hostname-only, and deliberately does NOT learn the server identity that
// retention's ownership rule gained. The two rules are not the same question. This one
// asks whether the WebAuthn credential binding survived the restore, so a clone or a
// restored container that inherited the source machine's identity is exactly the case
// that MUST still warn. Retention's rule may widen on an identity because its failure
// mode is a directory that grows; this one's failure mode is an admin locked out of
// the web UI with no warning that it was coming.
func accessControlHostIsOurs(backupHost, currentHost, runHost string) bool {
	backup := types.NormalizeHostname(backupHost)
	if backup == "" {
		return false
	}
	if own := types.NormalizeHostname(currentHost); own != "" && own == backup {
		return true
	}
	// The sentinel is refused only for the resolved run identity. A machine the
	// kernel really does call "unknown" still recognises its own archives, just as
	// it did before, which is the same position internal/storage takes.
	own := types.NormalizeHostname(runHost)
	return own != "" && own != unresolvedRunHostname && own == backup
}

func (w *restoreUIWorkflowRun) collapseStagingWhenUnavailable() {
	if w.destRoot == "/" && isRealRestoreFS(restoreFS) {
		return
	}
	if len(w.plan.StagedCategories) == 0 {
		return
	}
	logging.DebugStep(w.logger, "restore", "Staging disabled (destRoot=%s realFS=%v): extracting %d staged category(ies) directly", w.destRoot, isRealRestoreFS(restoreFS), len(w.plan.StagedCategories))
	w.plan.NormalCategories = append(w.plan.NormalCategories, w.plan.StagedCategories...)
	w.plan.StagedCategories = nil
}

func (w *restoreUIWorkflowRun) confirmRestorePlan() error {
	if w.plan == nil {
		return ErrRestoreAborted
	}
	restoreConfig := &SelectiveRestoreConfig{
		Mode:       w.mode,
		SystemType: w.systemType,
		Metadata:   w.candidate.Manifest,
	}
	restoreConfig.SelectedCategories = append(restoreConfig.SelectedCategories, w.plan.NormalCategories...)
	restoreConfig.SelectedCategories = append(restoreConfig.SelectedCategories, w.plan.StagedCategories...)
	// Every export category goes to the export directory, including those moved there
	// for this run (pve_cluster in SAFE mode, another product's categories) whose
	// ExportOnly is false: flagged on copies, so the plan does not list their paths as
	// restored over the live system. The plan's own categories keep the flag as it is,
	// since applyClusterSafety moves pve_cluster back when SAFE is turned off.
	for _, cat := range w.plan.ExportCategories {
		cat.ExportOnly = true
		restoreConfig.SelectedCategories = append(restoreConfig.SelectedCategories, cat)
	}

	if err := w.ui.ShowRestorePlan(w.ctx, restoreConfig); err != nil {
		return err
	}
	confirmed, err := w.ui.ConfirmRestore(w.ctx)
	if err != nil {
		return err
	}
	if !confirmed {
		w.logger.Info("Restore operation cancelled by user")
		return ErrRestoreAborted
	}
	return nil
}
