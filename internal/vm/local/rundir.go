//go:build darwin || linux

package local

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aholstenson/kvarn/internal/vm/local/vmtable"
	"golang.org/x/sys/unix"
)

// runDir is the run directory of one Provider. The comment above
// runDirPrefix in sweep.go tells what it is for and how its lock works.
type runDir struct {
	path  string
	lock  *os.File
	table *vmtable.Store
	seq   atomic.Uint64
}

// heldRunDirs keeps the lock of every run directory this process made. The
// lock must stay until the process exits, and an *os.File that nothing
// refers to is closed by its finalizer, which would release the lock while
// the VMs in the directory still run.
var (
	heldRunDirsMu sync.Mutex
	heldRunDirs   []*runDir
)

// createRunDir makes a new run directory in tmp and locks it.
func createRunDir(tmp string) (*runDir, error) {
	staging, err := os.MkdirTemp(tmp, runDirStagingPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("create VM run directory: %w", err)
	}
	lock, err := lockDir(staging)
	if err != nil {
		_ = os.Remove(staging)
		return nil, fmt.Errorf("lock VM run directory: %w", err)
	}
	// The lock is on the directory itself, so it stays with the directory
	// through the rename. The random part makes the name unique: a rename
	// onto an existing empty directory would replace it.
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		lock.Close()
		_ = os.Remove(staging)
		return nil, fmt.Errorf("name VM run directory: %w", err)
	}
	path := filepath.Join(tmp, runDirPrefix+strconv.Itoa(os.Getpid())+"-"+hex.EncodeToString(suffix))
	if err := os.Rename(staging, path); err != nil {
		lock.Close()
		_ = os.Remove(staging)
		return nil, fmt.Errorf("name VM run directory: %w", err)
	}
	table, err := vmtable.Open(filepath.Join(path, runDirTableFile))
	if err != nil {
		lock.Close()
		_ = os.RemoveAll(path)
		return nil, err
	}
	r := &runDir{path: path, lock: lock, table: table}
	heldRunDirsMu.Lock()
	heldRunDirs = append(heldRunDirs, r)
	heldRunDirsMu.Unlock()
	return r, nil
}

// lockDir opens the directory at path and takes an exclusive flock on it
// without a wait. It returns unix.EWOULDBLOCK when another open file holds
// the lock, in this process or in another one.
func lockDir(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// newVMBase returns a new path prefix for the files of one VM. Each file
// adds a short extension. The names are short because the QMP socket path
// must fit in a unix socket address.
func (r *runDir) newVMBase() string {
	return filepath.Join(r.path, "vm"+strconv.FormatUint(r.seq.Add(1), 10))
}

// runHolder creates the run directory of a Provider on first use. The zero
// value is ready to use, so a zero Provider also works.
type runHolder struct {
	mu  sync.Mutex
	dir *runDir
}

// get returns the run directory and makes it when there is none yet. A
// failure is not kept, so a later call tries again.
func (h *runHolder) get() (*runDir, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dir != nil {
		return h.dir, nil
	}
	dir, err := createRunDir(os.TempDir())
	if err != nil {
		return nil, err
	}
	h.dir = dir
	return dir, nil
}

// table returns the VM table of the run directory, or nil when there is no
// run directory.
func (h *runHolder) table() *vmtable.Store {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dir == nil {
		return nil
	}
	return h.dir.table
}

// sweepRunDirs removes the run directories in tmp whose owner has exited.
// For each one it first calls reap with the path, when reap is not nil, so
// the caller can stop what the dead owner left running. A directory whose
// lock another open file holds belongs to a live Provider and stays, and so
// does the run directory of this process.
func sweepRunDirs(tmp string, now time.Time, reap func(dir string)) {
	entries, err := os.ReadDir(tmp)
	if err != nil {
		slog.Warn("could not read the temp directory to sweep VM run directories", "dir", tmp, "error", err)
		return
	}
	for _, e := range entries {
		name := e.Name()
		staging := strings.HasPrefix(name, runDirStagingPrefix)
		if !staging && !strings.HasPrefix(name, runDirPrefix) {
			continue
		}
		// A symbolic link is never a run directory: the sweep would remove
		// what it points to.
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(tmp, name)
		if staging {
			info, err := e.Info()
			if err != nil || now.Sub(info.ModTime()) < stagingMaxAge {
				continue
			}
		}
		lock, err := lockDir(path)
		if errors.Is(err, unix.EWOULDBLOCK) {
			continue
		}
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				slog.Warn("could not lock a VM run directory", "dir", path, "error", err)
			}
			continue
		}
		if reap != nil && !staging {
			reap(path)
		}
		if err := os.RemoveAll(path); err != nil {
			slog.Warn("could not remove the VM run directory of an exited process", "dir", path, "error", err)
		} else {
			slog.Info("removed the VM run directory of an exited process", "dir", path)
		}
		lock.Close()
	}
}
