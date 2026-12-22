package main

import (
	"fmt"
	"io"
	"os"
)

func usage() {
	fmt.Fprintf(os.Stderr, `mcx — A simple, reflink-based package manager

Usage:
  mcx [--root=<directory>] <command> [arguments]

Environment:
  MCX_ROOT                 install root (default "/")
  MCX_STORE                store root   (default "/mcx")
  MCX_DOWNLOAD_CONNECTIONS parallel connections (default 6, max 16)

Options:
  --root=<directory>  Use a Btrfs directory as / for payloads, store, cache, and hooks

Commands:
  install <name>          Install a repository package and its dependencies
  remove  [--force] <name> Remove a package if no installed packages depend on it
  purge                   Purge uninstalled extractions and cached archives
  update                  Update all installed packages from the repository
  search  <query>         Search repository package names (case-insensitive)
  info    <name>          Print metadata for an installed package
  list                    List installed packages and versions
  files   <name>          List files owned by a package
  verify  <name>          Verify and repair installed files from the store

Notes:
  Installation uses repository package names only; local .mcx files are unsupported.
  Removal is refused while any installed package depends on the target.
  remove --force skips metadata lookup and hooks, but not dependency checks.
  Update purges each superseded extraction and cached archive after replacement.
  Verify restores missing or changed owned files when the store payload exists.
`)
}

func main() {
	manager, arguments, err := managerFromArguments(os.Args[1:])
	if err != nil {
		fatal(err)
	}
	manager.ui = newUserInterface(os.Stdout, os.Stderr)
	if len(arguments) < 1 {
		usage()
		os.Exit(1)
	}
	cmd, args := arguments[0], arguments[1:]

	if manager.ConfineToRoot {
		if err := manager.ValidateRootFilesystem(); err != nil {
			fatal(err)
		}
	}

	switch cmd {
	case "install":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: mcx install <name>")
			os.Exit(1)
		}
		if err := manager.Install(args[0]); err != nil {
			fatal(err)
		}

	case "remove":
		force := len(args) > 0 && args[0] == "--force"
		if force {
			args = args[1:]
		}
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: mcx remove [--force] <name>")
			os.Exit(1)
		}
		if err := manager.Remove(args[0], force); err != nil {
			fatal(err)
		}

	case "purge":
		if len(args) != 0 {
			fmt.Fprintln(os.Stderr, "Usage: mcx purge")
			os.Exit(1)
		}
		if err := manager.Purge(); err != nil {
			fatal(err)
		}

	case "update":
		if len(args) != 0 {
			fmt.Fprintln(os.Stderr, "Usage: mcx update")
			os.Exit(1)
		}
		if err := manager.Update(); err != nil {
			fatal(err)
		}

	case "search":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: mcx search <query>")
			os.Exit(1)
		}
		packages, err := manager.Search(args[0])
		if err != nil {
			fatal(err)
		}
		writeRepositoryPackages(os.Stdout, packages)

	case "list":
		if len(args) != 0 {
			fmt.Fprintln(os.Stderr, "Usage: mcx list")
			os.Exit(1)
		}
		recs, err := manager.Store.ListInstalled()
		if err != nil {
			fatal(err)
		}
		writeInstalledPackages(os.Stdout, recs)

	case "info":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: mcx info <name>")
			os.Exit(1)
		}
		meta, err := manager.InstalledInfo(args[0])
		if err != nil {
			fatal(err)
		}
		writePackageInfo(os.Stdout, meta)

	case "files":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: mcx files <name>")
			os.Exit(1)
		}
		rec, err := manager.Store.LoadInstalled(args[0])
		if err != nil {
			fatal(err)
		}
		for _, filePath := range rec.Files {
			fmt.Println(filePath)
		}

	case "verify":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "Usage: mcx verify <name>")
			os.Exit(1)
		}
		line := manager.ui.beginPackageStatus(ansiBlue, "Verifying", args[0], "")
		if err := manager.Verify(args[0]); err != nil {
			line.Close()
			fatal(err)
		}
		line.Finish(ansiGreen, "Verified", args[0], "")

	default:
		usage()
		os.Exit(1)
	}
}

func fatal(err error) {
	writeFatalError(os.Stderr, err)
	os.Exit(1)
}

func writeFatalError(writer io.Writer, err error) {
	prefix := colorize(writerSupportsColor(writer), ansiBold+ansiRed, "[mcx ERROR]:")
	fmt.Fprintln(writer, prefix, err)
}
