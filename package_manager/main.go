package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

func usage(writer io.Writer) error {
	_, err := fmt.Fprintf(writer, `mcx — A simple, reflink-based package manager

Usage:
  mcx [--root=<directory>] <command> [arguments]

Options:
  --root=<directory>  Use a Btrfs directory as / for payloads, store, cache, and hooks
  -h, --help          Show this help

Environment:
  MCX_ROOT                  Install root (default "/")
  MCX_STORE                 Store root (default "/mcx")
  MCX_DOWNLOAD_CONNECTIONS  Parallel connections (default 6, max 16)

Commands:
  install <name>...          Install repository packages and their dependencies
  remove [--force] <name>... Remove packages if no remaining packages depend on them
  purge                      Purge uninstalled extractions and cached archives
  update                     Update all installed packages from the repository
  search <query>             Search repository package names (case-insensitive)
  info <name>...             Print metadata for installed packages
  list                       List installed packages and versions
  files <name>...            List files owned by packages
  verify <name>...           Verify and repair installed files from the store
  help                       Show this help

Notes:
  Installation uses repository package names only; local .mcx files are unsupported.
  Removal is refused while any package outside the removal set depends on a target.
  remove --force skips metadata lookup and hooks, but not dependency checks.
  Update purges each superseded extraction and cached archive after replacement.
  Verify restores missing or changed owned files when the store payload exists.
`)
	return err
}

type commandUsageError struct {
	message  string
	synopsis string
}

func (err *commandUsageError) Error() string {
	return err.message
}

func newUsageError(message, synopsis string) error {
	return &commandUsageError{message: message, synopsis: synopsis}
}

type commandInvocation struct {
	name  string
	args  []string
	force bool
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		_ = writeFatalError(os.Stderr, err)
		var usageErr *commandUsageError
		if errors.As(err, &usageErr) {
			_, _ = fmt.Fprintf(os.Stderr, "usage: %s\n", usageErr.synopsis)
		}
		os.Exit(1)
	}
}

func run(arguments []string) (resultErr error) {
	manager, remaining, err := managerFromArguments(arguments)
	if err != nil {
		return err
	}
	manager.ui = newUserInterface(os.Stdout, os.Stderr)
	defer func() {
		resultErr = errorsJoin(resultErr, manager.ui.Err())
	}()

	invocation, err := parseCommandInvocation(remaining)
	if err != nil {
		return err
	}

	// Help and repository search are not local operations and deliberately do
	// not validate or lock the local root.
	if invocation.name == "help" || invocation.name == "--help" || invocation.name == "-h" {
		return usage(os.Stdout)
	}
	if invocation.name == "search" {
		packages, err := manager.Search(invocation.args[0])
		if err != nil {
			return err
		}
		return writeRepositoryPackages(os.Stdout, packages)
	}

	if manager.ConfineToRoot {
		if err := manager.ValidateRootFilesystem(); err != nil {
			return err
		}
	}
	if err := manager.Lock(); err != nil {
		return err
	}
	defer func() {
		resultErr = errorsJoin(resultErr, manager.Unlock())
	}()

	// Read every installed record only after the validated root and store are
	// locked. Batch reads finish before Verify or Remove can change anything.
	var records []*InstalledRecord
	var metadata []*Metadata
	var batchRecords []*InstalledRecord
	switch invocation.name {
	case "list":
		records, err = manager.Store.ListInstalled()
	case "info":
		metadata = make([]*Metadata, len(invocation.args))
		for index, name := range invocation.args {
			metadata[index], err = manager.InstalledInfo(name)
			if err != nil {
				break
			}
		}
	case "remove", "files", "verify":
		batchRecords, err = loadInstalledRecords(manager, invocation.args)
	}
	if err != nil {
		return err
	}

	switch invocation.name {
	case "install":
		return manager.Install(invocation.args...)
	case "remove":
		return manager.RemoveMany(invocation.args, invocation.force)
	case "purge":
		return manager.Purge()
	case "update":
		return manager.Update()
	case "list":
		return writeInstalledPackages(os.Stdout, records)
	case "info":
		for index, meta := range metadata {
			if index > 0 {
				if _, err := fmt.Fprintln(os.Stdout); err != nil {
					return err
				}
			}
			if err := writePackageInfo(os.Stdout, meta); err != nil {
				return err
			}
		}
		return nil
	case "files":
		for recordIndex, rec := range batchRecords {
			for _, filePath := range rec.Files {
				var err error
				if len(batchRecords) > 1 {
					_, err = fmt.Fprintf(os.Stdout, "%s: %s\n", invocation.args[recordIndex], filePath)
				} else {
					_, err = fmt.Fprintln(os.Stdout, filePath)
				}
				if err != nil {
					return err
				}
			}
		}
		return nil
	case "verify":
		for _, name := range invocation.args {
			line := manager.ui.beginPackageStatus(ansiBlue, "Verifying", name, "")
			if err := manager.Verify(name); err != nil {
				line.Close()
				return err
			}
			line.Finish(ansiGreen, "Verified", name, "")
			if err := manager.ui.Err(); err != nil {
				return err
			}
		}
		return nil
	default:
		panic("validated command reached execution switch: " + invocation.name)
	}
}

func parseCommandInvocation(arguments []string) (commandInvocation, error) {
	var invocation commandInvocation
	if len(arguments) > 0 && arguments[0] == "--" {
		arguments = arguments[1:]
	}
	if len(arguments) == 0 {
		return invocation, newUsageError("missing command", "mcx [--root=<directory>] <command> [arguments]")
	}

	invocation.name = arguments[0]
	switch invocation.name {
	case "help", "--help", "-h", "install", "remove", "purge", "update", "search", "info", "list", "files", "verify":
	default:
		return invocation, newUsageError(fmt.Sprintf("unknown command %q", invocation.name), "mcx [--root=<directory>] <command> [arguments]")
	}

	arguments = arguments[1:]
	terminated := false
	for _, argument := range arguments {
		if !terminated && argument == "--" {
			terminated = true
			continue
		}
		if !terminated && strings.HasPrefix(argument, "-") {
			if invocation.name == "remove" && argument == "--force" && !invocation.force {
				invocation.force = true
				continue
			}
			return invocation, newUsageError(fmt.Sprintf("unknown option %q for %s", argument, invocation.name), commandSynopsis(invocation.name))
		}
		invocation.args = append(invocation.args, argument)
	}

	requiresNames := false
	rejectDuplicates := false
	switch invocation.name {
	case "help", "--help", "-h":
		if len(invocation.args) != 0 {
			return invocation, newUsageError("help does not accept arguments", "mcx help")
		}
	case "install", "remove", "info", "files", "verify":
		requiresNames = true
		rejectDuplicates = invocation.name == "info" || invocation.name == "files" || invocation.name == "verify"
	case "purge", "update", "list":
		if len(invocation.args) != 0 {
			return invocation, newUsageError(invocation.name+" does not accept arguments", "mcx "+invocation.name)
		}
	case "search":
		if len(invocation.args) != 1 {
			return invocation, newUsageError("search requires exactly one query", "mcx search <query>")
		}
	}

	if requiresNames {
		if len(invocation.args) == 0 {
			return invocation, newUsageError(invocation.name+" requires at least one package name", commandSynopsis(invocation.name))
		}
		if err := validatePackageNames(invocation.args, rejectDuplicates); err != nil {
			return invocation, newUsageError(err.Error(), commandSynopsis(invocation.name))
		}
	}
	return invocation, nil
}

func commandSynopsis(command string) string {
	switch command {
	case "install":
		return "mcx install <name>..."
	case "remove":
		return "mcx remove [--force] <name>..."
	case "info":
		return "mcx info <name>..."
	case "files":
		return "mcx files <name>..."
	case "verify":
		return "mcx verify <name>..."
	case "search":
		return "mcx search <query>"
	default:
		return "mcx [--root=<directory>] <command> [arguments]"
	}
}

func validatePackageNames(names []string, rejectDuplicates bool) error {
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !validRepositoryComponent(name) {
			return fmt.Errorf("invalid package name %q", name)
		}
		if rejectDuplicates && seen[name] {
			return fmt.Errorf("duplicate package name %q", name)
		}
		seen[name] = true
	}
	return nil
}

func loadInstalledRecords(manager *Manager, names []string) ([]*InstalledRecord, error) {
	records := make([]*InstalledRecord, len(names))
	for index, name := range names {
		rec, err := manager.Store.LoadInstalled(name)
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("package %q is not installed", name)
		}
		if err != nil {
			return nil, err
		}
		records[index] = rec
	}
	return records, nil
}

func writeFatalError(writer io.Writer, err error) error {
	return writeDiagnostic(writer, "mcx", "error", ansiRed, err.Error())
}
