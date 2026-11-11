package lifecycle

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/carlos-sarmiento/ontzi/internal/store"
)

// errOverLimit aborts a backup that grew past the limit.
var errOverLimit = errors.New("backup over limit")

// countingWriter fails once more than limit bytes were written.
type countingWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.limit {
		return 0, errOverLimit
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func (m *Manager) backupPath(id string) string { return filepath.Join(m.backupsDir(), id+".tar.zst") }

// takeBackup runs the backup steps for a stopping container and returns the
// backup ID (also for skipped and failed backups), or "" if it could not
// even record one.
func (m *Manager) takeBackup(ctx context.Context, c *store.Container) string {
	b := &store.Backup{ID: newID("bak_"), ContainerID: c.ID, SessionID: c.SessionID, State: store.BackupTaking, CreatedAt: m.now()}
	if err := m.st.Tx(ctx, func(t *store.Tx) error { return t.InsertBackup(b) }); err != nil {
		m.log.Error("backup: insert row", "container", c.ID, "err", err)
		return ""
	}
	size, err := m.writeBackup(ctx, c, b.ID)
	switch {
	case errors.Is(err, errOverLimit):
		b.State, b.SkipReason = store.BackupSkipped, "over_4gib"
		m.finishBackup(ctx, b, "backup_skipped", map[string]any{"reason": "over_4gib"})
	case err != nil:
		m.log.Error("backup failed", "container", c.ID, "backup", b.ID, "err", err)
		b.State = store.BackupFailed
		m.finishBackup(ctx, b, "backup_failed", map[string]any{"error": err.Error()})
		m.notify.Alert(ctx, "ontzi backup failed", fmt.Sprintf("Backup %s of %s failed: %v", b.ID, c.ID, err))
	default:
		exp := m.now().Add(m.cfg.Limits.BackupRetention.Duration)
		b.State, b.SizeBytes, b.ExpiresAt = store.BackupAvailable, size, &exp
		m.finishBackup(ctx, b, "backup_taken", map[string]any{"size_bytes": size})
		m.evictBackups(ctx)
	}
	return b.ID
}

func (m *Manager) finishBackup(ctx context.Context, b *store.Backup, kind string, detail map[string]any) {
	detail["backup_id"] = b.ID
	err := m.st.Tx(ctx, func(t *store.Tx) error {
		if err := t.UpdateBackup(b); err != nil {
			return err
		}
		return t.LogEvent(store.Event{SessionID: b.SessionID, ContainerID: b.ContainerID, Kind: kind, Detail: detail})
	})
	if err != nil {
		m.log.Error("backup: record result", "backup", b.ID, "err", err)
	}
}

// writeBackup mounts the disk read-only and streams tar+zstd of /work.
func (m *Manager) writeBackup(ctx context.Context, c *store.Container, backupID string) (int64, error) {
	loop, err := m.loopFor(ctx, c.ID)
	if err != nil {
		return 0, err
	}
	mnt := filepath.Join(m.containerDir(c.ID), "mnt")
	if err := m.rt.MountRO(ctx, loop, mnt); err != nil {
		return 0, fmt.Errorf("mount: %w", err)
	}
	defer func() {
		if err := m.rt.Unmount(ctx, mnt); err != nil {
			m.log.Error("backup: unmount", "container", c.ID, "err", err)
		}
	}()
	partial := m.backupPath(backupID) + ".partial"
	size, err := writeArchive(filepath.Join(mnt, "work"), partial, int64(m.cfg.Limits.BackupMaxGiB)<<30)
	if err != nil {
		os.Remove(partial)
		return 0, err
	}
	if err := os.Rename(partial, m.backupPath(backupID)); err != nil {
		os.Remove(partial)
		return 0, err
	}
	return size, nil
}

// writeArchive writes tar.zst of dir (a missing dir is an empty archive)
// to dst, failing with errOverLimit past limit compressed bytes.
func writeArchive(dir, dst string, limit int64) (int64, error) {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	cw := &countingWriter{w: f, limit: limit}
	zw, err := zstd.NewWriter(cw, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return 0, err
	}
	tw := tar.NewWriter(zw)
	walkErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == dir {
				return filepath.SkipAll
			}
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return nil // sockets and the like are skipped
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			src, err := os.Open(path)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, src)
			src.Close()
			return err
		}
		return nil
	})
	if walkErr != nil {
		return 0, walkErr
	}
	if err := tw.Close(); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	return cw.n, nil
}

// evictBackups deletes the oldest available backups while the total exceeds the pool.
func (m *Manager) evictBackups(ctx context.Context) {
	for {
		var victim *store.Backup
		err := m.st.Tx(ctx, func(t *store.Tx) error {
			total, err := t.AvailableBackupBytes()
			if err != nil || total <= int64(m.cfg.Limits.BackupPoolGiB)<<30 {
				return err
			}
			b, err := t.OldestAvailableBackup()
			if err != nil {
				return err
			}
			b.State = store.BackupEvicted
			if err := t.UpdateBackup(b); err != nil {
				return err
			}
			victim = b
			return t.LogEvent(store.Event{SessionID: b.SessionID, ContainerID: b.ContainerID, Kind: "backup_evicted", Detail: map[string]any{"backup_id": b.ID}})
		})
		if err != nil {
			m.log.Error("backup eviction", "err", err)
			return
		}
		if victim == nil {
			return
		}
		os.Remove(m.backupPath(victim.ID))
	}
}

// ExpireBackups marks available backups past expires_at expired.
func (m *Manager) ExpireBackups(ctx context.Context) error {
	rows, err := m.st.BackupsIn(ctx, store.BackupAvailable)
	if err != nil {
		return err
	}
	now := m.now()
	for _, b := range rows {
		if b.ExpiresAt == nil || now.Before(*b.ExpiresAt) {
			continue
		}
		b.State = store.BackupExpired
		if err := m.st.Tx(ctx, func(t *store.Tx) error {
			if err := t.UpdateBackup(b); err != nil {
				return err
			}
			return t.LogEvent(store.Event{SessionID: b.SessionID, ContainerID: b.ContainerID, Kind: "backup_expired", Detail: map[string]any{"backup_id": b.ID}})
		}); err != nil {
			return err
		}
		os.Remove(m.backupPath(b.ID))
	}
	return nil
}

// unpackBackup mounts the new disk and unpacks the backup into /work.
func (m *Manager) unpackBackup(ctx context.Context, id, loop string, b *store.Backup) error {
	mnt := filepath.Join(m.containerDir(id), "mnt")
	if err := m.rt.MountRW(ctx, loop, mnt); err != nil {
		return fmt.Errorf("mount: %w", err)
	}
	defer m.rt.Unmount(ctx, mnt)
	return extractArchive(m.backupPath(b.ID), filepath.Join(mnt, "work"))
}

// extractArchive unpacks a tar.zst into dir, refusing paths that escape it.
func extractArchive(src, dir string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return err
	}
	defer zr.Close()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(hdr.Name)
		mode := fs.FileMode(hdr.Mode) & fs.ModePerm
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, mode|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return err
			}
		default:
			continue
		}
		if err := root.Lchown(name, hdr.Uid, hdr.Gid); err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if hdr.Typeflag != tar.TypeSymlink {
			_ = root.Chtimes(name, hdr.ModTime, hdr.ModTime)
		}
	}
}

var _ = time.Second
