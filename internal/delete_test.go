package app

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"local-mirror/config"
	"local-mirror/internal/appError"
	"local-mirror/internal/network"
	"local-mirror/internal/tree"
	"local-mirror/pkg/utils"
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

// fakeDownloader 模拟下载：成功项先把内容写到分片路径、回调 BeforePlace（真实客户端
// 仅在此时机——整文件哈希校验通过后——回调，retype 的旧目录移除挂在它上）、再换到
// 最终位置；失败项什么都不做、不回调——与真实客户端"校验通过前不碰最终位置"的时序
// 一致。同时实现 fileDownloader 与 fileFetcher 两个接口，常规与批量路径共用
type fakeDownloader struct {
	content map[string][]byte
	errs    map[string]error
	calls   []string
	hooks   map[string]int // BeforePlace 实际回调次数
	wired   int            // 收到的请求里带 BeforePlace 钩子的个数
	closed  int
}

func (f *fakeDownloader) place(path string, content []byte, perm uint32, beforePlace func() error) error {
	full := filepath.Join(config.StartPath, filepath.FromSlash(path))
	partial := full + ".fakepartial"
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(partial, content, 0o600); err != nil {
		return err
	}
	if perm != 0 {
		if err := os.Chmod(partial, os.FileMode(perm)); err != nil {
			return err
		}
	}
	if beforePlace != nil {
		if f.hooks == nil {
			f.hooks = map[string]int{}
		}
		f.hooks[path]++
		if err := beforePlace(); err != nil {
			return err // 分片保留，与真实客户端一致
		}
	}
	return os.Rename(partial, full)
}

func (f *fakeDownloader) DownloadFile(path string, perm uint32, beforePlace func() error) (string, error) {
	f.calls = append(f.calls, path)
	if beforePlace != nil {
		f.wired++
	}
	if err := f.errs[path]; err != nil {
		return "", err
	}
	if err := f.place(path, f.content[path], perm, beforePlace); err != nil {
		return "", err
	}
	return "hash-" + path, nil
}

func (f *fakeDownloader) FetchFiles(files []network.FetchFile, done func(int, string, error)) error {
	for i, ff := range files {
		f.calls = append(f.calls, ff.Path)
		if ff.BeforePlace != nil {
			f.wired++
		}
		if err := f.errs[ff.Path]; err != nil {
			done(i, "", err)
			continue
		}
		if err := f.place(ff.Path, f.content[ff.Path], ff.Perm, ff.BeforePlace); err != nil {
			done(i, "", err)
			continue
		}
		done(i, "hash-"+ff.Path, nil)
	}
	return nil
}

func (f *fakeDownloader) ConnectionClose() { f.closed++ }

// 目录→文件的类型互换（批量路径）：排队时旧目录原样保留——替代文件还没下载、
// 没校验；取回时旧子树（含被忽略文件）才随落盘回调整棵移除，新文件入库，旧目录
// 节点及其子树（含未入库的忽略项之外的索引节点）清干净
func TestRetypeReplacesDirectoryContainingIgnoredFiles(t *testing.T) {
	root := setupDeleteRoot(t, []string{"node_modules"})
	writeDeleteFixture(t, root, "x/inner.txt")
	writeDeleteFixture(t, root, "x/node_modules/local.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	var b tree.Batch
	var q fileQueue
	err := processDiffItem(DiffResult{Path: "x", Name: "x", Action: "retype", Hash: "upstream-hash", Size: 11}, nil, &b, &q)
	if !errors.Is(err, errQueued) || len(q) != 1 {
		t.Fatalf("replacement should be downloaded: queue=%+v err=%v", q, err)
	}
	if _, err := os.Stat(filepath.Join(root, "x", "node_modules", "local.txt")); err != nil {
		t.Fatalf("old subtree must survive until the replacement is verified: %v", err)
	}
	content := []byte("replacement")
	f := &fakeDownloader{content: map[string][]byte{"x": content}}
	if err := fetchQueued(f, q, &b, func(DiffResult, error) error { return nil }); err != nil {
		t.Fatalf("fetchQueued: %v", err)
	}
	if f.wired != 1 || f.hooks["x"] != 1 {
		t.Fatalf("before-place hook: wired=%d called=%d, want 1/1", f.wired, f.hooks["x"])
	}
	b.Commit()
	if got, err := os.ReadFile(filepath.Join(root, "x")); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("new file must replace the old directory: %q, %v", got, err)
	}
	// x 已是文件，其下任何路径都不可能存在（ENOENT 或 ENOTDIR 都算清干净）
	if _, err := os.Stat(filepath.Join(root, "x", "node_modules")); err == nil {
		t.Fatal("old subtree must be fully removed")
	}
	for _, rel := range []string{"x/inner.txt", "x/node_modules", "x/node_modules/local.txt"} {
		if exists, err := tree.HasPath(filepath.FromSlash(rel)); err != nil || exists {
			t.Fatalf("old descendant remains indexed: %s exists=%v err=%v", rel, exists, err)
		}
	}
	node, err := tree.GetNodeByPath("x")
	if err != nil || node.IsDir || node.Hash != "hash-x" {
		t.Fatalf("new file node: %+v, %v", node, err)
	}
}

// 目录→文件的类型互换（常规下载路径）的成功收尾：旧目录在校验通过后才移除，
// 新文件落盘、权限与 mtime 对齐上游，DB 记录与磁盘一致
func TestRetypeSuccessNormalPath(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "x/inner.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	content := []byte("replacement")
	f := &fakeDownloader{content: map[string][]byte{"x": content}}
	v := DiffResult{Path: "x", Name: "x", Action: "retype", Hash: "upstream-hash",
		Size: uint64(len(content)), Mode: 0o600, ModTime: mtime}
	var b tree.Batch
	if err := processDiffItem(v, f, &b, nil); err != nil {
		t.Fatalf("processDiffItem: %v", err)
	}
	if f.hooks["x"] != 1 {
		t.Fatalf("before-place hook called %d times, want 1", f.hooks["x"])
	}
	b.Commit()
	full := filepath.Join(root, "x")
	got, err := os.ReadFile(full)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("new file: %q, %v", got, err)
	}
	fi, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("x must be a regular file, mode %v", fi.Mode())
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perm %o, want 600", fi.Mode().Perm())
	}
	if !fi.ModTime().Equal(mtime) {
		t.Errorf("mtime %v, want %v", fi.ModTime(), mtime)
	}
	if _, err := os.Stat(filepath.Join(root, "x", "inner.txt")); err == nil {
		t.Fatal("old descendant must be removed")
	}
	node, err := tree.GetNodeByPath("x")
	if err != nil || node.IsDir || node.Hash != "hash-x" || node.Mode != 0o600 {
		t.Fatalf("new file node: %+v, %v", node, err)
	}
	if exists, err := tree.HasPath("x/inner.txt"); err != nil || exists {
		t.Fatalf("old descendant remains indexed: exists=%v err=%v", exists, err)
	}
}

// 目录→文件的类型互换，替代文件下载失败：旧目录与其 DB 节点原样保留——移除只
// 发生在校验通过之后，任何失败都不该先毁掉旧副本。常规下载路径
func TestRetypeDownloadFailureKeepsOldDirectory(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantErr bool // processDiffItem 是否把错误交回（权限拒绝按上游不可读跳过、吞掉）
	}{
		{"not found", &network.RealityError{Code: network.ErrCodeNotFound, Path: "x"}, true},
		{"permission denied", &network.RealityError{Code: network.ErrCodePermissionDenied, Path: "x"}, false},
		{"connection", fmt.Errorf("%w: peer went away", appError.ErrConnection), true},
		{"hash mismatch", errors.New("file hash mismatch, expected a, got b"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := setupDeleteRoot(t, nil)
			writeDeleteFixture(t, root, "x/inner.txt")
			if err := tree.BuildFileTree(root); err != nil {
				t.Fatal(err)
			}
			f := &fakeDownloader{errs: map[string]error{"x": c.err}}
			var b tree.Batch
			err := processDiffItem(DiffResult{Path: "x", Name: "x", Action: "retype", Hash: "upstream-hash", Size: 13}, f, &b, nil)
			if (err != nil) != c.wantErr {
				t.Fatalf("processDiffItem err %v, wantErr %v", err, c.wantErr)
			}
			if len(f.calls) != 1 || f.hooks["x"] != 0 {
				t.Errorf("calls %v, hooks %v: want one attempt and no hook", f.calls, f.hooks)
			}
			if c.name == "connection" && f.closed != 1 {
				t.Error("a connection error must close the connection")
			}
			b.Commit()
			if got, err := os.ReadFile(filepath.Join(root, "x", "inner.txt")); err != nil || string(got) != "local content" {
				t.Fatalf("old subtree must survive: %q, %v", got, err)
			}
			node, err := tree.GetNodeByPath("x")
			if err != nil || !node.IsDir {
				t.Fatalf("old directory node must survive: %+v, %v", node, err)
			}
		})
	}
}

// 批量路径的失败同样保留旧副本：失败项不回调 BeforePlace，钩子已接线到批量请求
func TestRetypeBatchFailureKeepsOldDirectory(t *testing.T) {
	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "x/inner.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	var b tree.Batch
	var q fileQueue
	v := DiffResult{Path: "x", Name: "x", Action: "retype", Hash: "upstream-hash", Size: 13}
	if err := processDiffItem(v, nil, &b, &q); !errors.Is(err, errQueued) {
		t.Fatalf("want queued, got %v", err)
	}
	notFound := &network.RealityError{Code: network.ErrCodeNotFound, Path: "x"}
	f := &fakeDownloader{errs: map[string]error{"x": notFound}}
	var itemErr error
	if err := fetchQueued(f, q, &b, func(d DiffResult, e error) error { itemErr = e; return nil }); err != nil {
		t.Fatalf("fetchQueued: %v", err)
	}
	var re *network.RealityError
	if !errors.As(itemErr, &re) || re.Code != network.ErrCodeNotFound {
		t.Fatalf("item error: %v", itemErr)
	}
	if f.wired != 1 || f.hooks["x"] != 0 {
		t.Errorf("wired=%d hooks=%v: the hook must be wired but never invoked on failure", f.wired, f.hooks)
	}
	b.Commit()
	if got, err := os.ReadFile(filepath.Join(root, "x", "inner.txt")); err != nil || string(got) != "local content" {
		t.Fatalf("old subtree must survive: %q, %v", got, err)
	}
	node, err := tree.GetNodeByPath("x")
	if err != nil || !node.IsDir {
		t.Fatalf("old directory node must survive: %+v, %v", node, err)
	}
}

// 磁盘空间预检在请求发出之前：盘满时不发下载（常规与批量路径一致），旧目录保留
func TestRetypeDiskFullKeepsOldDirectory(t *testing.T) {
	savedFree := utils.DiskFree
	utils.DiskFree = func(string) (uint64, error) { return 1024, nil }
	t.Cleanup(func() { utils.DiskFree = savedFree })

	root := setupDeleteRoot(t, nil)
	writeDeleteFixture(t, root, "x/inner.txt")
	if err := tree.BuildFileTree(root); err != nil {
		t.Fatal(err)
	}
	v := DiffResult{Path: "x", Name: "x", Action: "retype", Hash: "upstream-hash", Size: 4096}

	var b tree.Batch
	f := &fakeDownloader{}
	if err := processDiffItem(v, f, &b, nil); !errors.Is(err, appError.ErrDiskFull) {
		t.Fatalf("normal path: want ErrDiskFull, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("normal path: no download must be attempted: %v", f.calls)
	}

	var q fileQueue
	if err := processDiffItem(v, f, &b, &q); !errors.Is(err, errQueued) {
		t.Fatalf("queueing itself must not check disk: %v", err)
	}
	var diskFull int
	if err := fetchQueued(f, q, &b, func(d DiffResult, e error) error {
		if errors.Is(e, appError.ErrDiskFull) {
			diskFull++
		}
		return nil
	}); err != nil {
		t.Fatalf("fetchQueued: %v", err)
	}
	if diskFull != 1 {
		t.Errorf("disk-full must be reported for the queued file, got %d", diskFull)
	}
	if len(f.calls) != 0 {
		t.Fatalf("batch path: no FetchFiles must be attempted: %v", f.calls)
	}
	b.Commit()
	if got, err := os.ReadFile(filepath.Join(root, "x", "inner.txt")); err != nil || string(got) != "local content" {
		t.Fatalf("old subtree must survive: %q, %v", got, err)
	}
	node, err := tree.GetNodeByPath("x")
	if err != nil || !node.IsDir {
		t.Fatalf("old directory node must survive: %+v, %v", node, err)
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
