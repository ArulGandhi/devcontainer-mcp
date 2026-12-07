package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStore(t *testing.T) {
	s, err := Open(t.TempDir(), Options{MinFree: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "../x", "a/../b", "a/.hidden", ".a/b", "a//b", `a\b`, "x y/!", strings.Repeat("a/", 13) + "z"} {
		if _, _, err := Clean(bad); err == nil {
			t.Errorf("Clean(%q) accepted", bad)
		}
	}
	if _, err := s.Put("rep/a/b.txt", strings.NewReader("hi"), 2, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put("rep/a/b.txt", strings.NewReader("x"), 1, ""); !errors.Is(err, ErrExists) {
		t.Fatalf("overwrite: %v", err)
	}
	if _, err := s.Put("rep/c.txt", strings.NewReader("abc"), 5, ""); err == nil {
		t.Fatal("short body accepted")
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "rep", "c.txt")); err == nil {
		t.Fatal("failed upload left a file")
	}
	// A symlink out of the store is refused.
	os.Symlink("/etc", filepath.Join(s.Root(), "rep", "etc"))
	if _, _, err := s.Open("rep/etc/hostname"); err == nil {
		t.Fatal("followed a symlink out")
	}
	if _, err := s.Put("rep/etc/x", strings.NewReader("x"), 1, ""); err == nil {
		t.Fatal("wrote through a symlink out")
	}
	got, err := s.Copy("rep/a", "other/a2")
	if err != nil || len(got) != 1 || got[0].Path != "other/a2/b.txt" {
		t.Fatalf("copy: %+v %v", got, err)
	}
	if err := s.Delete("other/a2/b.txt"); err != nil {
		t.Fatal(err)
	}
	ls, _ := s.List("other", true)
	for _, e := range ls {
		if !e.Dir {
			t.Fatalf("deleted file still listed: %+v", ls)
		}
	}
	s.Log("rep", LogEntry{Who: "claude/x", Action: "put", Paths: []string{"rep/a/b.txt"}, Note: "first draft"})
	s.Log("rep", LogEntry{Who: "codex", Action: "note", Note: "reviewed"})
	if l, _ := s.ReadLog("rep", 10, "draft"); len(l) != 1 {
		t.Fatalf("log query: %+v", l)
	}
	if l, _ := s.ReadLog("", 10, ""); len(l) != 2 || l[0]["project"] != "rep" {
		t.Fatalf("global log: %+v", l)
	}
	if f, _ := s.Find("a b.txt", 10); len(f) != 1 {
		t.Fatalf("find: %+v", f)
	}
}
