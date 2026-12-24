package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func killCommandProcessGroup(command *exec.Cmd) error {
	if command == nil || command.Process == nil {
		return nil
	}
	err := unix.Kill(-command.Process.Pid, unix.SIGKILL)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}

type BuildOptions struct {
	KeepPkgDir bool
	Force      bool
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

func RunBuild(scriptPath string, keepPkgDir bool) error {
	return RunBuildContext(context.Background(), scriptPath, BuildOptions{
		KeepPkgDir: keepPkgDir,
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	})
}

func RunBuildContext(ctx context.Context, scriptPath string, options BuildOptions) (returnErr error) {
	if options.Stdin == nil {
		options.Stdin = os.Stdin
	}
	if options.Stdout == nil {
		options.Stdout = os.Stdout
	}
	if options.Stderr == nil {
		options.Stderr = os.Stderr
	}

	absoluteScript, err := filepath.Abs(scriptPath)
	if err != nil {
		return fmt.Errorf("resolving script path %q: %w", scriptPath, err)
	}
	script, _, err := openRegularFile(absoluteScript)
	if err != nil {
		return fmt.Errorf("accessing build script %q: %w", absoluteScript, err)
	}
	scriptClosed := false
	defer func() {
		if !scriptClosed {
			if err := script.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("closing build script: %w", err))
			}
		}
	}()

	sourceDir := os.Getenv("SRCDIR")
	if sourceDir == "" {
		sourceDir = filepath.Join(filepath.Dir(absoluteScript), "srcdir")
	}
	absoluteSource, err := filepath.Abs(sourceDir)
	if err != nil {
		return fmt.Errorf("resolving SRCDIR %q: %w", sourceDir, err)
	}
	if err := os.MkdirAll(absoluteSource, 0755); err != nil {
		return fmt.Errorf("creating SRCDIR %q: %w", absoluteSource, err)
	}

	pkgdir, err := os.MkdirTemp("", "mcx-build-pkg-*")
	if err != nil {
		return fmt.Errorf("creating PKGDIR: %w", err)
	}
	absolutePkgdir, err := filepath.Abs(pkgdir)
	if err != nil {
		cleanupErr := os.RemoveAll(pkgdir)
		return errors.Join(fmt.Errorf("resolving PKGDIR %q: %w", pkgdir, err), cleanupErr)
	}
	if !options.KeepPkgDir {
		defer func() {
			if err := os.RemoveAll(absolutePkgdir); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("cleaning up PKGDIR %q: %w", absolutePkgdir, err))
			}
		}()
	}

	// Pass the already validated descriptor to bash instead of reopening the
	// script by name. ExtraFiles maps it to descriptor 3 in the child.
	command := exec.CommandContext(ctx, "bash", "/dev/fd/3")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return killCommandProcessGroup(command)
	}
	// If a descendant inherited an output pipe, do not let it hold Run open
	// indefinitely after cancellation or after the shell itself exits.
	command.WaitDelay = 5 * time.Second
	command.Dir = filepath.Dir(absoluteScript)
	command.ExtraFiles = []*os.File{script}
	command.Env = append(os.Environ(),
		"SRCDIR="+absoluteSource,
		"PKGDIR="+absolutePkgdir,
	)
	command.Stdout = options.Stdout
	command.Stderr = options.Stderr
	command.Stdin = options.Stdin
	runErr := command.Run()
	// A shell can exit while leaving background jobs in its process group.
	// Kill the group before inspecting or cleaning PKGDIR in all cases.
	groupErr := killCommandProcessGroup(command)
	closeErr := script.Close()
	scriptClosed = true
	if runErr != nil || groupErr != nil || closeErr != nil {
		return fmt.Errorf("build script %q failed: %w", scriptPath, errors.Join(runErr, groupErr, closeErr))
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	root, err := os.OpenRoot(absolutePkgdir)
	if err != nil {
		return fmt.Errorf("opening PKGDIR %q: %w", absolutePkgdir, err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("closing PKGDIR: %w", err))
		}
	}()
	metadataBytes, err := readArchiveMetadata(root)
	if err != nil {
		return fmt.Errorf("build script did not create a usable metadata.toml: %w", err)
	}
	metadata, err := ParseMetadata(metadataBytes.data)
	if err != nil {
		return err
	}

	outPath := metadata.FullName() + ".mcx"
	hash, err := buildArchive(ctx, root, outPath, metadataBytes, options.Force, options.Stderr)
	if err != nil {
		return fmt.Errorf("building archive %q: %w", outPath, err)
	}
	if options.KeepPkgDir {
		if _, err := fmt.Fprintf(options.Stdout, "≡ Build finished\n  Package  %s\n  SHA-256  %s\n  PKGDIR   %s\n", outPath, hash, absolutePkgdir); err != nil {
			return fmt.Errorf("writing build result: %w", err)
		}
	} else {
		if _, err := fmt.Fprintf(options.Stdout, "≡ Build finished\n  Package  %s\n  SHA-256  %s\n", outPath, hash); err != nil {
			return fmt.Errorf("writing build result: %w", err)
		}
	}
	return nil
}
