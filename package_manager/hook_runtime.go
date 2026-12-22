package main

import (
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type copiedHookRuntime struct {
	shellPath       string
	interpreterPath string
	libraryPath     string
}

// copyHostShellRuntime copies the shell and its complete dynamic-library
// closure into a private host temporary directory. Bubblewrap mounts that
// directory read-only at a fixed /tmp path, outside the target root's namespace.
func copyHostShellRuntime(shell hostShellRuntime, runtimeRoot, runtimeNamespace string) (copiedHookRuntime, error) {
	files, err := hostShellRuntimeFiles(shell)
	if err != nil {
		return copiedHookRuntime{}, err
	}
	for destination, source := range files {
		if err := copyRuntimeFile(source, rootedPath(runtimeRoot, destination)); err != nil {
			return copiedHookRuntime{}, fmt.Errorf("copy hook runtime %q: %w", destination, err)
		}
	}

	runtime := copiedHookRuntime{
		shellPath:   runtimeNamespace + shell.shellPath,
		libraryPath: strings.Join(libraryDirectories(runtimeNamespace), ":"),
	}
	if shell.interpreter != "" {
		runtime.interpreterPath = runtimeNamespace + shell.interpreter
	}
	return runtime, nil
}

// hostShellRuntimeFiles returns destination paths inside the temporary target
// runtime mapped to their host source files. Dependency names are retained as
// destinations so the dynamic loader can find them by soname.
func hostShellRuntimeFiles(shell hostShellRuntime) (map[string]string, error) {
	files := make(map[string]string)
	queue := make([]string, 0, 2)
	if err := addRuntimeFile(files, shell.shellPath, shell.shellPath); err != nil {
		return nil, err
	}
	queue = append(queue, shell.shellPath)
	if shell.interpreter != "" {
		if err := addRuntimeFile(files, shell.interpreter, shell.interpreterPath); err != nil {
			return nil, err
		}
		queue = append(queue, shell.interpreterPath)
	}

	visited := make(map[string]bool)
	for len(queue) > 0 {
		source := queue[0]
		queue = queue[1:]
		canonical, err := filepath.EvalSymlinks(source)
		if err != nil {
			return nil, fmt.Errorf("resolve hook runtime file %q: %w", source, err)
		}
		if visited[canonical] {
			continue
		}
		visited[canonical] = true

		dependencies, err := elfDependencies(canonical)
		if err != nil {
			return nil, fmt.Errorf("inspect hook runtime file %q: %w", canonical, err)
		}
		for _, name := range dependencies {
			dependency, err := findHostLibrary(name)
			if err != nil {
				return nil, fmt.Errorf("find hook runtime dependency %q: %w", name, err)
			}
			destination := dependency
			if filepath.IsAbs(name) {
				destination = name
			}
			if err := addRuntimeFile(files, destination, dependency); err != nil {
				return nil, err
			}
			queue = append(queue, dependency)
		}
	}
	return files, nil
}

func addRuntimeFile(files map[string]string, destination, source string) error {
	if !filepath.IsAbs(destination) || !filepath.IsAbs(source) {
		return fmt.Errorf("hook runtime paths must be absolute: destination %q, source %q", destination, source)
	}
	destination = filepath.Clean(destination)
	canonicalSource, err := filepath.EvalSymlinks(source)
	if err != nil {
		return fmt.Errorf("resolve hook runtime source %q: %w", source, err)
	}
	if previous, ok := files[destination]; ok && previous != canonicalSource {
		return fmt.Errorf("conflicting hook runtime sources for %q", destination)
	}
	files[destination] = canonicalSource
	return nil
}

func elfDependencies(path string) ([]string, error) {
	file, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	dependencies, err := file.DynString(elf.DT_NEEDED)
	if errors.Is(err, elf.ErrNoSymbols) {
		return nil, nil
	}
	return dependencies, err
}

func findHostLibrary(name string) (string, error) {
	if filepath.IsAbs(name) {
		if info, err := os.Stat(name); err == nil && info.Mode().IsRegular() {
			return name, nil
		}
	}
	for _, directory := range libraryDirectories("") {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("shared library not found")
}

func copyRuntimeFile(source, destination string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return err
	}

	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(destination, info.Mode().Perm())
}
