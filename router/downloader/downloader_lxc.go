// SPDX-License-Identifier: AGPL-3.0-or-later

package downloader

import (
	"context"
	"io"

	"github.com/pelican/wings/environment/lxc"
)

// writeFile saves a downloaded file into the server: into its container for
// an LXC server, into the Wings-local server directory otherwise.
func (dl *Download) writeFile(ctx context.Context, p string, r io.Reader, size int64) error {
	if env, ok := dl.server.Environment.(*lxc.Environment); ok {
		return dl.server.LXCWriteFile(ctx, env, p, r, size)
	}
	return dl.server.Filesystem().Write(p, r, size, 0o644)
}
