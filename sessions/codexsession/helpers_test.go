package codexsession

import (
	"path/filepath"
	"testing"

	"github.com/danhper/indexed-sessions/sessions/codextranscript"
	collectcodex "github.com/danhper/indexed-sessions/sessions/collector/codex"
)

func fixtureTree(t *testing.T) *codextranscript.Tree {
	t.Helper()
	return storeTree(t, filepath.Join("..", "codextranscript", "testdata", "store"))
}

func storeTree(t *testing.T, store string) *codextranscript.Tree {
	t.Helper()
	index, _, err := collectcodex.ScanStore(store)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range index {
		if entry.Class == codextranscript.ThreadRoot {
			files, err := collectcodex.Find(index, entry)
			if err != nil {
				t.Fatal(err)
			}
			tree, err := codextranscript.DecodeLocalFiles(files)
			if err != nil {
				t.Fatal(err)
			}
			return tree
		}
	}
	t.Fatal("fixture has no root")
	return nil
}
