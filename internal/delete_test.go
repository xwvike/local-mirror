package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"local-mirror/config"
	"local-mirror/internal/tree"
)

func setupDeleteRoot(t *testing.T, ignores []string) string {
	t.Helper()
	root, savedRoot := t.TempDir(), config.StartPath
	savedIgnore, savedDelete, savedMode := config.IgnoreFileList, config.AllowDelete, config.Mode
	config.StartPath = root
	config.IgnoreFileList = append([]string{".local-mirror"}, ignores...)
	enabled, mode := true, "mirror"
	config.AllowDelete, config.Mode = &enabled, &mode
	t.Cleanup(func() {
		config.StartPath, config.IgnoreFileList = savedRoot, savedIgnore
		config.AllowDelete, config.Mode = savedDelete, savedMode
	})
	tree.InitDB()
	t.Cleanup(func() { tree.DB.Close() })
	return root
}

func writeDeleteFixture(t *testing.T, root, rel string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("local content"), 0644); err != nil {
		t.Fatal(err)
	}
}

// 忽略规则保护被忽略的路径本身；非忽略父目录被删除时应整棵移除。
func TestDeleteParentRemovesIgnoredDescendants(t *testing.T) {
	for _, sourceOnly := range []bool{false, true} {
		name := "client-ignore"
		if sourceOnly {
			name = "source-ignore"
		}
		t.Run(name, func(t *testing.T) {
			var client, source []string
			if sourceOnly {
				source = []string{"node_modules"}
			} else {
				client = []string{"node_modules"}
			}
			root := setupDeleteRoot(t, client)
			writeDeleteFixture(t, root, "web/node_modules/local.txt")
			writeDeleteFixture(t, root, "web/tracked.txt")
			if err := tree.BuildFileTree(root); err != nil {
				t.Fatal(err)
			}
			diffs := filterIgnoredDiffs([]DiffResult{{Path: "web", Action: "delete", IsDir: true}}, source)
			var b tree.Batch
			for _, d := range diffs {
				if err := processDiffItem(d, nil, &b, nil); err != nil {
					t.Fatal(err)
				}
			}
			b.Commit()
			if _, err := os.Stat(filepath.Join(root, "web")); !os.IsNotExist(err) {
				t.Fatalf("deleted parent must be fully removed: %v", err)
			}
			for _, rel := range []string{"web", "web/tracked.txt", "web/node_modules/local.txt"} {
				if exists, err := tree.HasPath(filepath.FromSlash(rel)); err != nil || exists {
					t.Fatalf("deleted path remains indexed: %s exists=%v err=%v", rel, exists, err)
				}
			}
		})
	}
}

func TestRetypeReplacesDirectoryContainingIgnoredFiles(t *testing.T) {
	root := setupDeleteRoot(t, []string{"node_modules"})
	writeDeleteFixture(t, root, "x/node_modules/local.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	var b tree.Batch
	var q fileQueue
	err := processDiffItem(DiffResult{Path: "x", Action: "retype", Hash: "upstream-hash"}, nil, &b, &q)
	if !errors.Is(err, errQueued) || len(q) != 1 {
		t.Fatalf("replacement should be downloaded: queue=%+v err=%v", q, err)
	}
	b.Commit()
	if _, err := os.Stat(filepath.Join(root, "x")); !os.IsNotExist(err) {
		t.Fatalf("old subtree must be removed: %v", err)
	}
}

func TestRetypePreservesUnreadableReplacement(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "x/old.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	var b tree.Batch
	if err := processDiffItem(DiffResult{Path: "x", Action: "retype"}, nil, &b, nil); err != nil {
		t.Fatal(err)
	}
	b.Commit()
	if _, err := os.Stat(filepath.Join(root, "x", "old.txt")); err != nil {
		t.Fatalf("unreadable replacement must leave old copy intact: %v", err)
	}
	if n, err := tree.GetNodeByPath("x"); err != nil || !n.IsDir {
		t.Fatalf("old directory index lost: node=%+v err=%v", n, err)
	}
}
