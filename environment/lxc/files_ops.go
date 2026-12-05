// SPDX-License-Identifier: AGPL-3.0-or-later

package lxc

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// More file-manager operations for LXC servers: chmod and copy. Like the rest of
// files.go they run over the scoped node channel and every path is confined to
// dataDir by containerPath.

// Chmod sets the permission bits of files and directories under the data dir.
// Symlinks are skipped rather than followed (chmod follows a link named on its
// command line, and the link could point anywhere in the container), and a
// missing path is not an error, matching the Docker backend's handler.
func (e *Environment) Chmod(ctx context.Context, mode fs.FileMode, relPaths ...string) error {
	targets := make([]string, 0, len(relPaths))
	for _, rp := range relPaths {
		p, err := containerPath(rp)
		if err != nil {
			return err
		}
		targets = append(targets, p)
	}
	if len(targets) == 0 {
		return nil
	}
	m := chmodArg(mode)
	return e.withRunning(ctx, func() error {
		for _, p := range targets {
			// find prints nothing and fails for a missing path; -type l excludes links.
			out, err := e.ssh.PctExec(e.vmid, "find", p, "-maxdepth", "0", "!", "-type", "l", "-exec", "chmod", m, "{}", "+")
			if err != nil {
				if strings.Contains(out, "No such file") {
					continue
				}
				return fmt.Errorf("chmod %s: %w\n%s", p, err, out)
			}
		}
		return nil
	})
}

// chmodArg renders the permission bits (plus setuid/setgid/sticky) as the octal
// argument chmod takes.
func chmodArg(mode fs.FileMode) string {
	m := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		m |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		m |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		m |= 0o1000
	}
	return fmt.Sprintf("%04o", m)
}

// Copy duplicates a regular file next to itself as "name copy.ext", "name copy
// 1.ext" and so on, the names the Docker backend picks. Anything but a regular
// file reports os.ErrNotExist, as upstream does. The copy keeps the source's
// mode and is owned by the container user.
func (e *Environment) Copy(ctx context.Context, relPath string) error {
	src, err := containerPath(relPath)
	if err != nil {
		return err
	}
	if src == dataDir {
		return os.ErrNotExist
	}
	return e.withRunning(ctx, func() error {
		kind, err := e.ssh.PctExec(e.vmid, "stat", "-c", "%F", "--", src)
		if err != nil {
			if strings.Contains(kind, "No such file") {
				return os.ErrNotExist
			}
			return fmt.Errorf("stat %s: %w\n%s", src, err, kind)
		}
		if !strings.Contains(strings.TrimSpace(kind), "regular") {
			return os.ErrNotExist
		}
		dir := path.Dir(src)
		var buf bytes.Buffer
		if stderr, err := e.ssh.ExecStream(e.vmid, nil, &buf,
			"find", dir, "-mindepth", "1", "-maxdepth", "1", "-printf", "%f\\n"); err != nil {
			return fmt.Errorf("list %s: %w\n%s", dir, err, stderr)
		}
		taken := make(map[string]bool)
		for _, n := range strings.Split(buf.String(), "\n") {
			if n != "" {
				taken[n] = true
			}
		}
		dst := path.Join(dir, copyName(path.Base(src), func(n string) bool { return taken[n] }, time.Now()))
		// -n never overwrites, so a name that appeared since the listing is left alone.
		if out, err := e.ssh.PctExec(e.vmid, "cp", "-n", "-p", "--", src, dst); err != nil {
			return fmt.Errorf("cp %s: %w\n%s", src, err, out)
		}
		return e.chownToContainerUser(dst)
	})
}

// copyName picks the name for a copy of base, following upstream's
// findCopySuffix: " copy", then " copy 1" to " copy 48", then a timestamp.
// A ".tar" before the last extension stays with the extension.
func copyName(base string, taken func(string) bool, now time.Time) string {
	ext := path.Ext(base)
	name := strings.TrimSuffix(base, ext)
	if strings.HasSuffix(name, ".tar") {
		ext = ".tar" + ext
		name = strings.TrimSuffix(name, ".tar")
	}
	for i := 1; i < 50; i++ {
		suffix := " copy"
		if i > 1 {
			suffix = " copy " + strconv.Itoa(i-1)
		}
		if n := name + suffix + ext; !taken(n) {
			return n
		}
	}
	return name + " copy." + now.Format(time.RFC3339) + ext
}
