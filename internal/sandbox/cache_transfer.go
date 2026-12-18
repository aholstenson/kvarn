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

// The cache scripts take every path as an argument and never as part of the
// script text: a cache path and a bucket name come from kvarn.yml, which a
// branch can change, and the scripts run as root.

// cacheRestoreScript extracts the tarball $1 into the directory $2 as root
// and gives the directories $3... to the kvarn user.
//
// The extraction runs at boot, before any command of the agent's user, but
// the worktree and the kvarn home can already hold symlinks that a branch
// committed. Root would follow such a symlink for mkdir, chown and the
// extraction, so the restore stops when the target or a directory above it
// is a symlink that root does not own. The symlinks of the system, which root
// owns, stay usable. chown -h does not follow a symlink either.
const cacheRestoreScript = `set -e
tarball=$1 target=$2
shift 2
d=$target
while :; do
	if [ -n "$(find "$d" -prune -type l ! -user 0 2>/dev/null)" ]; then
		echo "$d is a symlink that root does not own" >&2
		exit 3
	fi
	[ "$d" = / ] && break
	d=$(dirname -- "$d")
done
mkdir -p -- "$target"
chown -h kvarn:kvarn -- "$@"
tar -C "$target" --zstd --owner=kvarn --group=kvarn -xf "$tarball"
rm -f -- "$tarball"`

// cacheSaveScript archives the directory $1 into the tarball $2 as root.
const cacheSaveScript = `set -e
tar -C "$1" --zstd -cf "$2" .`

// RestoreCache uploads cached tarballs to the guest and extracts them.
func RestoreCache(ctx context.Context, proxy RunnerProxy, provider cache.Provider, layers []cache.Layer, onEvent func(Event)) error {
	total := len(layers)
	for i, layer := range layers {
		if onEvent != nil {
			onEvent(CacheProgressEvent{Path: layer.GuestPath, Index: i + 1, Total: total, Restoring: true})
		}
		res, err := provider.Restore(layer.Key)
		if err != nil {
			slog.Warn("failed to restore cache", "path", layer.GuestPath, "error", err)
			continue
		}
		if res == nil {
			continue
		}

		if res.Warm {
			slog.Info("cache warm start", "bucket", layer.Key.Bucket, "path", layer.GuestPath,
				"requested", layer.Key.InputKey, "served", res.InputKey)
		}

		guestPath := layer.GuestPath
		tmpFile := fmt.Sprintf("%s/%s.tar.zst", cacheTransferDir, tempName(layer.Key))

		if err := prepareCacheTransferDir(ctx, proxy); err != nil {
			res.Reader.Close()
			slog.Warn("failed to prepare cache transfer", "path", guestPath, "error", err)
			continue
		}

		// Stream tarball to guest. The handler closes the reader when done.
		if err := proxy.StreamToGuest(ctx, tmpFile, res.Reader, 0); err != nil {
			res.Reader.Close()
			slog.Warn("failed to stream cache tarball", "path", guestPath, "error", err)
			continue
		}

		// The privileged mkdir -p creates any missing ancestors as root, so
		// the extraction gives every directory in the chain below the kvarn
		// home (not just the leaf) to the kvarn user: otherwise caching a
		// nested path like /home/kvarn/.cache/nix would leave
		// /home/kvarn/.cache root-owned, and the job's own writes there
		// (e.g. Go creating .cache/go-build) would be denied.
		args := append([]string{"-c", cacheRestoreScript, "sh", tmpFile, guestPath}, OwnedDirs(guestPath)...)
		resp, err := proxy.Exec(ctx, &v1.ExecRequest{
			Command:    "sh",
			Args:       args,
			Privileged: true,
		})
		if err != nil {
			slog.Warn("failed to extract cache tarball", "path", guestPath, "error", err)
			continue
		}
		if resp.ExitCode != 0 {
			slog.Warn("cache extract failed", "path", guestPath, "exit_code", resp.ExitCode, "stderr", resp.Stderr)
			continue
		}

		slog.Info("restored cache", "path", guestPath, "bucket", layer.Key.Bucket, "warm", res.Warm)
	}
	if onEvent != nil {
		onEvent(CacheRestoredEvent{})
	}
	return nil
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

// OwnedDirs returns the directory chain that must be chowned to the kvarn user
// after a privileged mkdir -p of guestPath: every path component below the
// kvarn home directory, down to and including guestPath. This fixes ancestors
// that mkdir -p created as root (e.g. /home/kvarn/.cache when caching
// /home/kvarn/.cache/nix). For paths outside the home directory only the leaf
// is returned — the caller cannot assume the kvarn user owns arbitrary system
// directories, matching the prior leaf-only behavior for such paths.
//
// Exported because preview state transfers face the same problem with the same
// answer: a declared state path several levels under the home directory is
// created by the same privileged mkdir -p and needs the same chown chain.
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
