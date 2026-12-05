// SPDX-License-Identifier: AGPL-3.0-or-later

package lxc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"
)

// Moving selected files between an LXC server's container and a Wings-local
// scratch directory, so upstream's archive code (compress, decompress) can run
// unchanged on the scratch copy. Paths are confined to dataDir by containerPath.

// selectEntries resolves names relative to relDir, refusing any that leave it
// or name relDir itself. It returns the container directory and the names as
// tar arguments ("./name").
func selectEntries(relDir string, names []string) (string, []string, error) {
	dir, err := containerPath(relDir)
	if err != nil {
		return "", nil, err
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		p, err := containerPath(relDir + "/" + n)
		if err != nil {
			return "", nil, err
		}
		if !strings.HasPrefix(p, dir+"/") {
			return "", nil, ErrPathOutsideDataDir
		}
		out = append(out, "./"+strings.TrimPrefix(p, dir+"/"))
	}
	return dir, out, nil
}

// PullEntries copies the named entries of relDir (files or whole directories)
// from the container into localDir, keeping their names. Entries go through an
// os.Root, so a crafted stream can't write outside localDir.
func (e *Environment) PullEntries(ctx context.Context, localDir, relDir string, names []string) error {
	if e.ssh == nil {
		return fmt.Errorf("lxc: ssh channel not configured")
	}
	dir, entries, err := selectEntries(relDir, names)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	root, err := os.OpenRoot(localDir)
	if err != nil {
		return fmt.Errorf("lxc: open scratch dir: %w", err)
	}
	defer func() { _ = root.Close() }()
	return e.withRunning(ctx, func() error {
		pr, pw := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := extractTar(root, pr)
			_, _ = io.Copy(io.Discard, pr)
			done <- err
		}()
		stderr, execErr := e.ssh.ExecStream(e.vmid, nil, pw, append([]string{"tar", "-C", dir, "-cf", "-", "--"}, entries...)...)
		_ = pw.CloseWithError(execErr)
		extractErr := <-done
		if execErr != nil {
			if strings.Contains(stderr, "No such file") {
				return os.ErrNotExist
			}
			return fmt.Errorf("lxc: read container files: %w", execErr)
		}
		return extractErr
	})
}

// PushTree copies the contents of localDir into relDir in the container,
// overwriting files of the same name, and hands what it wrote to the
// container user.
func (e *Environment) PushTree(ctx context.Context, localDir, relDir string) error {
	if e.ssh == nil {
		return fmt.Errorf("lxc: ssh channel not configured")
	}
	dir, err := containerPath(relDir)
	if err != nil {
		return err
	}
	return e.withRunning(ctx, func() error {
		if out, err := e.ssh.PctExec(e.vmid, "mkdir", "-p", "--", dir); err != nil {
			return fmt.Errorf("mkdir %s: %w\n%s", dir, err, out)
		}
		// List what goes in, so only those entries are chowned afterwards.
		top, err := os.ReadDir(localDir)
		if err != nil {
			return err
		}
		pr, pw := io.Pipe()
		go func() { _ = pw.CloseWithError(writeTar(localDir, pw)) }()
		_, err = e.ssh.ExecStream(e.vmid, pr, io.Discard, "tar", "-C", dir, "-xf", "-")
		_ = pr.CloseWithError(err)
		if err != nil {
			return fmt.Errorf("lxc: write container files: %w", err)
		}
		if len(top) == 0 {
			return nil
		}
		args := []string{"chown", "-R", "-h", containerUser + ":" + containerUser, "--"}
		for _, d := range top {
			args = append(args, path.Join(dir, d.Name()))
		}
		if out, err := e.ssh.PctExec(e.vmid, args...); err != nil {
			return fmt.Errorf("lxc: chown written files: %w\n%s", err, out)
		}
		return nil
	})
}

// PushNewFile copies the local file into relDir under base, or under the
// first free " copy" name if base is taken there, and returns the name used.
// It never overwrites.
func (e *Environment) PushNewFile(ctx context.Context, localFile, relDir, base string) (string, error) {
	if e.ssh == nil {
		return "", fmt.Errorf("lxc: ssh channel not configured")
	}
	dir, err := containerPath(relDir)
	if err != nil {
		return "", err
	}
	if base == "" || base != path.Base(base) || base == "." || base == ".." {
		return "", ErrPathOutsideDataDir
	}
	var name string
	err = e.withRunning(ctx, func() error {
		var buf bytes.Buffer
		if stderr, err := e.ssh.ExecStream(e.vmid, nil, &buf,
			"find", dir, "-mindepth", "1", "-maxdepth", "1", "-printf", "%f\\n"); err != nil {
			if strings.Contains(stderr, "No such file") {
				return os.ErrNotExist
			}
			return fmt.Errorf("list %s: %w\n%s", dir, err, stderr)
		}
		taken := make(map[string]bool)
		for _, n := range strings.Split(buf.String(), "\n") {
			if n != "" {
				taken[n] = true
			}
		}
		name = base
		if taken[name] {
			name = copyName(base, func(n string) bool { return taken[n] }, time.Now())
		}
		dst := path.Join(dir, name)
		f, err := os.Open(localFile)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		// tee writes stdin to the file; it exists in GNU coreutils and busybox.
		if _, err := e.ssh.PctExec(e.vmid, "test", "!", "-e", dst); err != nil {
			return os.ErrExist
		}
		if stderr, err := e.ssh.ExecStream(e.vmid, f, io.Discard, "tee", "--", dst); err != nil {
			return fmt.Errorf("lxc: write %s: %w\n%s", dst, err, stderr)
		}
		return e.chownToContainerUser(dst)
	})
	return name, err
}

// WriteContainerStream writes r to relPath in the container, replacing any
// file there, creating parent directories, and hands it to the container
// user. Unlike WriteContainerFile it streams, so it suits large files; the
// caller bounds the size.
func (e *Environment) WriteContainerStream(ctx context.Context, relPath string, r io.Reader) error {
	if e.ssh == nil {
		return fmt.Errorf("lxc: ssh channel not configured")
	}
	p, err := containerPath(relPath)
	if err != nil {
		return err
	}
	if p == dataDir {
		return ErrPathOutsideDataDir
	}
	return e.withRunning(ctx, func() error {
		if dir := path.Dir(p); dir != dataDir {
			if out, err := e.ssh.PctExec(e.vmid, "mkdir", "-p", "--", dir); err != nil {
				return fmt.Errorf("mkdir %s: %w\n%s", dir, err, out)
			}
		}
		if stderr, err := e.ssh.ExecStream(e.vmid, r, io.Discard, "tee", "--", p); err != nil {
			return fmt.Errorf("lxc: write %s: %w\n%s", p, err, stderr)
		}
		return e.chownToContainerUser(p)
	})
}
