package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func toStrings(rs [][]rune) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = string(r)
	}
	return out
}

func TestPathCompleter(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{
		filepath.Join(home, "Dropbox", "isess"),
		filepath.Join(home, "Documents"),
		filepath.Join(home, ".claude"),
		filepath.Join(home, ".claude.personal"),
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-cli"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Regular files: .txt should be ignored; .vscdb included only when fileExts allows it.
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state.vscdb"), []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink to directory should complete with trailing slash.
	if err := os.Symlink(filepath.Join(home, "Dropbox"), filepath.Join(home, "CloudLink")); err != nil {
		t.Fatal(err)
	}

	dirOnly := &pathCompleter{home: home}
	sourceComp := &pathCompleter{home: home, fileExts: []string{".vscdb"}, commaList: true}

	// "~" completes to "/".
	got, off := dirOnly.Do([]rune("~"), 1)
	if off != 1 || !reflect.DeepEqual(toStrings(got), []string{"/"}) {
		t.Fatalf("Do(~) = %v, %d", toStrings(got), off)
	}

	// "~/" lists visible dirs (including symlink-to-dir) and excludes dotfiles & regular files.
	got, off = dirOnly.Do([]rune("~/"), 2)
	if off != 0 || !reflect.DeepEqual(toStrings(got), []string{"CloudLink/", "Documents/", "Dropbox/"}) {
		t.Fatalf("Do(~/) = %v, %d", toStrings(got), off)
	}

	// "~/.cl" matches dotfiles when basePrefix starts with ".".
	got, off = dirOnly.Do([]rune("~/.cl"), 5)
	if off != 3 || !reflect.DeepEqual(toStrings(got), []string{"aude/", "aude.personal/"}) {
		t.Fatalf("Do(~/.cl) = %v, %d", toStrings(got), off)
	}

	// Source completer includes .vscdb files.
	got, off = sourceComp.Do([]rune("~/st"), 4)
	if off != 2 || !reflect.DeepEqual(toStrings(got), []string{"ate.vscdb"}) {
		t.Fatalf("Do(~/st) = %v, %d", toStrings(got), off)
	}

	// Comma-separated completion completes the path after the last comma.
	line := "~/.gemini/antigravity, ~/.gemini/ant"
	got, off = sourceComp.Do([]rune(line), len([]rune(line)))
	if off != 3 || !reflect.DeepEqual(toStrings(got), []string{"igravity/", "igravity-cli/"}) {
		t.Fatalf("Do(comma list) = %v, %d", toStrings(got), off)
	}
}

func TestWordCompleter(t *testing.T) {
	wc := &wordCompleter{words: []string{"claude", "codex", "cursor", "antigravity"}}
	got, off := wc.Do([]rune("c"), 1)
	if off != 1 || !reflect.DeepEqual(toStrings(got), []string{"laude", "odex", "ursor"}) {
		t.Fatalf("Do(c) = %v, %d", toStrings(got), off)
	}
	got, off = wc.Do([]rune("co"), 2)
	if off != 2 || !reflect.DeepEqual(toStrings(got), []string{"dex"}) {
		t.Fatalf("Do(co) = %v, %d", toStrings(got), off)
	}
}
