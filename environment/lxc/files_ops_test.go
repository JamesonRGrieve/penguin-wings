// SPDX-License-Identifier: AGPL-3.0-or-later

package lxc

import (
	"io/fs"
	"testing"
	"time"
)

func TestChmodArg(t *testing.T) {
	t.Parallel()
	cases := map[fs.FileMode]string{
		0o644:                 "0644",
		0o755:                 "0755",
		0o600 | fs.ModeSetuid: "4600",
		0o775 | fs.ModeSetgid: "2775",
		0o777 | fs.ModeSticky: "1777",
		0o640 | fs.ModeDir:    "0640",
	}
	for in, want := range cases {
		if got := chmodArg(in); got != want {
			t.Errorf("chmodArg(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestCopyName(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	none := func(string) bool { return false }
	if got := copyName("server.properties", none, now); got != "server copy.properties" {
		t.Errorf("first copy = %q", got)
	}
	if got := copyName("world.tar.gz", none, now); got != "world copy.tar.gz" {
		t.Errorf("tar.gz copy = %q", got)
	}
	if got := copyName("README", none, now); got != "README copy" {
		t.Errorf("no extension = %q", got)
	}
	taken := map[string]bool{"a copy.txt": true, "a copy 1.txt": true}
	if got := copyName("a.txt", func(n string) bool { return taken[n] }, now); got != "a copy 2.txt" {
		t.Errorf("third copy = %q", got)
	}
	all := func(string) bool { return true }
	if got := copyName("a.txt", all, now); got != "a copy.2026-12-05T13:00:00Z.txt" {
		t.Errorf("exhausted = %q", got)
	}
}

func TestSelectEntries(t *testing.T) {
	t.Parallel()
	dir, got, err := selectEntries("/world", []string{"region", "level.dat", "a/b"})
	if err != nil {
		t.Fatal(err)
	}
	if dir != dataDir+"/world" {
		t.Errorf("dir = %q", dir)
	}
	want := []string{"./region", "./level.dat", "./a/b"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %q, want %q", i, got[i], want[i])
		}
	}
	if _, got, err := selectEntries("", []string{"eula.txt"}); err != nil || got[0] != "./eula.txt" {
		t.Errorf("root entry = %v, %v", got, err)
	}
	for _, bad := range [][2]string{
		{"/world", "../server.properties"},
		{"/world", "."},
		{"/world", ""},
		{"/", "../../etc/passwd"},
		{"../..", "etc"},
	} {
		if _, _, err := selectEntries(bad[0], []string{bad[1]}); err == nil {
			t.Errorf("selectEntries(%q, %q) allowed", bad[0], bad[1])
		}
	}
}
