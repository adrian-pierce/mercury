package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(arguments []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	flags := flag.NewFlagSet("mcx-build", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}
	keepPkgDir := flags.Bool("keep-pkgdir", false, "Keep the temporary PKGDIR after build (only for debugging)")
	force := flags.Bool("force", false, "Replace an existing output archive")
	if err := flags.Parse(arguments); err != nil {
		if err == flag.ErrHelp {
			if usageErr := usage(stdout); usageErr != nil {
				return 1
			}
			return 0
		}
		writeBuildError(stderr, err.Error())
		if usageErr := usage(stderr); usageErr != nil {
			return 1
		}
		return 2
	}

	args := flags.Args()
	if len(args) != 1 {
		writeBuildError(stderr, "expected exactly one build script")
		if err := usage(stderr); err != nil {
			return 1
		}
		return 1
	}

	if err := RunBuildContext(ctx, args[0], BuildOptions{
		KeepPkgDir: *keepPkgDir,
		Force:      *force,
		Stdin:      stdin,
		Stdout:     stdout,
		Stderr:     stderr,
	}); err != nil {
		writeBuildError(stderr, err.Error())
		return 1
	}
	return 0
}

func writeBuildError(writer io.Writer, message string) error {
	_, err := fmt.Fprintf(writer, "mcx-build: error: %s\n", message)
	return err
}

func usage(writer io.Writer) error {
	_, err := fmt.Fprint(writer, `mcx-build — A simple, minimal build system

Usage:
  mcx-build [options] <script.sh>

Options:
  --keep-pkgdir  Keep the temporary PKGDIR after the build (debugging only)
  --force        Replace an existing output archive
  -h, --help     Show this help

Environment:
  SRCDIR  Source cache directory (persistent across builds)
  PKGDIR  Fresh output directory

Notes:
  Options must be placed before <script.sh>.
`)
	return err
}
