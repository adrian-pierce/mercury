package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBlue    = "\x1b[34m"
	ansiMagenta = "\x1b[35m"
	statusMark  = "≡"
)

// userInterface renders human-oriented command output. Interactive statuses
// are redrawn in place; redirected output receives only completed statuses.
type userInterface struct {
	out         io.Writer
	errOut      io.Writer
	color       bool
	interactive bool
	err         error
}

func newUserInterface(out, errOut io.Writer) *userInterface {
	return &userInterface{
		out:         out,
		errOut:      errOut,
		color:       writerSupportsColor(out),
		interactive: writerIsTerminal(out) && os.Getenv("TERM") != "dumb",
	}
}

func writerIsTerminal(writer io.Writer) bool {
	file, ok := writer.(*os.File)
	if !ok {
		return false
	}
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TCGETS)
	return err == nil
}

func writerSupportsColor(writer io.Writer) bool {
	if _, disabled := os.LookupEnv("NO_COLOR"); disabled || os.Getenv("TERM") == "dumb" {
		return false
	}
	return writerIsTerminal(writer)
}

func colorize(enabled bool, color, value string) string {
	if !enabled {
		return value
	}
	return color + value + ansiReset
}

func (ui *userInterface) paint(color, value string) string {
	return colorize(ui != nil && ui.color, color, value)
}

func (ui *userInterface) recordError(err error) {
	if ui != nil && err != nil && ui.err == nil {
		ui.err = err
	}
}

// Err returns the first output error encountered by the UI. Existing rendering
// call sites remain unchanged, while the command runner can still fail.
func (ui *userInterface) Err() error {
	if ui == nil {
		return nil
	}
	return ui.err
}

// writeDiagnostic emits one consistent top-level diagnostic. Continuation
// lines are indented so joined and multi-line errors remain easy to scan.
func writeDiagnostic(writer io.Writer, program, severity, color, message string) error {
	label := colorize(writerSupportsColor(writer), ansiBold+color, severity+":")
	message = strings.ReplaceAll(message, "\n", "\n  ")
	_, err := fmt.Fprintf(writer, "%s: %s %s\n", program, label, message)
	return err
}

type statusLine struct {
	ui     *userInterface
	active bool
}

func (ui *userInterface) beginPackageStatus(color, action, name, detail string) *statusLine {
	line := &statusLine{ui: ui}
	if ui == nil || ui.out == nil {
		return line
	}
	line.active = true
	if ui.interactive {
		ui.writePackageStatus(color, action, name, detail)
	}
	return line
}

func (line *statusLine) Finish(color, action, name, detail string) {
	if line == nil || !line.active {
		return
	}
	ui := line.ui
	if ui.interactive {
		_, err := fmt.Fprint(ui.out, "\r\x1b[2K")
		ui.recordError(err)
	}
	ui.writePackageStatus(color, action, name, detail)
	_, err := fmt.Fprintln(ui.out)
	ui.recordError(err)
	line.active = false
}

// Close clears an unfinished interactive line before an error is printed.
// Non-interactive output never printed the active state, so it needs no cleanup.
func (line *statusLine) Close() {
	if line == nil || !line.active {
		return
	}
	if line.ui.interactive {
		_, err := fmt.Fprint(line.ui.out, "\r\x1b[2K")
		line.ui.recordError(err)
	}
	line.active = false
}

func (ui *userInterface) writePackageStatus(color, action, name, detail string) {
	if ui == nil || ui.out == nil {
		return
	}
	_, err := fmt.Fprintf(ui.out, "%s %s %s%s",
		ui.paint(color, statusMark),
		ui.paint(color, action),
		ui.paint(ansiBold, name),
		ui.paint(ansiDim, detail),
	)
	ui.recordError(err)
}

func (ui *userInterface) writeStatus(color, message string) {
	if ui == nil || ui.out == nil {
		return
	}
	_, err := fmt.Fprintf(ui.out, "%s %s\n", ui.paint(color, statusMark), message)
	ui.recordError(err)
}

func (ui *userInterface) warn(format string, arguments ...any) {
	if ui == nil || ui.errOut == nil {
		return
	}
	err := writeDiagnostic(ui.errOut, "mcx", "warning", ansiYellow, fmt.Sprintf(format, arguments...))
	ui.recordError(err)
}

func writePackageInfo(writer io.Writer, meta *Metadata) error {
	color := writerSupportsColor(writer)
	for _, field := range []struct {
		label string
		value string
	}{
		{label: "Name", value: meta.Name},
		{label: "Version", value: fmt.Sprintf("%s-%d", meta.Version, meta.Release)},
		{label: "Description", value: valueOrNone(meta.Description)},
		{label: "License", value: valueOrNone(meta.License)},
		{label: "Dependencies", value: stringListOrNone(meta.Dependencies)},
		{label: "Conflicts", value: stringListOrNone(meta.Conflicts)},
	} {
		label := fmt.Sprintf("%-13s", field.label+":")
		if _, err := fmt.Fprintf(writer, "%s %s\n", colorize(color, ansiBold, label), field.value); err != nil {
			return err
		}
	}
	return nil
}

func writeRepositoryPackages(writer io.Writer, packages []RepositoryPackage) error {
	color := writerSupportsColor(writer)
	names := make([]string, len(packages))
	for index, pkg := range packages {
		names[index] = pkg.Name
	}
	width := packageNameWidth(names)
	for _, pkg := range packages {
		name := paddedPackageName(pkg.Name, width, color)
		version := colorize(color, ansiMagenta, pkg.Version)
		release := colorize(color, ansiDim, strconv.Itoa(pkg.Release))
		if _, err := fmt.Fprintf(writer, "%s %s-%s\n", name, version, release); err != nil {
			return err
		}
	}
	return nil
}

func writeInstalledPackages(writer io.Writer, records []*InstalledRecord) error {
	color := writerSupportsColor(writer)
	names := make([]string, len(records))
	for index, record := range records {
		names[index] = record.Name
	}
	width := packageNameWidth(names)
	for _, record := range records {
		name := paddedPackageName(record.Name, width, color)
		version := colorize(color, ansiMagenta, record.Version)
		release := colorize(color, ansiDim, strconv.Itoa(record.Release))
		if _, err := fmt.Fprintf(writer, "%s %s-%s\n", name, version, release); err != nil {
			return err
		}
	}
	return nil
}

func packageNameWidth(names []string) int {
	width := 0
	for _, name := range names {
		if nameWidth := utf8.RuneCountInString(name); nameWidth > width {
			width = nameWidth
		}
	}
	return width
}

func paddedPackageName(name string, width int, color bool) string {
	padding := strings.Repeat(" ", width-utf8.RuneCountInString(name))
	return colorize(color, ansiBold, name) + padding
}

func valueOrNone(value string) string {
	if strings.TrimSpace(value) == "" {
		return "None"
	}
	return value
}

func stringListOrNone(values []string) string {
	if len(values) == 0 {
		return "None"
	}
	return strings.Join(values, " ")
}
