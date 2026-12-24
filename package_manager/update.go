package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type updateApplication struct {
	oldRecord  *InstalledRecord
	oldMeta    *Metadata
	oldArchive string
	oldSHA     string
	latest     *plannedPackage
	plan       []*plannedPackage
}

// Update plans all replacements as one dependency graph. Every old rollback
// archive and every new payload is verified before the first hook or payload
// mutation. Old packages are staged dependents-first and replacements are
// installed dependency-first.
func (manager *Manager) Update() (err error) {
	if err := manager.ensureFS(); err != nil {
		return err
	}
	records, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	packages, err := manager.Repository.LoadIndex()
	if err != nil {
		return err
	}
	downloadResolver := &dependencyResolver{
		repository:         manager.Repository,
		ui:                 manager.ui,
		repositoryLoaded:   true,
		repositoryPackages: packages,
	}
	var applications []updateApplication
	excluded := make(map[string]bool)
	var roots []*plannedPackage
	for _, rec := range records {
		versions := packages[rec.Name]
		if len(versions) == 0 {
			manager.ui.warn("installed package %q has no repository entry; skipping", rec.Name)
			continue
		}
		selected, err := selectRepositoryPackage(versions)
		if err != nil {
			return fmt.Errorf("repository package %q: %w", rec.Name, err)
		}
		comparison := compareVersions(selected.Version, rec.Version)
		needsUpdate := comparison > 0 || comparison == 0 && (selected.Release > rec.Release || selected.Release == rec.Release && selected.Version != rec.Version)
		if !needsUpdate {
			continue
		}
		oldMeta, err := manager.installedMetadata(rec)
		if err != nil {
			return fmt.Errorf("prepare rollback for %q: %w", rec.Name, err)
		}
		oldArchive := filepath.Join(manager.cacheDir(), rec.FullName+".mcx")
		oldSHA, err := manager.hashStoredArchive(oldArchive)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("prepare rollback for %q: cached archive %q is required for a verified update", rec.Name, oldArchive)
			}
			return fmt.Errorf("prepare rollback for %q: %w", rec.Name, err)
		}
		if err := manager.validateExtractionCacheSHA(oldArchive, oldMeta, oldSHA); err != nil {
			return fmt.Errorf("prepare rollback for %q: %w", rec.Name, err)
		}
		latest, err := downloadResolver.downloadRepositoryPackage(selected)
		if err != nil {
			return err
		}
		applications = append(applications, updateApplication{oldRecord: rec, oldMeta: oldMeta, oldArchive: oldArchive, oldSHA: oldSHA, latest: latest})
		roots = append(roots, latest)
		excluded[rec.Name] = true
	}
	if len(applications) == 0 {
		manager.ui.writeStatus(ansiGreen, "No updates available")
		return manager.ui.Err()
	}
	plan, err := manager.resolveUpdateMany(roots, packages, excluded)
	if err != nil {
		return fmt.Errorf("plan updates: %w", err)
	}
	if err := manager.validateFinalDependencyGraph(plan); err != nil {
		return fmt.Errorf("plan updates: %w", err)
	}
	for index := range applications {
		applications[index].plan = plan
	}

	prepared := make([]*preparedPackage, 0, len(plan))
	defer func() {
		var cleanupErrors []error
		for _, pkg := range prepared {
			if cleanupErr := manager.cleanupPrepared(pkg); cleanupErr != nil {
				cleanupErrors = append(cleanupErrors, cleanupErr)
			}
		}
		if len(cleanupErrors) > 0 {
			err = errorsJoin(err, fmt.Errorf("prepared update cleanup failed: %w", errors.Join(cleanupErrors...)))
		}
	}()
	for _, pkg := range plan {
		item, err := manager.preparePackage(pkg)
		if err != nil {
			return err
		}
		prepared = append(prepared, item)
	}
	replacing := make(map[string]*InstalledRecord, len(applications))
	oldRecords := make([]*InstalledRecord, 0, len(applications))
	for _, application := range applications {
		replacing[application.oldRecord.Name] = application.oldRecord
		oldRecords = append(oldRecords, application.oldRecord)
	}
	if err := manager.preflightPayloads(prepared, replacing); err != nil {
		return err
	}
	oldOrdered, err := removalOrder(oldRecords)
	if err != nil {
		return err
	}
	removalPreflight, err := manager.preflightRemoval(oldOrdered)
	if err != nil {
		return err
	}
	for _, pkg := range prepared {
		if err := manager.publishPrepared(pkg); err != nil {
			return err
		}
	}

	oldTransaction, err := manager.newRemovalTransaction(removalPreflight)
	if err != nil {
		return err
	}
	oldRemoved := false
	committed := false
	var installedNew []*InstalledRecord
	defer func() {
		if err == nil || committed || !oldRemoved {
			return
		}
		rollbackErr := manager.rollbackInstalls(installedNew)
		oldRollbackErr := oldTransaction.rollback()
		if oldRollbackErr == nil {
			oldRollbackErr = removeRootTree(manager.rootFS, oldTransaction.rootRel)
		}
		rollbackErr = errorsJoin(rollbackErr, oldRollbackErr)
		if rollbackErr != nil {
			err = fmt.Errorf("%w; update rollback also failed; recovery data may remain in %q: %v", err, oldTransaction.rootRel, rollbackErr)
		} else {
			err = fmt.Errorf("%w; all package changes were rolled back (hook side effects may remain)", err)
		}
	}()
	if err := oldTransaction.remove(oldOrdered, false); err != nil {
		return fmt.Errorf("stage old packages: %w", err)
	}
	oldRemoved = true
	for _, pkg := range prepared {
		rec, installErr := manager.installPrepared(pkg)
		if installErr != nil {
			return fmt.Errorf("install replacement %q: %w", pkg.meta.FullName(), installErr)
		}
		installedNew = append(installedNew, rec)
	}
	for _, application := range applications {
		detail := fmt.Sprintf(" %s-%d -> %s-%d", application.oldRecord.Version, application.oldRecord.Release, application.latest.meta.Version, application.latest.meta.Release)
		manager.ui.writeStatus(ansiGreen, fmt.Sprintf("Updated %s%s", application.oldRecord.Name, detail))
		if err := manager.ui.Err(); err != nil {
			return err
		}
	}
	// Status output is part of the transaction: if it fails, the deferred
	// rollback still runs instead of skipping cleanup and purge as a commit would.
	committed = true
	if err := oldTransaction.finish(); err != nil {
		return fmt.Errorf("updates were installed, but old-payload transaction cleanup failed: %w", err)
	}
	if err := manager.purgeVersions(oldRecords); err != nil {
		return fmt.Errorf("updates were installed, but old-version purge failed: %w", err)
	}
	return nil
}

func (manager *Manager) restoreUpdate(application updateApplication) error {
	if application.oldArchive == "" || application.oldSHA == "" {
		return fmt.Errorf("no verified rollback archive for %q", application.oldRecord.FullName)
	}
	actualSHA, err := manager.hashStoredArchive(application.oldArchive)
	if err != nil {
		return err
	}
	if actualSHA != application.oldSHA {
		return fmt.Errorf("rollback archive %q changed during update", application.oldArchive)
	}
	pkg := &plannedPackage{meta: application.oldMeta, archivePath: application.oldArchive, sha256: application.oldSHA}
	prepared, err := manager.preparePackage(pkg)
	if err != nil {
		return err
	}
	defer manager.cleanupPrepared(prepared)
	if err := manager.preflightPayloads([]*preparedPackage{prepared}, nil); err != nil {
		return err
	}
	if err := manager.publishPrepared(prepared); err != nil {
		return err
	}
	_, err = manager.installPrepared(prepared)
	return err
}

// Kept for internal callers that restore one application outside Update.
func (manager *Manager) rollbackUpdate(application updateApplication) error {
	current, err := manager.Store.LoadInstalled(application.oldRecord.Name)
	if err == nil {
		if err := manager.removeRecordFiles(current); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return manager.restoreUpdate(application)
}
