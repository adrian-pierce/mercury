package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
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
	errColor    bool
	interactive bool
}

func newUserInterface(out, errOut io.Writer) *userInterface {
	return &userInterface{
		out:         out,
		errOut:      errOut,
		color:       writerSupportsColor(out),
		errColor:    writerSupportsColor(errOut),
		interactive: writerIsTerminal(out) && os.Getenv("TERM") != "dumb",
	}
}

func writerIsTerminal(writer io.Writer) bool {
	file, ok := writer.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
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
		fmt.Fprint(ui.out, "\r\x1b[2K")
	}
	ui.writePackageStatus(color, action, name, detail)
	fmt.Fprintln(ui.out)
	line.active = false
}

// Close terminates an unfinished interactive line before an error is printed.
// Non-interactive output never printed the active state, so it needs no cleanup.
func (line *statusLine) Close() {
	if line == nil || !line.active {
		return
	}
	if line.ui.interactive {
		fmt.Fprintln(line.ui.out)
	}
	line.active = false
}

func (ui *userInterface) writePackageStatus(color, action, name, detail string) {
	fmt.Fprintf(ui.out, "%s %s %s%s",
		ui.paint(color, statusMark),
		ui.paint(color, action),
		ui.paint(ansiBold, name),
		detail,
	)
}

func (ui *userInterface) warn(format string, arguments ...any) {
	if ui == nil || ui.errOut == nil {
		return
	}
	prefix := colorize(ui.errColor, ansiBold+ansiYellow, "[mcx WARN]:")
	fmt.Fprintf(ui.errOut, "%s %s\n", prefix, fmt.Sprintf(format, arguments...))
}

func writePackageInfo(writer io.Writer, meta *Metadata) {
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
		label := fmt.Sprintf("%-13s", field.label)
		fmt.Fprintf(writer, "%s : %s\n", colorize(color, ansiBold, label), field.value)
	}
}

func writeRepositoryPackages(writer io.Writer, packages []RepositoryPackage) {
	color := writerSupportsColor(writer)
	for _, pkg := range packages {
		name := colorize(color, ansiBold, pkg.Name)
		version := colorize(color, ansiMagenta, pkg.Version)
		release := colorize(color, ansiDim, strconv.Itoa(pkg.Release))
		fmt.Fprintf(writer, "%s %s-%s\n", name, version, release)
	}
}

func writeInstalledPackages(writer io.Writer, records []*InstalledRecord) {
	color := writerSupportsColor(writer)
	for _, record := range records {
		name := colorize(color, ansiBold, record.Name)
		version := colorize(color, ansiMagenta, record.Version)
		release := colorize(color, ansiDim, strconv.Itoa(record.Release))
		fmt.Fprintf(writer, "%s %s-%s\n", name, version, release)
	}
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
