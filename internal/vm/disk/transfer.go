package disk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
)

// sparseChunk is the unit CopySparse reads and compares against zero. It is a
// multiple of every common filesystem block size, so a hole that the copy
// leaves lines up with blocks the destination filesystem can leave
// unallocated.
const sparseChunk = 1 << 20

// MoveFile moves src to dst. A rename is free and atomic, so it is used when
// both paths are on one filesystem. Across filesystems the file is copied
// with CopySparse and the source is removed after the copy is complete, so a
// failure never leaves dst as the only, partial copy.
//
// dst must not exist yet.
func MoveFile(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("move %s: %s already exists", src, dst)
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	} else if !isCrossDevice(err) {
		return fmt.Errorf("move %s to %s: %w", src, dst, err)
	}
	if err := CopySparse(src, dst); err != nil {
		return err
	}
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("remove %s after copy: %w", src, err)
	}
	return nil
}

// CloneOrCopy makes dst a copy of src. It uses a copy-on-write clone where
// the filesystem supports one, because a VM disk is many gigabytes and a
// clone costs neither time nor space. Elsewhere it falls back to CopySparse.
//
// dst must not exist yet.
func CloneOrCopy(src, dst string) error {
	if err := CloneFile(src, dst); err == nil {
		return nil
	}
	return CopySparse(src, dst)
}

// CopySparse copies src to dst and leaves a hole wherever src holds a whole
// chunk of zeros. A raw VM disk is mostly unwritten space, so a plain copy
// would allocate its full virtual size on the destination.
//
// dst must not exist yet. It is synced before CopySparse returns, so a crash
// after a successful return cannot lose the copy. On failure dst is removed.
func CopySparse(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", src, err)
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("close %s: %w", dst, cerr)
		}
		if err != nil {
			os.Remove(dst)
		}
	}()

	buf := make([]byte, sparseChunk)
	zero := make([]byte, sparseChunk)
	var off int64
	for {
		n, rerr := io.ReadFull(in, buf)
		if n > 0 {
			if bytes.Equal(buf[:n], zero[:n]) {
				off += int64(n)
			} else {
				if _, err := out.WriteAt(buf[:n], off); err != nil {
					return fmt.Errorf("write %s: %w", dst, err)
				}
				off += int64(n)
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read %s: %w", src, rerr)
		}
	}

	// Trailing holes are not written, so set the size explicitly.
	if err := out.Truncate(info.Size()); err != nil {
		return fmt.Errorf("size %s: %w", dst, err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dst, err)
	}
	return nil
}
