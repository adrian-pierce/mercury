package main

import (
	"debug/elf"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

func runHook(script, label string, meta *Metadata, root string) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}

	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve hook root %q: %w", root, err)
	}
	if err := os.MkdirAll(absoluteRoot, 0755); err != nil {
		return fmt.Errorf("create hook root %q: %w", absoluteRoot, err)
	}

	if filepath.Clean(absoluteRoot) == string(os.PathSeparator) {
		cmd := exec.Command("sh", "-e", "-c", script)
		cmd.Env = hookEnvironment("/", label, meta)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("ERROR: '%s' script failed — %w", label, err)
		}
		return nil
	}

	if err := runAlternateRootHook(script, label, meta, absoluteRoot); err != nil {
		return fmt.Errorf("ERROR: '%s' script failed — %w", label, err)
	}
	return nil
}

func hookEnvironment(root, label string, meta *Metadata) []string {
	return append(os.Environ(),
		"MCX_ROOT="+root,
		"MCX_NAME="+meta.Name,
		"MCX_VERSION="+meta.Version,
		"MCX_RELEASE="+fmt.Sprintf("%d", meta.Release),
		"MCX_FULL_NAME="+meta.FullName(),
		"MCX_HOOK="+label,
		"PWD="+root,
	)
}

func runAlternateRootHook(script, label string, meta *Metadata, root string) error {
	if bwrap, err := exec.LookPath("bwrap"); err == nil {
		return runBubblewrapHook(bwrap, script, label, meta, root)
	}
	return runChrootHook(script, label, meta, root)
}

// runChrootHook is a fallback for systems without bubblewrap. The target must
// provide its own shell and runtime in that case.
func runChrootHook(script, label string, meta *Metadata, root string) error {
	shell := rootedPath(root, "/bin/sh")
	info, err := os.Stat(shell)
	if err != nil || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("alternate-root hooks need bubblewrap, or an executable /bin/sh in the target root")
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("alternate-root hooks without bubblewrap require root privileges for chroot")
	}
	chroot, err := exec.LookPath("chroot")
	if err != nil {
		return fmt.Errorf("find chroot: %w", err)
	}

	cmd := exec.Command(chroot, root, "/bin/sh", "-e", "-c", "cd /\n"+script)
	cmd.Env = hookEnvironment("/", label, meta)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runBubblewrapHook(bwrap, script, label string, meta *Metadata, root string) error {
	shell, err := inspectHostShell()
	if err != nil {
		return err
	}

	runtimeDir, err := os.MkdirTemp("", ".mcx-hook-")
	if err != nil {
		return fmt.Errorf("create temporary hook runtime: %w", err)
	}
	defer func() { _ = removePrivateTree(runtimeDir) }()
	runtimeRoot := filepath.Join(runtimeDir, "runtime")
	if err := os.Mkdir(runtimeRoot, 0755); err != nil {
		return fmt.Errorf("create target hook runtime: %w", err)
	}
	const runtimeNamespace = "/tmp/.mcx-hook-runtime"
	runtime, err := copyHostShellRuntime(shell, runtimeRoot, runtimeNamespace)
	if err != nil {
		return fmt.Errorf("prepare target hook runtime: %w", err)
	}

	if shell.interpreter != "" {
		linkPath := rootedPath(root, shell.interpreter)
		if _, err := os.Lstat(linkPath); os.IsNotExist(err) {
			if targetLoader := findTargetLoader(root, path.Base(shell.interpreter)); targetLoader != "" {
				cleanup, err := temporarySymlink(root, shell.interpreter, targetLoader)
				if err != nil {
					return fmt.Errorf("prepare target ELF interpreter: %w", err)
				}
				defer cleanup()
			}
		} else if err != nil {
			return fmt.Errorf("inspect target ELF interpreter: %w", err)
		}
	}

	args := []string{
		"--bind", root, "/",
		"--dir", "/tmp",
		"--dir", runtimeNamespace,
		"--ro-bind", runtimeRoot, runtimeNamespace,
		"--chdir", "/",
	}
	for _, variable := range [][2]string{
		{"MCX_ROOT", "/"},
		{"MCX_NAME", meta.Name},
		{"MCX_VERSION", meta.Version},
		{"MCX_RELEASE", fmt.Sprintf("%d", meta.Release)},
		{"MCX_FULL_NAME", meta.FullName()},
		{"MCX_HOOK", label},
		{"PWD", "/"},
		{"PATH", "/sbin:/usr/sbin:/bin:/usr/bin"},
		{"LD_LIBRARY_PATH", strings.Join(libraryDirectories(""), ":")},
	} {
		args = append(args, "--setenv", variable[0], variable[1])
	}

	command := make([]string, 0, 6)
	if runtime.interpreterPath != "" {
		command = append(command,
			runtime.interpreterPath,
			"--library-path", runtime.libraryPath,
			runtime.shellPath,
		)
	} else {
		command = append(command, runtime.shellPath)
	}
	command = append(command, "-e", "-c", script)
	args = append(args, "--")
	args = append(args, command...)

	cmd := exec.Command(bwrap, args...)
	cmd.Env = hookEnvironment("/", label, meta)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

type hostShellRuntime struct {
	shellPath       string
	interpreter     string
	interpreterPath string
}

func inspectHostShell() (hostShellRuntime, error) {
	shellPath, err := exec.LookPath("sh")
	if err != nil {
		return hostShellRuntime{}, fmt.Errorf("find host shell: %w", err)
	}
	shellPath, err = filepath.EvalSymlinks(shellPath)
	if err != nil {
		return hostShellRuntime{}, fmt.Errorf("resolve host shell: %w", err)
	}

	file, err := elf.Open(shellPath)
	if err != nil {
		return hostShellRuntime{}, fmt.Errorf("inspect host shell %q: %w", shellPath, err)
	}
	defer file.Close()

	for _, program := range file.Progs {
		if program.Type != elf.PT_INTERP {
			continue
		}
		data, err := io.ReadAll(program.Open())
		if err != nil {
			return hostShellRuntime{}, fmt.Errorf("read host shell interpreter: %w", err)
		}
		interpreter := strings.TrimRight(string(data), "\x00")
		if interpreter == "" {
			break
		}
		interpreterPath := interpreter
		if !filepath.IsAbs(interpreterPath) {
			interpreterPath = filepath.Join(filepath.Dir(shellPath), interpreterPath)
		}
		interpreterPath, err = filepath.EvalSymlinks(interpreterPath)
		if err != nil {
			return hostShellRuntime{}, fmt.Errorf("resolve host shell interpreter %q: %w", interpreter, err)
		}
		return hostShellRuntime{
			shellPath:       shellPath,
			interpreter:     interpreter,
			interpreterPath: interpreterPath,
		}, nil
	}

	return hostShellRuntime{shellPath: shellPath}, nil
}

func findTargetLoader(root, name string) string {
	for _, directory := range libraryDirectories("") {
		candidate := path.Join(directory, name)
		info, err := os.Stat(rootedPath(root, candidate))
		if err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

func libraryDirectories(runtimeNamespace string) []string {
	directories := []string{
		"/usr/local/lib",
		"/usr/lib",
		"/lib",
		"/usr/lib64",
		"/lib64",
	}
	if triplet := linuxLibraryTriplet(runtime.GOARCH); triplet != "" {
		directories = append(directories,
			"/usr/lib/"+triplet,
			"/lib/"+triplet,
		)
	}
	for directoryIndex, directory := range directories {
		directories[directoryIndex] = runtimeNamespace + directory
	}
	return directories
}

func linuxLibraryTriplet(architecture string) string {
	switch architecture {
	case "amd64":
		return "x86_64-linux-gnu"
	case "386":
		return "i386-linux-gnu"
	case "arm64":
		return "aarch64-linux-gnu"
	case "arm":
		return "arm-linux-gnueabihf"
	case "ppc64le":
		return "powerpc64le-linux-gnu"
	case "s390x":
		return "s390x-linux-gnu"
	case "riscv64":
		return "riscv64-linux-gnu"
	default:
		return ""
	}
}

// temporarySymlink creates a relative link and removes only the link and
// directories created for it. Existing target paths are never replaced.
func temporarySymlink(root, linkName, targetName string) (func(), error) {
	linkPath := rootedPath(root, linkName)
	targetPath := rootedPath(root, targetName)
	relativeTarget, err := filepath.Rel(filepath.Dir(linkPath), targetPath)
	if err != nil {
		return nil, err
	}
	relativeTarget = filepath.ToSlash(relativeTarget)

	var createdDirectories []string
	for directory := filepath.Dir(linkPath); directory != root && pathWithinRoot(root, directory); directory = filepath.Dir(directory) {
		if _, err := os.Lstat(directory); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		createdDirectories = append(createdDirectories, directory)
	}
	cleanupDirectories := func() {
		for _, directory := range createdDirectories {
			_ = os.Remove(directory)
		}
	}
	if err := os.MkdirAll(filepath.Dir(linkPath), 0755); err != nil {
		cleanupDirectories()
		return nil, err
	}
	if err := os.Symlink(relativeTarget, linkPath); err != nil {
		cleanupDirectories()
		return nil, err
	}

	return func() {
		if currentTarget, err := os.Readlink(linkPath); err == nil && currentTarget == relativeTarget {
			_ = os.Remove(linkPath)
		}
		cleanupDirectories()
	}, nil
}
