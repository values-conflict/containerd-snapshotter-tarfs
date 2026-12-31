package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// ociWhiteouts rewrites the deletions which overlayfs recorded in an upper dir into the OCI image spec's names for them, which are what [LayeredFS] reads: a 0:0 character device becomes ".wh.<name>", and an opaque directory gets a ".wh..wh..opq" inside it.
func ociWhiteouts(upperDir string) error {
	return filepath.WalkDir(upperDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			opaque, err := isOpaqueDir(path)
			if err != nil {
				return fmt.Errorf("checking whether %q is opaque: %w", path, err)
			}
			if opaque {
				return os.WriteFile(filepath.Join(path, ".wh..wh..opq"), nil, 0o644)
			}

		case d.Type()&fs.ModeCharDevice != 0:
			var st syscall.Stat_t
			if err := syscall.Lstat(path, &st); err != nil {
				return fmt.Errorf("lstat %q: %w", path, err)
			}
			if st.Rdev == 0 {
				if err := os.Remove(path); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(filepath.Dir(path), ".wh."+d.Name()), nil, 0o644)
			}
		}
		return nil
	})
}

// isOpaqueDir reports whether overlayfs marked dir as hiding everything the layers beneath have in it.
func isOpaqueDir(dir string) (bool, error) {
	// ("user." is what a mount with the "userxattr" option uses)
	for _, attr := range []string{"trusted.overlay.opaque", "user.overlay.opaque"} {
		value := make([]byte, 1)
		n, err := syscall.Getxattr(dir, attr, value)
		switch {
		case err == nil:
			if n == 1 && value[0] == 'y' {
				return true, nil
			}

		case errors.Is(err, syscall.ENODATA), errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.ERANGE):
			// not set, not something this filesystem can hold, or not the single byte we are looking for

		default:
			return false, err
		}
	}
	return false, nil
}
