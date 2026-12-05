// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"io"
	"os"
	"path"

	"emperror.dev/errors"

	"github.com/pelican/wings/config"
	"github.com/pelican/wings/environment/lxc"
	"github.com/pelican/wings/server/filesystem"
)

// Compress and decompress for LXC servers. The files live in the container, so
// the selected entries are copied into a per-operation scratch directory, the
// unchanged upstream archive code runs on a Filesystem rooted there (with the
// server's disk limit and denylist), and the result is copied back. The scratch
// directory is removed afterwards.

// lxcScratch makes a scratch Filesystem for one operation and returns a
// cleanup func that removes it.
func (s *Server) lxcScratch() (*filesystem.Filesystem, func(), error) {
	base := config.Get().System.TmpDirectory
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, nil, errors.WrapIf(err, "server/lxc: make scratch base")
	}
	dir, err := os.MkdirTemp(base, "lxc-files-"+s.ID()+"-")
	if err != nil {
		return nil, nil, errors.WrapIf(err, "server/lxc: make scratch dir")
	}
	cleanup := func() {
		if err := os.RemoveAll(dir); err != nil {
			s.Log().WithField("error", err).Warn("failed to remove lxc scratch directory")
		}
	}
	fs, err := filesystem.New(dir, s.DiskSpace(), s.Config().Egg.FileDenylist)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return fs, cleanup, nil
}

// LXCCompressFiles archives the named entries of root inside the container and
// returns the archive's info and mimetype, as Filesystem.CompressFiles does.
func (s *Server) LXCCompressFiles(ctx context.Context, env *lxc.Environment, root, name string, files []string, extension string) (os.FileInfo, string, error) {
	scratch, cleanup, err := s.lxcScratch()
	if err != nil {
		return nil, "", err
	}
	defer cleanup()
	if err := env.PullEntries(ctx, scratch.Path(), root, files); err != nil {
		return nil, "", err
	}
	st, mimetype, err := scratch.CompressFiles(ctx, "/", name, files, extension)
	if err != nil {
		return nil, "", err
	}
	final, err := env.PushNewFile(ctx, path.Join(scratch.Path(), st.Name()), root, st.Name())
	if err != nil {
		return nil, "", err
	}
	return renamedInfo{FileInfo: st, name: final}, mimetype, nil
}

// LXCDecompressFile unpacks the archive root/file inside the container into
// the archive's directory, as Filesystem.DecompressFile does, refusing first
// if it would not fit. The space check sees only the scratch copy, not the
// rest of the server's files; the container's own disk size is the hard limit.
func (s *Server) LXCDecompressFile(ctx context.Context, env *lxc.Environment, root, file string) error {
	scratch, cleanup, err := s.lxcScratch()
	if err != nil {
		return err
	}
	defer cleanup()
	archive := path.Clean("/" + path.Join(root, file))
	dir, base := path.Dir(archive), path.Base(archive)
	if err := env.PullEntries(ctx, scratch.Path(), dir, []string{base}); err != nil {
		return err
	}
	if err := scratch.SpaceAvailableForDecompression(ctx, "/", base); err != nil {
		return err
	}
	if err := scratch.DecompressFile(ctx, "/", base); err != nil {
		return err
	}
	// Only the extracted files go back, not the copy of the archive.
	if err := os.Remove(path.Join(scratch.Path(), base)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return env.PushTree(ctx, scratch.Path(), dir)
}

// LXCWriteFile writes r to p inside the container, replacing any file there.
// The data is staged in a scratch directory first, through upstream's
// quota-checked Write with the server's disk limit, so an oversized download
// fails before anything reaches the container and the container's file lock
// is held only for the copy in.
func (s *Server) LXCWriteFile(ctx context.Context, env *lxc.Environment, p string, r io.Reader, size int64) error {
	scratch, cleanup, err := s.lxcScratch()
	if err != nil {
		return err
	}
	defer cleanup()
	const staged = "staged"
	if err := scratch.Write(staged, r, size, 0o644); err != nil {
		return err
	}
	f, err := os.Open(path.Join(scratch.Path(), staged))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return env.WriteContainerStream(ctx, p, f)
}

// renamedInfo reports the name the archive got in the container.
type renamedInfo struct {
	os.FileInfo
	name string
}

func (r renamedInfo) Name() string { return r.name }
