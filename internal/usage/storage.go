package usage

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const maxUsageFileBytes int64 = 16 << 20

// writeFileAtomic 在同一目录写临时文件、fsync，再原子替换目标文件。
func writeFileAtomic(path string, raw []byte) (err error) {
	if int64(len(raw)) > maxUsageFileBytes {
		return fmt.Errorf("usage: file exceeds %d bytes", maxUsageFileBytes)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".usage-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	if runtime.GOOS != "windows" {
		if err = tmp.Chmod(0o600); err != nil {
			return err
		}
	}
	if _, err = tmp.Write(raw); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmpPath, path); err != nil {
		return err
	}
	_ = syncDir(dir)
	return nil
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readFileBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxUsageFileBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", ErrStorageCorrupt, maxUsageFileBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxUsageFileBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxUsageFileBytes {
		return nil, fmt.Errorf("%w: file exceeds %d bytes", ErrStorageCorrupt, maxUsageFileBytes)
	}
	return raw, nil
}

func copyTimePtr(v *time.Time) *time.Time {
	if v == nil {
		return nil
	}
	copy := v.UTC()
	return &copy
}
