package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"local-mirror/internal/tree"
)

// 同尺寸篡改（新 mtime、内容不对）+ 上游 chmod：磁盘与本地缓存对不上，不能只改
// 权限就记为已同步——那会把被篡改的内容与 mtime 绑定上游哈希、洗白成本地已同步。
// 必须回落重新下载，内容与权限一并纠正
func TestChmodRedownloadsTamperedFile(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "f") // "local content"，13 字节
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	// 同尺寸篡改：内容换掉、mtime 推后（size 不变，单看 size 发现不了）
	f := filepath.Join(root, "f")
	if err := os.WriteFile(f, []byte("evil content!"), 0o644); err != nil {
		t.Fatal(err)
	}
	tamperedMT := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(f, tamperedMT, tamperedMT); err != nil {
		t.Fatal(err)
	}

	upstreamMT := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	content := []byte("local content")
	dl := &fakeDownloader{content: map[string][]byte{"f": content}}
	v := DiffResult{Path: "f", Name: "f", Action: "chmod", Hash: "upstream-hash",
		Size: 13, Mode: 0o600, ModTime: upstreamMT}
	var b tree.Batch
	if err := processDiffItem(v, dl, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	if len(dl.calls) != 1 || dl.calls[0] != "f" {
		t.Fatalf("tampered file must be re-downloaded, calls %v", dl.calls)
	}
	b.Commit()
	got, err := os.ReadFile(f)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("content must be corrected by the re-download: %q, %v", got, err)
	}
	fi, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perm %o, want 600", fi.Mode().Perm())
	}
	if !fi.ModTime().Equal(upstreamMT) {
		t.Errorf("mtime %v, want %v", fi.ModTime(), upstreamMT)
	}
	node, err := tree.GetNodeByPath("f")
	if err != nil {
		t.Fatal(err)
	}
	if node.Hash != "hash-f" {
		t.Errorf("DB must record the verified re-download, got hash %q", node.Hash)
	}
	if node.Mode != 0o600 {
		t.Errorf("node mode %o, want 600", node.Mode)
	}
}

// 文件被删 + 上游 chmod：目标缺失同样算漂移，回落重新下载把文件找回来
func TestChmodRecoversDeletedFile(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "f")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	content := []byte("local content")
	dl := &fakeDownloader{content: map[string][]byte{"f": content}}
	v := DiffResult{Path: "f", Name: "f", Action: "chmod", Hash: "upstream-hash", Size: 13, Mode: 0o600}
	var b tree.Batch
	if err := processDiffItem(v, dl, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	if len(dl.calls) != 1 {
		t.Fatalf("missing file must be recovered via download, calls %v", dl.calls)
	}
	b.Commit()
	got, err := os.ReadFile(filepath.Join(root, "f"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("deleted file must come back: %q, %v", got, err)
	}
	node, err := tree.GetNodeByPath("f")
	if err != nil || node.Hash != "hash-f" {
		t.Fatalf("node: %+v, %v", node, err)
	}
}

// 未漂移的文件 chmod：不重新下载，权限改到上游值、DB 同步更新。
// mtime 推到过去再建树，避免落在 HashRacy 窗口内
func TestChmodAppliesPermWithoutDownload(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "f")
	settled := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(root, "f"), settled, settled); err != nil {
		t.Fatal(err)
	}
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	dl := &fakeDownloader{}
	v := DiffResult{Path: "f", Name: "f", Action: "chmod", Hash: "upstream-hash", Size: 13, Mode: 0o600}
	var b tree.Batch
	if err := processDiffItem(v, dl, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	if len(dl.calls) != 0 {
		t.Fatalf("undrifted file must not be re-downloaded: %v", dl.calls)
	}
	b.Commit()
	fi, err := os.Stat(filepath.Join(root, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perm %o, want 600", fi.Mode().Perm())
	}
	node, err := tree.GetNodeByPath("f")
	if err != nil {
		t.Fatal(err)
	}
	if node.Mode != 0o600 {
		t.Errorf("node mode %o, want 600", node.Mode)
	}
}

// 缓存哈希处于 HashRacy 窗口内（粗精度 mtime 下同尺寸、同 mtime 改写无法凭 stat 区分）：
// chmod 不能凭 size+mtime 放行并把 HashRacy 清零，必须回落重新下载
func TestChmodRedownloadsRacyFile(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "f")
	f := filepath.Join(root, "f")
	racyMT := time.Now().Truncate(2 * time.Second)
	if err := os.Chtimes(f, racyMT, racyMT); err != nil {
		t.Fatal(err)
	}
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	node0, err := tree.GetNodeByPath("f")
	if err != nil || !node0.HashRacy {
		t.Fatalf("expected racy hash node: %+v, %v", node0, err)
	}
	// 同尺寸、同 mtime 篡改（模拟粗精度文件系统上的 racy-clean 改写）
	if err := os.WriteFile(f, []byte("evil content!"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f, racyMT, racyMT); err != nil {
		t.Fatal(err)
	}

	content := []byte("local content")
	dl := &fakeDownloader{content: map[string][]byte{"f": content}}
	v := DiffResult{Path: "f", Name: "f", Action: "chmod", Hash: node0.Hash, Size: 13, Mode: 0o600}
	var b tree.Batch
	if err := processDiffItem(v, dl, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	if len(dl.calls) != 1 || dl.calls[0] != "f" {
		t.Fatalf("racy file must be re-downloaded on chmod, calls %v", dl.calls)
	}
	b.Commit()
	if got, err := os.ReadFile(f); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("tampered racy file must be replaced: %q, %v", got, err)
	}
}

// 目录 chmod：目标还在就照常改权限、更新 DB（目录 Hash 是 rollup，不落库），
// 不触发下载
func TestChmodDirAppliesPermWithoutDownload(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	dl := &fakeDownloader{}
	v := DiffResult{Path: "d", Name: "d", Action: "chmod", IsDir: true, Mode: 0o700}
	var b tree.Batch
	if err := processDiffItem(v, dl, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	if len(dl.calls) != 0 {
		t.Fatalf("dir chmod must not download: %v", dl.calls)
	}
	b.Commit()
	fi, err := os.Stat(filepath.Join(root, "d"))
	if err != nil {
		t.Fatal(err)
	}
	// ApplyPerm 对目录并上属主 rwx：0700 | 0700 = 0700
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("perm %o, want 700", fi.Mode().Perm())
	}
	node, err := tree.GetNodeByPath("d")
	if err != nil {
		t.Fatal(err)
	}
	if node.Hash != "" {
		t.Errorf("dir node must not carry a content hash: %q", node.Hash)
	}
	if node.Mode != 0o700 {
		t.Errorf("node mode %o, want 700", node.Mode)
	}
}

// 目录 chmod 而目标缺失（或已不是目录）：不能把不存在的目录状态写进 DB，
// 跳过本轮，下一扫描重新检出、自愈
func TestChmodDirMissingTargetSkipsDB(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDeleteFixture(t, root, "d/inner.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	node0, err := tree.GetNodeByPath("d")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	v := DiffResult{Path: "d", Name: "d", Action: "chmod", IsDir: true, Mode: 0o700}
	var b tree.Batch
	if err := processDiffItem(v, nil, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	b.Commit()
	node1, err := tree.GetNodeByPath("d")
	if err != nil {
		t.Fatalf("the stale node must remain for the next scan to re-detect: %v", err)
	}
	if node1.Mode != node0.Mode {
		t.Errorf("node mode changed to %o (was %o): chmod must not write phantom state", node1.Mode, node0.Mode)
	}
	if _, err := os.Stat(filepath.Join(root, "d")); !os.IsNotExist(err) {
		t.Error("the missing directory must not be recreated")
	}
}
