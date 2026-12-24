package main

import (
	"debug/elf"
	"errors"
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
	return runHookWithHandle(script, label, meta, root, nil)
}

func (manager *Manager) runHook(script, label string, meta *Metadata) error {
	return runHookWithHandle(script, label, meta, manager.Root, manager.rootFS)
}

func runHookWithHandle(script, label string, meta *Metadata, root string, rootHandle *os.Root) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}

	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve hook root %q: %w", root, err)
	}
	if rootHandle == nil {
		if err := os.MkdirAll(absoluteRoot, 0755); err != nil {
			return fmt.Errorf("create hook root %q: %w", absoluteRoot, err)
		}
	}

	if filepath.Clean(absoluteRoot) == string(os.PathSeparator) {
		cmd := exec.Command("sh", "-e", "-c", "cd /\n"+script)
		cmd.Dir = "/"
		cmd.Env = hookEnvironment("/", label, meta)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s script failed: %w", label, err)
		}
		return nil
	}

	if err := runAlternateRootHook(script, label, meta, absoluteRoot, rootHandle); err != nil {
		return fmt.Errorf("%s script failed: %w", label, err)
	}
	return nil
}

const defaultHookPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func hookEnvironment(root, label string, meta *Metadata) []string {
	hookPath := os.Getenv("PATH")
	if hookPath == "" {
		hookPath = defaultHookPath
	}
	environment := []string{
		"PATH=" + hookPath,
		"LC_ALL=C",
		"MCX_ROOT=" + root,
		"MCX_NAME=" + meta.Name,
		"MCX_VERSION=" + meta.Version,
		"MCX_RELEASE=" + fmt.Sprintf("%d", meta.Release),
		"MCX_FULL_NAME=" + meta.FullName(),
		"MCX_HOOK=" + label,
	}
	if home := os.Getenv("HOME"); home != "" {
		environment = append(environment, "HOME="+home)
	}
	return environment
}

func runAlternateRootHook(script, label string, meta *Metadata, root string, rootHandle *os.Root) error {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return fmt.Errorf("alternate-root hooks require bubblewrap; install bubblewrap and ensure bwrap is on PATH (the insecure chroot fallback is disabled): %w", err)
	}
	return runBubblewrapHook(bwrap, script, label, meta, root, rootHandle)
}

func runBubblewrapHook(bwrap, script, label string, meta *Metadata, root string, rootHandle *os.Root) (resultErr error) {
	if rootHandle == nil {
		opened, err := os.OpenRoot(root)
		if err != nil {
			return fmt.Errorf("open alternate hook root: %w", err)
		}
		rootHandle = opened
		defer func() {
			if err := opened.Close(); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("close alternate hook root: %w", err))
			}
		}()
	}

	shell, err := inspectHostShell()
	if err != nil {
		return err
	}

	runtimeDir, err := os.MkdirTemp("", ".mcx-hook-")
	if err != nil {
		return fmt.Errorf("create temporary hook runtime: %w", err)
	}
	defer func() {
		if err := removePrivateTree(runtimeDir); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("clean temporary hook runtime: %w", err))
		}
	}()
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
		targetRoot := rootHandle
		linkPath, err := hookRelativePath(shell.interpreter)
		if err != nil {
			return fmt.Errorf("inspect target ELF interpreter: %w", err)
		}
		if _, err := targetRoot.Lstat(linkPath); os.IsNotExist(err) {
			if targetLoader := findTargetLoader(targetRoot, path.Base(shell.interpreter)); targetLoader != "" {
				cleanup, err := temporarySymlink(targetRoot, shell.interpreter, targetLoader)
				if err != nil {
					return fmt.Errorf("prepare target ELF interpreter: %w", err)
				}
				defer func() {
					if err := cleanup(); err != nil {
						resultErr = errors.Join(resultErr, fmt.Errorf("clean target ELF interpreter: %w", err))
					}
				}()
			}
		} else if err != nil {
			return fmt.Errorf("inspect target ELF interpreter: %w", err)
		}
	}

	// Inherit the retained root directory as descriptor 3 and bind that
	// descriptor, not a second resolution of the mutable root pathname.
	rootDescriptor, err := rootHandle.Open(".")
	if err != nil {
		return fmt.Errorf("open retained alternate hook root: %w", err)
	}
	defer func() {
		if err := rootDescriptor.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close retained alternate hook root: %w", err))
		}
	}()

	args := []string{
		"--clearenv",
		"--unshare-pid",
		"--unshare-net",
		"--unshare-ipc",
		"--unshare-uts",
		"--die-with-parent",
		"--bind", "/proc/self/fd/3", "/",
		"--dir", "/tmp",
		"--dir", runtimeNamespace,
		"--ro-bind", runtimeRoot, runtimeNamespace,
		"--chdir", "/",
	}
	for _, variable := range [][2]string{
		{"PATH", defaultHookPath},
		{"HOME", "/"},
		{"LC_ALL", "C"},
		{"MCX_ROOT", "/"},
		{"MCX_NAME", meta.Name},
		{"MCX_VERSION", meta.Version},
		{"MCX_RELEASE", fmt.Sprintf("%d", meta.Release)},
		{"MCX_FULL_NAME", meta.FullName()},
		{"MCX_HOOK", label},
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
	command = append(command, "-e", "-c", "cd /\n"+script)
	args = append(args, "--")
	args = append(args, command...)

	cmd := exec.Command(bwrap, args...)
	cmd.ExtraFiles = []*os.File{rootDescriptor}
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

func findTargetLoader(root *os.Root, name string) string {
	for _, directory := range libraryDirectories("") {
		candidate := path.Join(directory, name)
		relative, err := hookRelativePath(candidate)
		if err != nil {
			continue
		}
		info, err := root.Stat(relative)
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

func hookRelativePath(name string) (string, error) {
	if !path.IsAbs(name) {
		return "", fmt.Errorf("hook path %q is not absolute", name)
	}
	clean := path.Clean(name)
	if clean == "/" {
		return ".", nil
	}
	return strings.TrimPrefix(clean, "/"), nil
}

// temporarySymlink creates a relative link beneath root and removes only the
// link and directories created for it. os.Root confines every write and
// cleanup to the alternate root, including when parent components are links.
func temporarySymlink(root *os.Root, linkName, targetName string) (func() error, error) {
	linkPath, err := hookRelativePath(linkName)
	if err != nil {
		return nil, err
	}
	if linkPath == "." {
		return nil, fmt.Errorf("hook symlink cannot replace the alternate root")
	}
	targetPath, err := hookRelativePath(targetName)
	if err != nil {
		return nil, err
	}
	relativeTarget, err := filepath.Rel(filepath.FromSlash(path.Dir(linkPath)), filepath.FromSlash(targetPath))
	if err != nil {
		return nil, err
	}
	relativeTarget = filepath.ToSlash(relativeTarget)

	parent := path.Dir(linkPath)
	var createdDirectories []string
	cleanupDirectories := func() error {
		var errs []error
		for _, directory := range createdDirectories {
			if err := root.Remove(directory); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("remove temporary directory %q: %w", directory, err))
			}
		}
		return errors.Join(errs...)
	}

	for directory := parent; directory != "."; directory = path.Dir(directory) {
		info, err := root.Stat(directory)
		if err == nil {
			if !info.IsDir() {
				return nil, fmt.Errorf("hook symlink parent %q is not a directory", directory)
			}
			break
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		createdDirectories = append(createdDirectories, directory)
	}
	if err := root.MkdirAll(parent, 0755); err != nil {
		return nil, errors.Join(err, cleanupDirectories())
	}
	if err := root.Symlink(relativeTarget, linkPath); err != nil {
		return nil, errors.Join(err, cleanupDirectories())
	}

	return func() error {
		var errs []error
		currentTarget, err := root.Readlink(linkPath)
		if err == nil && currentTarget == relativeTarget {
			if err := root.Remove(linkPath); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Errorf("remove temporary symlink %q: %w", linkPath, err))
			}
		} else if err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("inspect temporary symlink %q: %w", linkPath, err))
		}
		if err := cleanupDirectories(); err != nil {
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}, nil
}
