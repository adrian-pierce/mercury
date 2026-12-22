package main
import (
	"os"
	"fmt"
	"os/exec"
	"path/filepath"
)

func RunBuild(scriptPath string, keepPkgDir bool) error {
	var pkgDirPath string
	
	absScript, err := filepath.Abs(scriptPath)
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Resolving script path — %w", err)
	}
	
	info, err := os.Stat(absScript)
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Script '%s' — %w", absScript, err)
	}
	
	if info.IsDir() {
		return fmt.Errorf("[mcx-build ERROR]: '%s' is a directory, not a script", absScript)
	}

	srcDir := os.Getenv("SRCDIR")
	if srcDir == "" {
		srcDir = filepath.Join(filepath.Dir(absScript), "srcdir")
	}
	
	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Resolving SRCDIR — %w", err)
	}
	
	if err := os.MkdirAll(absSrc, 0755); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Creating SRCDIR — %w", err)
	}

	pkgDir, err := os.MkdirTemp("", "mcx-build-pkg-*")
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Creating PKDIR — %w", err)
	}
	
	absPkg, err := filepath.Abs(pkgDir)
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Resolving PKDIR — %w", err)
	}
	
	if keepPkgDir {
		pkgDirPath = absPkg
	} else {
		defer os.RemoveAll(absPkg)
	}

	cmd := exec.Command("bash", absScript)
	cmd.Dir = filepath.Dir(absScript)
	
	cmd.Env = append(os.Environ(),
		"SRCDIR="+absSrc,
		"PKGDIR="+absPkg,
	)
	
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("[mcx-build INFO]: Build script '%s' failed — %w", scriptPath, err)
	}

	metaPath := filepath.Join(absPkg, "metadata.toml")
	if _, err := os.Stat(metaPath); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Build script did not create '%s'", metaPath)
	}
	
	meta, err := ParseMetadataFile(metaPath)
	if err != nil {
		return err
	}

	outPath := meta.FullName() + ".mcx"
	if err := BuildArchive(absPkg, outPath); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Building archive — %w", err)
	}

	sha, err := hashFile(outPath)
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Hashing output — %w", err)
	}

	fmt.Printf("\n\n≡ Build finished\n")
	fmt.Printf("  %s  %s\n", sha, outPath)

	if keepPkgDir {
		fmt.Printf("  PKGDIR saved at '%s'", pkgDirPath)
	}
	return nil
}
