package main
import (
	"io"
	"os"
	"fmt"
	"sort"
	"os/exec"
	"archive/tar"
	"path/filepath"
)

var volatilePaths = map[string]bool{
	"usr/share/info/dir":     true,
	"usr/share/info/dir.old": true,
	"etc/ld.so.cache":        true,
	"etc/mtab":               true,
	"var/log/lastlog":        true,
	"etc/.pwd.lock":          true,
	"etc/gshadow-":           true,
	"etc/group-":             true,
	"etc/shadow-":            true,
	"etc/passwd-":            true,
}

// metadata.toml is written at the archive root; every other entry is
// prefixed with "payload/". Compression is delegated to xz(-9e -T0).
func BuildArchive(pkgdir, outPath string) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".mcx-build-*")
	if err != nil {
		return err
	}
	
	tmpPath := tmp.Name()
	success := false
	
	defer func() {
		if !success {
			tmp.Close()
			os.Remove(tmpPath)
		}
	}()

	xz := exec.Command("xz", "-9e", "-T0", "-c")
	xz.Stdout = tmp
	xz.Stderr = os.Stderr
	xzIn, err := xz.StdinPipe()
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: xz stdin — %w", err)
	}
	
	if err := xz.Start(); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Starting xz — %w", err)
	}

	tw := tar.NewWriter(xzIn)
	writeErr := writeArchive(tw, pkgdir)
	closeErr := tw.Close()
	pipeErr := xzIn.Close()
	waitErr := xz.Wait()

	if writeErr != nil {
		return fmt.Errorf("[mcx-build ERROR]: Writing tar — %w", writeErr)
	}
	
	if closeErr != nil {
		return fmt.Errorf("[mcx-build ERROR]: Closing tar — %w", closeErr)
	}
	
	if pipeErr != nil {
		return fmt.Errorf("[mcx-build ERROR]: Closing xz stdin — %w", pipeErr)
	}
	
	if waitErr != nil {
		return fmt.Errorf("[mcx-build ERROR]: xz — %w", waitErr)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Closing output — %w", err)
	}
	
	if err := os.Chmod(tmpPath, 0644); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: chmod output — %w", err)
	}
	
	if err := os.Rename(tmpPath, outPath); err != nil {
		return fmt.Errorf("[mcx-build ERROR]: Renaming output — %w", err)
	}
	
	success = true
	return nil
}

func writeArchive(tw *tar.Writer, pkgdir string) error {
	metaPath := filepath.Join(pkgdir, "metadata.toml")
	info, err := os.Lstat(metaPath)
	
	if err != nil {
		return fmt.Errorf("[mcx-build ERROR]: metadata.toml — %w", err)
	}
	
	if err := writeTarEntry(tw, metaPath, "metadata.toml", info); err != nil {
		return err
	}

	var paths []string
	err = filepath.Walk(pkgdir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		
		if path == pkgdir || path == metaPath {
			return nil
		}
		
		paths = append(paths, path)
		return nil
	})
	
	if err != nil {
		return err
	}

	sort.Strings(paths)
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(pkgdir, path)
		if err != nil {
			return err
		}

		relSlash := filepath.ToSlash(rel)
		if volatilePaths[relSlash] {
			fmt.Fprintf(os.Stderr, "[mcx-build INFO]: skipping volatile path %q\n", relSlash)
			continue
		}

		arcname := "payload/" + relSlash
		if err := writeTarEntry(tw, path, arcname, info); err != nil {
			return err
		}
	}

	return nil
}

func writeTarEntry(tw *tar.Writer, path, arcname string, info os.FileInfo) error {
	var link string
	if info.Mode()&os.ModeSymlink != 0 {
		var err error
		link, err = os.Readlink(path)
		
		if err != nil {
			return err
		}
	}
	
	hdr, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	
	hdr.Name = arcname
	hdr.Uid = 0
	hdr.Gid = 0
	hdr.Uname = ""
	hdr.Gname = ""
	
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	
	if info.Mode().IsRegular() {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		
		_, copyErr := io.Copy(tw, f)
		f.Close()
		if copyErr != nil {
			return copyErr
		}
	}
	
	return nil
}
