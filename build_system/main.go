package main
import (
	"os"
	"fmt"
	"flag"
)

func main() {
	flag.Usage = usage
	keepPkgDir := flag.Bool("keep-pkgdir", false, "Keep the temporary PKGDIR after build (only for debugging)")
	flag.Parse()

	args := flag.Args()
	if len(args) != 1 {
		usage()
		os.Exit(1)
	}

	if err := RunBuild(args[0], *keepPkgDir); err != nil {
		fmt.Fprintln(os.Stderr, "mcx-build:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `mcx-build — A simple, minimal build system

Usage:
  mcx-build <script.sh>
		
Environment:
  SRCDIR  Source cache directory (persistent across builds)
  PKGDIR  Fresh output directory

Options:
  --keep-pkgdir  Keep the temporary PKGDIR after build (only for debugging)

Notes:
  The '--keep-pkgdir' flag must be placed BEFORE <script.sh>.
`)
}
