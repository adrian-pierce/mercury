package main

import (
	"fmt"
	"sort"
	"strings"
)

const maxDependencyDepth = 128

type dependencyVisitState int

const (
	dependencyPending dependencyVisitState = iota
	dependencyVisiting
	dependencyReady
)

type plannedPackage struct {
	meta        *Metadata
	archivePath string
	sha256      string
	state       dependencyVisitState
}

type dependencyResolver struct {
	repository *Repository
	ui         *userInterface
	installed  map[string]bool
	// installedConflicts contains the validated conflicts declared by each
	// installed package, allowing checks in the reverse direction as well.
	installedConflicts map[string]map[string]bool
	entries            map[string]*plannedPackage
	order              []*plannedPackage
	stack              []string

	repositoryLoaded   bool
	repositoryPackages map[string][]RepositoryPackage
}

func (manager *Manager) newDependencyResolver(exclude string) (*dependencyResolver, error) {
	var excluded map[string]bool
	if exclude != "" {
		excluded = map[string]bool{exclude: true}
	}
	return manager.newDependencyResolverExcept(excluded)
}

func (manager *Manager) newDependencyResolverExcept(excluded map[string]bool) (*dependencyResolver, error) {
	installed, err := manager.Store.ListInstalled()
	if err != nil {
		return nil, err
	}

	resolver := &dependencyResolver{
		repository:         manager.Repository,
		ui:                 manager.ui,
		installed:          make(map[string]bool, len(installed)),
		installedConflicts: make(map[string]map[string]bool, len(installed)),
		entries:            make(map[string]*plannedPackage),
	}
	for _, rec := range installed {
		if excluded[rec.Name] {
			continue
		}
		meta, err := manager.installedMetadata(rec)
		if err != nil {
			return nil, fmt.Errorf("load installed metadata for %q: %w", rec.Name, err)
		}
		// Keep the complete installed tuple check here as well as in the
		// metadata loader so a stale or hand-edited record cannot bypass it.
		if meta.Name != rec.Name || meta.Version != rec.Version || meta.Release != rec.Release || meta.FullName() != rec.FullName {
			return nil, fmt.Errorf("installed metadata for %q does not match its installed record", rec.Name)
		}
		resolver.installed[rec.Name] = true
		conflicts := make(map[string]bool, len(meta.Conflicts))
		for _, conflict := range meta.Conflicts {
			conflicts[conflict] = true
		}
		resolver.installedConflicts[rec.Name] = conflicts
	}
	return resolver, nil
}

func (manager *Manager) resolveDependencies(requests ...string) ([]*plannedPackage, error) {
	if len(requests) == 0 {
		return nil, fmt.Errorf("at least one package name is required")
	}
	uniqueRequests := make([]string, 0, len(requests))
	seenRequests := make(map[string]bool, len(requests))
	for _, request := range requests {
		// A bare name may legitimately end in .mcx. Only path-like requests
		// are local file requests; repository names are resolved below.
		if strings.ContainsAny(request, `/\`) || request == "." || request == ".." {
			return nil, fmt.Errorf("local package files are not supported; install a repository package by name")
		}
		if seenRequests[request] {
			continue
		}
		seenRequests[request] = true
		uniqueRequests = append(uniqueRequests, request)
	}

	resolver, err := manager.newDependencyResolver("")
	if err != nil {
		return nil, err
	}
	for _, request := range uniqueRequests {
		if resolver.installed[request] {
			return nil, fmt.Errorf("package %q is already installed", request)
		}

		root := resolver.entries[request]
		if root == nil {
			root, err = resolver.loadRepositoryPackage(request)
			if err != nil {
				return nil, err
			}
			if root == nil {
				return nil, fmt.Errorf("package %q not found in repository", request)
			}
			resolver.entries[root.meta.Name] = root
		}
		if resolver.installed[root.meta.Name] {
			return nil, fmt.Errorf("package %q is already installed", root.meta.Name)
		}
		if err := resolver.visit(root, 0); err != nil {
			return nil, err
		}
	}
	if err := resolver.validateConflicts(); err != nil {
		return nil, err
	}

	return resolver.order, nil
}

// resolveUpdate plans a replacement while ignoring the old record for the
// package being updated. Other installed packages continue to satisfy deps.
func (manager *Manager) resolveUpdate(root *plannedPackage, packages map[string][]RepositoryPackage) ([]*plannedPackage, error) {
	resolver, err := manager.newDependencyResolver(root.meta.Name)
	if err != nil {
		return nil, err
	}
	resolver.repositoryPackages = packages
	resolver.repositoryLoaded = true
	resolver.entries[root.meta.Name] = root
	if err := resolver.visit(root, 0); err != nil {
		return nil, err
	}
	if err := resolver.validateConflicts(); err != nil {
		return nil, err
	}
	return resolver.order, nil
}

func (manager *Manager) resolveUpdateMany(roots []*plannedPackage, packages map[string][]RepositoryPackage, excluded map[string]bool) ([]*plannedPackage, error) {
	resolver, err := manager.newDependencyResolverExcept(excluded)
	if err != nil {
		return nil, err
	}
	resolver.repositoryPackages = packages
	resolver.repositoryLoaded = true
	for _, root := range roots {
		if previous := resolver.entries[root.meta.Name]; previous != nil && previous != root {
			return nil, fmt.Errorf("package %q occurs more than once in the update plan", root.meta.Name)
		}
		resolver.entries[root.meta.Name] = root
	}
	for _, root := range roots {
		if err := resolver.visit(root, 0); err != nil {
			return nil, err
		}
	}
	if err := resolver.validateConflicts(); err != nil {
		return nil, err
	}
	return resolver.order, nil
}

func (resolver *dependencyResolver) visit(pkg *plannedPackage, depth int) error {
	switch pkg.state {
	case dependencyReady:
		return nil
	case dependencyVisiting:
		return resolver.cycleError(pkg.meta.Name)
	}

	if depth >= maxDependencyDepth {
		return fmt.Errorf("dependency nesting exceeds the supported limit at package %q", pkg.meta.Name)
	}

	pkg.state = dependencyVisiting
	resolver.stack = append(resolver.stack, pkg.meta.Name)

	for _, dependency := range pkg.meta.Dependencies {
		if resolver.installed[dependency] {
			continue
		}

		dep := resolver.entries[dependency]
		if dep == nil {
			var err error
			dep, err = resolver.loadRepositoryPackage(dependency)
			if err != nil {
				return err
			}
			if dep == nil {
				return fmt.Errorf("package %q requires missing dependency %q", pkg.meta.Name, dependency)
			}
			resolver.entries[dependency] = dep
		}

		if err := resolver.visit(dep, depth+1); err != nil {
			return err
		}
	}

	resolver.stack = resolver.stack[:len(resolver.stack)-1]
	pkg.state = dependencyReady
	resolver.order = append(resolver.order, pkg)
	return nil
}

func (resolver *dependencyResolver) cycleError(name string) error {
	start := 0
	for stackIndex, stacked := range resolver.stack {
		if stacked == name {
			start = stackIndex
			break
		}
	}

	cycle := append([]string{}, resolver.stack[start:]...)
	cycle = append(cycle, name)
	return fmt.Errorf("dependency cycle detected: %s", strings.Join(cycle, " -> "))
}

func (resolver *dependencyResolver) loadRepositoryPackage(name string) (*plannedPackage, error) {
	if resolver.repository == nil {
		return nil, fmt.Errorf("repository is not configured")
	}
	if !resolver.repositoryLoaded {
		packages, err := resolver.repository.LoadIndex()
		if err != nil {
			return nil, err
		}
		resolver.repositoryPackages = packages
		resolver.repositoryLoaded = true
	}

	versions := resolver.repositoryPackages[name]
	if len(versions) == 0 {
		return nil, nil
	}
	selected, err := selectRepositoryPackage(versions)
	if err != nil {
		return nil, fmt.Errorf("repository package %q: %w", name, err)
	}
	return resolver.downloadRepositoryPackage(selected)
}

func (resolver *dependencyResolver) downloadRepositoryPackage(selected RepositoryPackage) (*plannedPackage, error) {
	detail := fmt.Sprintf(" %s-%d", selected.Version, selected.Release)
	line := resolver.ui.beginPackageStatus(ansiBlue, "Downloading", selected.Name, detail)
	archivePath, err := resolver.repository.Download(selected)
	if err != nil {
		line.Close()
		return nil, fmt.Errorf("repository package %q: %w", selected.Name, err)
	}
	line.Finish(ansiGreen, "Downloaded", selected.Name, detail)
	meta, err := resolver.repository.inspectDownloaded(selected)
	if err != nil {
		return nil, fmt.Errorf("inspect archive %q: %w", archivePath, err)
	}
	if meta.Name != selected.Name || meta.Version != selected.Version || meta.Release != selected.Release {
		return nil, fmt.Errorf("archive %q does not match repository entry %q", selected.AssetName(), selected.FullName())
	}

	return &plannedPackage{
		meta:        meta,
		archivePath: archivePath,
		sha256:      strings.ToLower(selected.SHA256),
	}, nil
}

// validateFinalDependencyGraph checks the graph that will exist after the
// plan is installed, including dependencies through unchanged packages.
func (manager *Manager) validateFinalDependencyGraph(plan []*plannedPackage) error {
	records, err := manager.Store.ListInstalled()
	if err != nil {
		return err
	}
	dependencies := make(map[string][]string, len(records)+len(plan))
	for _, rec := range records {
		dependencies[rec.Name] = append([]string(nil), rec.Dependencies...)
	}
	for _, pkg := range plan {
		dependencies[pkg.meta.Name] = append([]string(nil), pkg.meta.Dependencies...)
	}
	dependents := make(map[string][]string, len(dependencies))
	pending := make(map[string]int, len(dependencies))
	for name, deps := range dependencies {
		pending[name] = len(deps)
		for _, dependency := range deps {
			if _, exists := dependencies[dependency]; !exists {
				return fmt.Errorf("package %q requires missing dependency %q in the final installation graph", name, dependency)
			}
			dependents[dependency] = append(dependents[dependency], name)
		}
	}
	queue := make([]string, 0, len(dependencies))
	for name, count := range pending {
		if count == 0 {
			queue = append(queue, name)
		}
	}
	sort.Strings(queue)
	processed := 0
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		processed++
		for _, dependent := range dependents[name] {
			pending[dependent]--
			if pending[dependent] == 0 {
				queue = append(queue, dependent)
				sort.Strings(queue)
			}
		}
	}
	if processed != len(dependencies) {
		return fmt.Errorf("dependency cycle detected in the final installation graph")
	}
	return nil
}

func (resolver *dependencyResolver) validateConflicts() error {
	installedNames := make([]string, 0, len(resolver.installedConflicts))
	for name := range resolver.installedConflicts {
		installedNames = append(installedNames, name)
	}
	sort.Strings(installedNames)

	for _, pkg := range resolver.order {
		for _, conflict := range pkg.meta.Conflicts {
			if resolver.installed[conflict] {
				return fmt.Errorf("package %q conflicts with installed package %q", pkg.meta.Name, conflict)
			}
			if resolver.entries[conflict] != nil {
				return fmt.Errorf("packages %q and %q conflict", pkg.meta.Name, conflict)
			}
		}
		// Also honor conflicts declared by the installed package, rather than
		// only conflicts declared by the package being installed.
		for _, installedName := range installedNames {
			if resolver.installedConflicts[installedName][pkg.meta.Name] {
				return fmt.Errorf("installed package %q conflicts with package %q", installedName, pkg.meta.Name)
			}
		}
	}
	return nil
}
