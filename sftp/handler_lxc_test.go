// SPDX-License-Identifier: AGPL-3.0-or-later

package sftp

import "testing"

func TestLXCCleanPath(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":                 "/",
		".":                "/",
		"/":                "/",
		"world/level.dat":  "/world/level.dat",
		"/world/../eula":   "/eula",
		"../../etc/passwd": "/etc/passwd",
		"/a//b/":           "/a/b",
	}
	for in, want := range cases {
		if got := cleanPath(in); got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLXCRootInfo(t *testing.T) {
	t.Parallel()
	var r rootInfo
	if !r.IsDir() || !r.Mode().IsDir() || r.Name() != "/" {
		t.Errorf("rootInfo = %v %v %q", r.IsDir(), r.Mode(), r.Name())
	}
}
