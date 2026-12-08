// SPDX-License-Identifier: AGPL-3.0-or-later

package sftp

import (
	"io"
	"io/fs"
	"os"
	"path"
	"sync"
	"time"

	"emperror.dev/errors"
	"github.com/pkg/sftp"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment/lxc"
	"github.com/pelican/wings/server"
)

// SFTP for LXC servers. Their files live in the container, so each request is
// served over the scoped node channel instead of from the Wings-local server
// directory. Permission, denylist, read-only and open-file checks are the
// upstream Handler's. Reads and writes are staged in a scratch file under
// system.tmp_directory: a read pulls the file out first, a write is pushed
// into the container when the client closes it. Symlinks are not supported.

type lxcHandler struct {
	*Handler
	env *lxc.Environment
}

func (h lxcHandler) handlers() sftp.Handlers {
	return sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h}
}

// cleanPath turns an SFTP path into a path relative to the server root.
func cleanPath(p string) string {
	return path.Clean("/" + p)
}

// lxcScratchDir makes a scratch directory for one file transfer.
func lxcScratchDir(serverID string) (string, error) {
	base := config.Get().System.TmpDirectory
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(base, "lxc-sftp-"+serverID+"-")
}

// stat finds p by listing its parent directory in the container.
func (h lxcHandler) stat(p string) (os.FileInfo, error) {
	p = cleanPath(p)
	if p == "/" {
		return rootInfo{}, nil
	}
	entries, err := h.env.ListDirectory(h.server.Context(), path.Dir(p))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name() == path.Base(p) {
			return e, nil
		}
	}
	return nil, os.ErrNotExist
}

// sftpErr maps a container error to the SFTP status the upstream handler uses.
func (h lxcHandler) sftpErr(err error, what, p string) error {
	if errors.Is(err, os.ErrNotExist) {
		return sftp.ErrSSHFxNoSuchFile
	}
	h.logger.WithField("source", p).WithField("error", err).Error("lxc sftp: " + what)
	return sftp.ErrSSHFxFailure
}

func (h lxcHandler) Fileread(request *sftp.Request) (io.ReaderAt, error) {
	if !h.can(PermissionFileReadContent) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	if err := h.fs.IsIgnored(request.Filepath); err != nil {
		return nil, err
	}
	p := cleanPath(request.Filepath)
	st, err := h.stat(p)
	if err != nil {
		return nil, h.sftpErr(err, "stat for read", p)
	}
	if !st.Mode().IsRegular() {
		return nil, sftp.ErrSSHFxFailure
	}
	slot := h.openFile()
	if slot == nil {
		return nil, sftp.ErrSSHFxFailure
	}
	dir, err := lxcScratchDir(h.server.ID())
	if err != nil {
		slot.close()
		return nil, h.sftpErr(err, "scratch dir", p)
	}
	if err := h.env.PullEntries(h.server.Context(), dir, path.Dir(p), []string{path.Base(p)}); err != nil {
		_ = os.RemoveAll(dir)
		slot.close()
		return nil, h.sftpErr(err, "read file", p)
	}
	f, err := os.Open(path.Join(dir, path.Base(p)))
	if err != nil {
		_ = os.RemoveAll(dir)
		slot.close()
		return nil, h.sftpErr(err, "open staged file", p)
	}
	return readerAt{ReaderAt: &stagedFile{File: f, dir: dir}, slot: slot}, nil
}

func (h lxcHandler) Filewrite(request *sftp.Request) (io.WriterAt, error) {
	if h.ro {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	if err := h.fs.IsIgnored(request.Filepath); err != nil {
		return nil, err
	}
	p := cleanPath(request.Filepath)
	if p == "/" {
		return nil, sftp.ErrSSHFxFailure
	}
	permission := PermissionFileUpdate
	exists := true
	if st, err := h.stat(p); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, h.sftpErr(err, "stat for write", p)
		}
		permission = PermissionFileCreate
		exists = false
	} else if st.IsDir() {
		return nil, sftp.ErrSSHFxFailure
	}
	if !h.can(permission) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	slot := h.openFile()
	if slot == nil {
		return nil, sftp.ErrSSHFxFailure
	}
	dir, err := lxcScratchDir(h.server.ID())
	if err != nil {
		slot.close()
		return nil, h.sftpErr(err, "scratch dir", p)
	}
	// As upstream's Filewrite, the file is only truncated when the client asks:
	// a client resuming an upload opens it without SSH_FXF_TRUNC and writes the
	// rest, so the staged copy starts from the file in the container.
	staged := "staged"
	if exists && !request.Pflags().Trunc {
		if err := h.env.PullEntries(h.server.Context(), dir, path.Dir(p), []string{path.Base(p)}); err != nil {
			_ = os.RemoveAll(dir)
			slot.close()
			return nil, h.sftpErr(err, "read file for write", p)
		}
		staged = path.Base(p)
	}
	f, err := os.OpenFile(path.Join(dir, staged), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		slot.close()
		return nil, h.sftpErr(err, "create staged file", p)
	}
	event := server.ActivitySftpWrite
	if permission == PermissionFileCreate {
		event = server.ActivitySftpCreate
	}
	h.events.MustLog(event, FileAction{Entity: request.Filepath})
	w := &lxcWriter{stagedFile: stagedFile{File: f, dir: dir}, h: h, path: p, limit: h.server.DiskSpace()}
	return quotaWriterAt{WriterAt: w, server: h.server, slot: slot}, nil
}

func (h lxcHandler) Filecmd(request *sftp.Request) error {
	if h.ro {
		return sftp.ErrSSHFxOpUnsupported
	}
	check := h.fs.IsIgnored
	if request.Method == "Rename" || request.Method == "Rmdir" || request.Method == "Remove" {
		check = h.fs.IsIgnoredNoFollow
	}
	if err := check(request.Filepath); err != nil {
		return err
	}
	if request.Target != "" {
		if err := check(request.Target); err != nil {
			return err
		}
	}
	ctx := h.server.Context()
	p := cleanPath(request.Filepath)
	switch request.Method {
	case "Setstat":
		if !h.can(PermissionFileUpdate) {
			return sftp.ErrSSHFxPermissionDenied
		}
		mode, err := setstatMode(request)
		if err != nil {
			return err
		}
		if _, err := h.stat(p); err != nil {
			return h.sftpErr(err, "setstat", p)
		}
		// As upstream, only the attributes the client sent are applied, so a
		// request that sets only the times leaves the mode alone. The times
		// themselves are not applied in the container.
		if request.AttrFlags().Permissions {
			if err := h.env.Chmod(ctx, mode, p); err != nil {
				return h.sftpErr(err, "setstat", p)
			}
		}
	case "Rename":
		if !h.can(PermissionFileUpdate) {
			return sftp.ErrSSHFxPermissionDenied
		}
		if err := h.env.Rename(ctx, p, cleanPath(request.Target)); err != nil {
			return h.sftpErr(err, "rename", p)
		}
		h.events.MustLog(server.ActivitySftpRename, FileAction{Entity: request.Filepath, Target: request.Target})
	case "Rmdir", "Remove":
		if !h.can(PermissionFileDelete) {
			return sftp.ErrSSHFxPermissionDenied
		}
		if _, err := h.stat(p); err != nil {
			return h.sftpErr(err, "remove", p)
		}
		// As the file manager does: with a denylist, a directory is refused
		// rather than removed with denylisted files inside.
		if err := h.env.Delete(ctx, len(h.server.Config().Egg.FileDenylist) == 0, p); err != nil {
			return h.sftpErr(err, "remove", p)
		}
		h.events.MustLog(server.ActivitySftpDelete, FileAction{Entity: request.Filepath})
	case "Mkdir":
		if !h.can(PermissionFileCreate) {
			return sftp.ErrSSHFxPermissionDenied
		}
		if err := h.env.CreateDirectory(ctx, p); err != nil {
			return h.sftpErr(err, "mkdir", p)
		}
		h.events.MustLog(server.ActivitySftpCreateDirectory, FileAction{Entity: request.Filepath})
	default:
		// Symlink included: links are not created in LXC containers over SFTP.
		return sftp.ErrSSHFxOpUnsupported
	}
	return sftp.ErrSSHFxOk
}

func (h lxcHandler) Filelist(request *sftp.Request) (sftp.ListerAt, error) {
	if !h.can(PermissionFileRead) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	p := cleanPath(request.Filepath)
	switch request.Method {
	case "List":
		entries, err := h.env.ListDirectory(h.server.Context(), p)
		if err != nil {
			return nil, h.sftpErr(err, "list", p)
		}
		files := make([]os.FileInfo, 0, len(entries))
		for _, e := range entries {
			files = append(files, e)
		}
		return ListerAt(files), nil
	case "Stat":
		st, err := h.stat(p)
		if err != nil {
			return nil, h.sftpErr(err, "stat", p)
		}
		return ListerAt([]os.FileInfo{st}), nil
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

// stagedFile is a scratch file whose directory is removed when it is closed.
type stagedFile struct {
	*os.File
	dir string
}

func (s *stagedFile) Close() error {
	err := s.File.Close()
	_ = os.RemoveAll(s.dir)
	return err
}

// lxcWriter stages an upload and pushes it into the container on Close.
type lxcWriter struct {
	stagedFile
	h     lxcHandler
	path  string
	limit int64
	once  sync.Once
	err   error
}

func (w *lxcWriter) WriteAt(p []byte, off int64) (int, error) {
	if w.limit > 0 && off+int64(len(p)) > w.limit {
		return 0, ErrSSHQuotaExceeded
	}
	return w.File.WriteAt(p, off)
}

func (w *lxcWriter) Close() error {
	w.once.Do(func() {
		defer func() { _ = w.stagedFile.Close() }()
		if _, err := w.File.Seek(0, io.SeekStart); err != nil {
			w.err = err
			return
		}
		if err := w.h.env.WriteContainerStream(w.h.server.Context(), w.path, w.File); err != nil {
			w.err = w.h.sftpErr(err, "write file", w.path)
		}
	})
	return w.err
}

// rootInfo describes the server root, which a listing can't stat by name.
type rootInfo struct{}

func (rootInfo) Name() string       { return "/" }
func (rootInfo) Size() int64        { return 0 }
func (rootInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (rootInfo) ModTime() time.Time { return time.Time{} }
func (rootInfo) IsDir() bool        { return true }
func (rootInfo) Sys() any           { return nil }
