package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox/cache"
)

// cacheTransferDir holds the cache tarballs while they move between the host
// and the guest. Root writes and reads them, and the runner streams them as
// root. In a directory that the agent's user can write, that user could put a
// symlink or a file of its own in place of a tarball, and root would then
// write or archive through it. /var/lib is writable only by root, so the
// agent's user cannot make or replace this directory or anything in it, and
// the directory is 0700 so that the user cannot read the tarballs either.
const cacheTransferDir = "/var/lib/kvarn-cache"

// prepareCacheTransferDir makes cacheTransferDir as root, or sets its mode
// when it exists.
func prepareCacheTransferDir(ctx context.Context, proxy RunnerProxy) error {
	resp, err := proxy.Exec(ctx, &v1.ExecRequest{
		Command:    "install",
		Args:       []string{"-d", "-m", "0700", cacheTransferDir},
		Privileged: true,
	})
	if err != nil {
		return fmt.Errorf("make %s: %w", cacheTransferDir, err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("make %s failed (exit %d): %s", cacheTransferDir, resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// The cache scripts run as root, because only root can open the tarballs in
// cacheTransferDir. They take every path as an argument and never as part of
// the script text: a cache path and a bucket name come from kvarn.yml, which a
// branch can change.
//
// Root opens only the tarball. tar and mkdir run as the kvarn user through
// runuser, and every cache path is below the kvarn home
// (project.CheckDataPath). The kvarn user owns that directory and can change
// it at any time, also while a script runs, because its background processes
// can outlive the agent. A path check that root does first and a tar that root
// runs after it can therefore see two different trees. When tar runs as the
// kvarn user, it does not matter what a path points to when tar uses it: tar
// can read and write only what the kvarn user can read and write already.
// For the same reason the extracted files belong to the kvarn user, and their
// modes follow its umask.

// cacheRestoreScript extracts the tarball $1 into the directory $2. Root
// feeds the tarball to tar on stdin. mkdir -p makes the missing directories
// of $2 as the kvarn user, so that the user owns them and the job can write
// beside the cached directory. The tarball is removed on every exit.
const cacheRestoreScript = `set -e
tarball=$1 target=$2
trap 'rm -f -- "$tarball"' EXIT
cd /
runuser -u kvarn -- mkdir -p -- "$target"
runuser -u kvarn -- tar -C "$target" --zstd --no-same-owner -xf - < "$tarball"`

// cacheSaveScript archives the directory $1 into the tarball $2. tar writes
// the archive to stdout, and root writes stdout to $2. A failed archive is
// removed, so that a partial tarball is never streamed out.
const cacheSaveScript = `set -e
dir=$1 tarball=$2
cd /
status=0
runuser -u kvarn -- tar -C "$dir" --zstd -cf - . > "$tarball" || status=$?
if [ "$status" -ne 0 ]; then
	rm -f -- "$tarball"
	exit "$status"
fi`

// RestoreCache uploads cached tarballs to the guest and extracts them. A
// layer that cannot be restored is skipped, because a cache only makes a job
// faster. CacheRestoredEvent names each skipped path and the reason, so that
// a slow job shows why it started cold.
func RestoreCache(ctx context.Context, proxy RunnerProxy, provider cache.Provider, layers []cache.Layer, onEvent func(Event)) error {
	var skipped []CacheSkip
	total := len(layers)
	for i, layer := range layers {
		if onEvent != nil {
			onEvent(CacheProgressEvent{Path: layer.GuestPath, Index: i + 1, Total: total, Restoring: true})
		}
		if reason := restoreCacheLayer(ctx, proxy, provider, layer); reason != "" {
			skipped = append(skipped, CacheSkip{Path: layer.GuestPath, Reason: reason})
		}
	}
	if onEvent != nil {
		onEvent(CacheRestoredEvent{Skipped: skipped})
	}
	return nil
}

// restoreCacheLayer restores one layer. It returns why the layer was skipped,
// or "" when the layer was restored or the cache has no tarball for it.
func restoreCacheLayer(ctx context.Context, proxy RunnerProxy, provider cache.Provider, layer cache.Layer) string {
	guestPath := layer.GuestPath
	res, err := provider.Restore(layer.Key)
	if err != nil {
		slog.Warn("failed to restore cache", "path", guestPath, "error", err)
		return fmt.Sprintf("read the stored cache: %v", err)
	}
	if res == nil {
		return ""
	}

	if res.Warm {
		slog.Info("cache warm start", "bucket", layer.Key.Bucket, "path", guestPath,
			"requested", layer.Key.InputKey, "served", res.InputKey)
	}

	if err := project.CheckDataPath(guestPath); err != nil {
		res.Reader.Close()
		slog.Warn("refused to restore cache", "path", guestPath, "error", err)
		return err.Error()
	}
	tmpFile := fmt.Sprintf("%s/%s.tar.zst", cacheTransferDir, tempName(layer.Key))

	if err := prepareCacheTransferDir(ctx, proxy); err != nil {
		res.Reader.Close()
		slog.Warn("failed to prepare cache transfer", "path", guestPath, "error", err)
		return err.Error()
	}

	// Stream tarball to guest. The handler closes the reader when done.
	if err := proxy.StreamToGuest(ctx, tmpFile, res.Reader, 0); err != nil {
		res.Reader.Close()
		slog.Warn("failed to stream cache tarball", "path", guestPath, "error", err)
		return fmt.Sprintf("copy the cache into the VM: %v", err)
	}

	resp, err := proxy.Exec(ctx, &v1.ExecRequest{
		Command:    "sh",
		Args:       []string{"-c", cacheRestoreScript, "sh", tmpFile, guestPath},
		Privileged: true,
	})
	if err != nil {
		slog.Warn("failed to extract cache tarball", "path", guestPath, "error", err)
		return fmt.Sprintf("extract the cache: %v", err)
	}
	if resp.ExitCode != 0 {
		stderr := strings.TrimSpace(resp.Stderr)
		slog.Warn("cache extract failed", "path", guestPath, "exit_code", resp.ExitCode, "stderr", stderr)
		return fmt.Sprintf("extract the cache (exit %d): %s", resp.ExitCode, lastLine(stderr))
	}

	slog.Info("restored cache", "path", guestPath, "bucket", layer.Key.Bucket, "warm", res.Warm)
	return ""
}

// lastLine returns the last line of s. The last line of a failed command's
// stderr usually says why it failed, and a skip reason must stay short.
func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// SaveCache creates tarballs from guest paths and stores them via the provider.
// Write-once: a layer already present is skipped before any guest-side tar runs.
func SaveCache(ctx context.Context, proxy RunnerProxy, provider cache.Provider, layers []cache.Layer, onEvent func(Event)) error {
	var errs []error
	total := len(layers)
	for i, layer := range layers {
		if onEvent != nil {
			onEvent(CacheProgressEvent{Path: layer.GuestPath, Index: i + 1, Total: total, Restoring: false})
		}
		if has, err := provider.Has(layer.Key); err == nil && has {
			slog.Debug("cache already present, skipping save", "path", layer.GuestPath, "bucket", layer.Key.Bucket)
			continue
		}
		if err := saveCacheLayer(ctx, proxy, provider, layer); err != nil {
			slog.Warn("failed to save cache", "path", layer.GuestPath, "error", err)
			errs = append(errs, fmt.Errorf("save cache %s: %w", layer.GuestPath, err))
		}
	}
	if onEvent != nil {
		onEvent(CacheSavedEvent{})
	}
	return errors.Join(errs...)
}

func saveCacheLayer(ctx context.Context, proxy RunnerProxy, provider cache.Provider, layer cache.Layer) error {
	guestPath := layer.GuestPath
	if err := project.CheckDataPath(guestPath); err != nil {
		return fmt.Errorf("refused to save cache: %w", err)
	}

	// Check if the directory exists before trying to tar it.
	resp, err := proxy.Exec(ctx, &v1.ExecRequest{
		Command:    "test",
		Args:       []string{"-d", guestPath},
		Privileged: true,
	})
	if err != nil {
		return fmt.Errorf("check cache dir: %w", err)
	}
	if resp.ExitCode != 0 {
		slog.Debug("cache directory does not exist, skipping", "path", guestPath)
		return nil
	}

	tmpFile := fmt.Sprintf("%s/%s.tar.zst", cacheTransferDir, tempName(layer.Key))
	if err := prepareCacheTransferDir(ctx, proxy); err != nil {
		return err
	}

	// Create tarball in guest.
	resp, err = proxy.Exec(ctx, &v1.ExecRequest{
		Command:    "sh",
		Args:       []string{"-c", cacheSaveScript, "sh", guestPath, tmpFile},
		Privileged: true,
	})
	if err != nil {
		return fmt.Errorf("create tarball: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("tar failed (exit %d): %s", resp.ExitCode, resp.Stderr)
	}

	// Stream tarball from guest directly into the cache provider.
	pr, pw := io.Pipe()
	saveErrCh := make(chan error, 1)
	go func() {
		saveErrCh <- provider.Save(layer.Key, pr)
		pr.Close()
	}()

	if err := proxy.StreamFromGuest(ctx, tmpFile, pw); err != nil {
		pw.Close()
		return fmt.Errorf("stream tarball from guest: %w", err)
	}
	pw.Close()

	if err := <-saveErrCh; err != nil {
		return fmt.Errorf("store tarball: %w", err)
	}

	// Clean up temp file in guest.
	proxy.Exec(ctx, &v1.ExecRequest{
		Command:    "rm",
		Args:       []string{"-f", tmpFile},
		Privileged: true,
	})

	slog.Info("saved cache", "path", guestPath, "bucket", layer.Key.Bucket)
	return nil
}

// tempName builds a collision-free guest temp-file stem for a layer. The
// InputKey alone can collide across buckets (two tools sharing a lockfile
// digest), so the bucket is folded in. Bucket may contain ':' or '/', which
// are unsafe in a filename, so they are flattened to '_'.
func tempName(key cache.Key) string {
	bucket := key.Bucket
	out := make([]rune, 0, len(bucket))
	for _, r := range bucket {
		if r == '/' || r == ':' || r == ' ' {
			out = append(out, '_')
			continue
		}
		out = append(out, r)
	}
	return string(out) + "-" + key.InputKey
}

// OwnedDirs returns the directory chain that a privileged script makes for
// guestPath and gives to the kvarn user: every path component below the kvarn
// home directory, down to and including guestPath, parent first. A directory
// that root makes for a nested path (e.g. /home/kvarn/state/db when restoring
// /home/kvarn/state/db/pg) must belong to the kvarn user too, or the preview
// cannot write beside the restored directory. For a path outside the home
// directory only the leaf is returned, because the kvarn user must not get a
// directory of the system. project.CheckDataPath refuses such a path before
// any script runs.
//
// The preview state restore uses it: that restore runs as root, because the
// state keeps the owners of its files.
func OwnedDirs(guestPath string) []string {
	if guestPath == project.GuestHome || !strings.HasPrefix(guestPath, project.GuestHome+"/") {
		return []string{guestPath}
	}
	rel := strings.TrimPrefix(guestPath, project.GuestHome+"/")
	var dirs []string
	cur := project.GuestHome
	for _, p := range strings.Split(rel, "/") {
		if p == "" {
			continue
		}
		cur += "/" + p
		dirs = append(dirs, cur)
	}
	return dirs
}
