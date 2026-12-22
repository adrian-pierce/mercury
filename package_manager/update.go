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
	plan       []*plannedPackage
}

// Update replaces installed packages when the repository has a newer version
// or release. The index is fetched once, and old versions are retained until
// every replacement succeeds so any earlier error can roll back the command.
func (manager *Manager) Update() (err error) {
	records, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	packages, err := manager.Repository.LoadIndex()
	if err != nil {
		return err
	}
	resolver := &dependencyResolver{
		repository:         manager.Repository,
		ui:                 manager.ui,
		repositoryLoaded:   true,
		repositoryPackages: packages,
	}
	var applications []updateApplication
	committed := false
	defer func() {
		if err == nil || committed || len(applications) == 0 {
			return
		}
		if rollbackErr := manager.rollbackUpdates(applications); rollbackErr != nil {
			err = fmt.Errorf("%w; rollback also failed: %v", err, rollbackErr)
		} else {
			err = fmt.Errorf("%w; all package changes were rolled back", err)
		}
	}()

	for _, rec := range records {
		versions := packages[rec.Name]
		if len(versions) == 0 {
			manager.ui.warn("Installed package %q has no repository entry; skipping", rec.Name)
			continue
		}
		selected, err := selectRepositoryPackage(versions)
		if err != nil {
			return fmt.Errorf("Repository package %q — %w", rec.Name, err)
		}
		comparison := compareVersions(selected.Version, rec.Version)
		if comparison < 0 || (comparison == 0 && selected.Release <= rec.Release) {
			continue
		}
		if rec.FullName == "" {
			return fmt.Errorf("installed package %q has no full name; reinstall it before updating", rec.Name)
		}
		oldMeta, err := manager.installedMetadata(rec)
		if err != nil {
			return fmt.Errorf("prepare rollback for %s: %w", rec.Name, err)
		}
		oldArchive := filepath.Join(manager.cacheDir(), rec.FullName+".mcx")
		oldSHA := ""
		if sum, hashErr := hashFile(oldArchive); hashErr == nil {
			oldSHA = sum
			if err := manager.validateExtractionCache(oldArchive, oldMeta); err != nil {
				return fmt.Errorf("prepare rollback for %s: %w", rec.Name, err)
			}
		} else if os.IsNotExist(hashErr) {
			// The preserved extraction is sufficient for rollback when no old
			// archive is cached. Update cleanup uses the installed file list.
			oldArchive = ""
		} else {
			return fmt.Errorf("prepare rollback for %s: read cached archive %q: %w", rec.Name, oldArchive, hashErr)
		}
		latest, err := resolver.downloadRepositoryPackage(selected)
		if err != nil {
			return err
		}
		plan, err := manager.resolveUpdate(latest, packages)
		if err != nil {
			return fmt.Errorf("update %s: %w", rec.Name, err)
		}

		applications = append(applications, updateApplication{
			oldRecord: rec, oldMeta: oldMeta, oldArchive: oldArchive, oldSHA: oldSHA, plan: plan,
		})
		detail := fmt.Sprintf(" (%s-%d → %s-%d)", rec.Version, rec.Release, selected.Version, selected.Release)
		line := manager.ui.beginPackageStatus(ansiYellow, "Updating", rec.Name, detail)
		if err := manager.removeRecord(rec, false); err != nil {
			line.Close()
			return fmt.Errorf("update %s: %w", rec.Name, err)
		}
		for _, pkg := range plan {
			if err := manager.installPlannedPackage(pkg); err != nil {
				line.Close()
				return fmt.Errorf("update %s: install %s: %w", rec.Name, pkg.meta.FullName(), err)
			}
		}
		line.Finish(ansiGreen, "Updated", rec.Name, detail)
	}

	committed = true
	if len(applications) == 0 {
		fmt.Fprintln(manager.ui.out, "No updates available")
		return nil
	}
	oldRecords := make([]*InstalledRecord, 0, len(applications))
	for _, application := range applications {
		oldRecords = append(oldRecords, application.oldRecord)
	}
	if err := manager.purgeVersions(oldRecords); err != nil {
		return fmt.Errorf("updates were installed, but old-version purge failed: %w", err)
	}
	return nil
}

func (manager *Manager) rollbackUpdates(applications []updateApplication) error {
	var errs []error
	for index := len(applications) - 1; index >= 0; index-- {
		application := applications[index]
		if err := manager.rollbackUpdate(application); err != nil {
			errs = append(errs, fmt.Errorf("roll back %s: %w", application.oldRecord.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (manager *Manager) rollbackUpdate(application updateApplication) error {
	var errs []error
	// Plans are dependency-first, so remove replacement records in reverse.
	for index := len(application.plan) - 1; index >= 0; index-- {
		pkg := application.plan[index]
		rec, err := manager.Store.LoadInstalled(pkg.meta.Name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if rec.FullName != pkg.meta.FullName() {
			continue
		}
		if err := manager.removeRecordFiles(rec); err != nil {
			errs = append(errs, err)
		}
	}

	// A failed old-package removal can leave the old record behind. Clear it
	// before restoring the payload so installStored can recreate the record.
	current, err := manager.Store.LoadInstalled(application.oldRecord.Name)
	if err == nil {
		if err := manager.removeRecordFiles(current); err != nil {
			errs = append(errs, err)
		}
	} else if !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	if err := manager.restoreUpdate(application); err != nil {
		errs = append(errs, fmt.Errorf("restore %s: %w", application.oldRecord.FullName, err))
	}
	return errors.Join(errs...)
}

func (manager *Manager) restoreUpdate(application updateApplication) error {
	if application.oldArchive != "" {
		actualSHA, err := hashFile(application.oldArchive)
		switch {
		case err == nil && actualSHA != application.oldSHA:
			return fmt.Errorf("rollback archive %q changed during update", application.oldArchive)
		case err == nil:
			return manager.installArchive(application.oldArchive, application.oldMeta)
		case !os.IsNotExist(err):
			return fmt.Errorf("read rollback archive: %w", err)
		}
	}
	// No archive is required: the old extraction was preserved throughout the
	// update and is the rollback source when the cache entry is unavailable.
	return manager.installStored(application.oldMeta)
}
