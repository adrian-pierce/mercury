package main

import (
	"fmt"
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
	entries    map[string]*plannedPackage
	order      []*plannedPackage
	stack      []string

	repositoryLoaded   bool
	repositoryPackages map[string][]RepositoryPackage
}

func (manager *Manager) newDependencyResolver(exclude string) (*dependencyResolver, error) {
	installed, err := manager.Store.ListInstalled()
	if err != nil {
		return nil, err
	}

	resolver := &dependencyResolver{
		repository: manager.Repository,
		ui:         manager.ui,
		installed:  make(map[string]bool, len(installed)),
		entries:    make(map[string]*plannedPackage),
	}
	for _, rec := range installed {
		if rec.Name != exclude {
			resolver.installed[rec.Name] = true
		}
	}
	return resolver, nil
}

func (manager *Manager) resolveDependencies(request string) ([]*plannedPackage, error) {
	if strings.HasSuffix(strings.ToLower(request), ".mcx") || strings.ContainsAny(request, `/\\`) {
		return nil, fmt.Errorf("local package files are not supported; install a repository package by name")
	}

	resolver, err := manager.newDependencyResolver("")
	if err != nil {
		return nil, err
	}
	if resolver.installed[request] {
		return nil, fmt.Errorf("'%s' is already installed", request)
	}

	root, err := resolver.loadRepositoryPackage(request)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, fmt.Errorf("Package %q not found in repository", request)
	}
	if resolver.installed[root.meta.Name] {
		return nil, fmt.Errorf("'%s' is already installed", root.meta.Name)
	}
	resolver.entries[root.meta.Name] = root
	if err := resolver.visit(root, 0); err != nil {
		return nil, err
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

func (resolver *dependencyResolver) visit(pkg *plannedPackage, depth int) error {
	switch pkg.state {
	case dependencyReady:
		return nil
	case dependencyVisiting:
		return resolver.cycleError(pkg.meta.Name)
	}

	if depth >= maxDependencyDepth {
		return fmt.Errorf("Dependency nesting exceeds the supported limit at '%s'", pkg.meta.Name)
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
				return fmt.Errorf("'%s' — missing dependency %q", pkg.meta.Name, dependency)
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
	return fmt.Errorf("Dependency cycle detected: %s", strings.Join(cycle, " -> "))
}

func (resolver *dependencyResolver) loadRepositoryPackage(name string) (*plannedPackage, error) {
	if resolver.repository == nil {
		return nil, fmt.Errorf("Repository is not configured")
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
		return nil, fmt.Errorf("Repository package %q — %w", name, err)
	}
	return resolver.downloadRepositoryPackage(selected)
}

func (resolver *dependencyResolver) downloadRepositoryPackage(selected RepositoryPackage) (*plannedPackage, error) {
	line := resolver.ui.beginPackageStatus(ansiBlue, "Downloading", selected.Name, "")
	archivePath, err := resolver.repository.Download(selected)
	if err != nil {
		line.Close()
		return nil, fmt.Errorf("Repository package %q — %w", selected.Name, err)
	}
	line.Finish(ansiGreen, "Downloaded", selected.Name, "")
	meta, err := InspectMCX(archivePath)
	if err != nil {
		return nil, err
	}
	if meta.Name != selected.Name || meta.Version != selected.Version || meta.Release != selected.Release {
		return nil, fmt.Errorf("Archive %q does not match repository entry %q", selected.AssetName(), selected.FullName())
	}

	return &plannedPackage{
		meta:        meta,
		archivePath: archivePath,
		sha256:      strings.ToLower(selected.SHA256),
	}, nil
}

func (resolver *dependencyResolver) validateConflicts() error {
	for _, pkg := range resolver.order {
		for _, conflict := range pkg.meta.Conflicts {
			if resolver.installed[conflict] {
				return fmt.Errorf("'%s' — conflict with installed package %q", pkg.meta.Name, conflict)
			}
			if resolver.entries[conflict] != nil {
				return fmt.Errorf("Packages '%s' and '%s' conflict", pkg.meta.Name, conflict)
			}
		}
	}
	return nil
}
