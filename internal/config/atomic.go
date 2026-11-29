package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// Sentinel errors returned by atomic regular-file writers when the target path
// resolves to a symbolic link or non-regular filesystem entry.
var (
	ErrSymlinkTarget  = errors.New("refusing to overwrite symbolic link")
	ErrNotRegularFile = errors.New("destination is not a regular file")
)

// WriteAtomicRegularFile writes data to destPath via a sibling temporary file
// in filepath.Dir(destPath) with mode perm (defaulting 0 to 0o644), refusing to
// overwrite symbolic links, directories, or other non-regular entries.
func WriteAtomicRegularFile(destPath string, data []byte, perm fs.FileMode) error {
	return writeAtomicImpl(destPath, data, perm, false)
}

// WriteAtomicRegularFileMkdir creates filepath.Dir(destPath) (if absent) and
// writes data atomically via WriteAtomicRegularFile.
func WriteAtomicRegularFileMkdir(destPath string, data []byte, perm fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	return writeAtomicImpl(destPath, data, perm, false)
}

// WriteAtomicExistingRegularFile overwrites an existing regular file at
// destPath atomically via a sibling temporary file, preserving the existing
// permission bits when perm == 0 and refusing symbolic links or non-regular
// entries both before creating the temporary file and immediately prior to
// rename.
func WriteAtomicExistingRegularFile(destPath string, data []byte, perm fs.FileMode) error {
	return writeAtomicImpl(destPath, data, perm, true)
}

func writeAtomicImpl(destPath string, data []byte, perm fs.FileMode, requireExisting bool) error {
	if requireExisting {
		info, err := checkRegularTarget(destPath, true)
		if err != nil {
			return err
		}
		if perm == 0 {
			perm = info.Mode().Perm()
		}
	}
	if perm == 0 {
		perm = 0o644
	}

	f, err := os.CreateTemp(filepath.Dir(destPath), ".pb-tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	_, wErr := f.Write(data)
	cErr := f.Close()
	if wErr != nil || cErr != nil {
		_ = os.Remove(tmpName)
		return errors.Join(wErr, cErr)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpName, perm); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
	}

	if _, err := checkRegularTarget(destPath, requireExisting); err != nil {
		removeTemp(tmpName)
		return err
	}

	if err := os.Rename(tmpName, destPath); err != nil {
		if runtime.GOOS == "windows" {
			_ = os.Chmod(destPath, 0o644)
			_ = os.Remove(destPath)
			if rErr := os.Rename(tmpName, destPath); rErr == nil {
				if perm&0o200 == 0 {
					_ = os.Chmod(destPath, perm)
				}
				return nil
			}
		}
		removeTemp(tmpName)
		return err
	}
	if runtime.GOOS == "windows" && perm&0o200 == 0 {
		_ = os.Chmod(destPath, perm)
	}
	return nil
}

func removeTemp(tmpName string) {
	if runtime.GOOS == "windows" {
		_ = os.Chmod(tmpName, 0o644)
	}
	_ = os.Remove(tmpName)
}

func checkRegularTarget(destPath string, requireExisting bool) (fs.FileInfo, error) {
	st, err := os.Lstat(destPath)
	if err != nil {
		if !requireExisting && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if st.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrSymlinkTarget, destPath)
	}
	if st.IsDir() || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s", ErrNotRegularFile, destPath)
	}
	return st, nil
}

// ReadOptionalLockFile reads and parses a regular `pb.lock` file at lockPath,
// returning (nil, false, nil) when absent and refusing symbolic links or
// non-regular filesystem entries with ErrSymlinkTarget or ErrNotRegularFile.
func ReadOptionalLockFile(lockPath string) (*LockFile, bool, error) {
	st, err := checkRegularTarget(lockPath, false)
	if err != nil {
		return nil, false, err
	}
	if st == nil {
		return nil, false, nil
	}
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		return nil, false, err
	}
	lf, err := ParseLock(raw)
	if err != nil {
		return nil, true, err
	}
	return lf, true, nil
}
