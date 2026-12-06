package tree

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"local-mirror/config"
)

// 被 chmod 0000 的条目：0 在 Unix 上是真实权限、不是"未知"，纯汇端校准必须把
// 权限改回上游值（Windows 无 Unix 权限语义，PermOf 恒 0 才是"未知"，见 PermKnown）。
// 源端则以磁盘为准，0000 原样保留。mtime 推到过去再首建：chmod 不改 mtime，
// 二次重建走 size+mtime 哈希复用，全程不会打开 0000 文件
func TestRebuildRestoresZeroPerm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permissions on windows")
	}
	saveMode := config.Mode
	defer func() { config.Mode = saveMode }()

	for _, mode := range []string{"mirror", "reality"} {
		t.Run(mode, func(t *testing.T) {
			m := mode
			config.Mode = &m
			root := t.TempDir()
			config.StartPath = root
			config.IgnoreFileList = []string{".local-mirror"}
			f := filepath.Join(root, "locked.txt")
			if err := os.WriteFile(f, []byte("k"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(f, old, old); err != nil {
				t.Fatal(err)
			}

			InitDB()
			defer DB.Close()
			if err := BuildFileTree(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(f, 0o000); err != nil {
				t.Fatal(err)
			}
			if err := BuildFileTree(root); err != nil {
				t.Fatal(err)
			}

			fi, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			node, err := GetNodeByPath("locked.txt")
			if err != nil {
				t.Fatal(err)
			}
			wantDisk, wantNode := os.FileMode(0o000), uint32(0o000) // 源端：磁盘为准
			if mode == "mirror" {
				wantDisk, wantNode = 0o600, 0o600 // 纯汇端：改回上游
			}
			if fi.Mode().Perm() != wantDisk {
				t.Errorf("disk mode %o, want %o", fi.Mode().Perm(), wantDisk)
			}
			if node.Mode != wantNode {
				t.Errorf("node mode %o, want %o", node.Mode, wantNode)
			}
		})
	}
}

// 纯汇端重建树时，本地被改过的权限按记录的上游值改回；源端（含中继）则以磁盘为准
func TestRebuildRestoresLocallyChangedPerm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permissions on windows")
	}
	saveMode := config.Mode
	defer func() { config.Mode = saveMode }()

	for _, mode := range []string{"mirror", "reality"} {
		t.Run(mode, func(t *testing.T) {
			m := mode
			config.Mode = &m
			root := t.TempDir()
			config.StartPath = root
			config.IgnoreFileList = []string{".local-mirror"}
			f := filepath.Join(root, "secret.txt")
			if err := os.WriteFile(f, []byte("k"), 0o600); err != nil {
				t.Fatal(err)
			}

			InitDB()
			defer DB.Close()
			if err := BuildFileTree(root); err != nil {
				t.Fatal(err)
			}
			// 模拟汇端已应用上游权限 0600 后，本地被人放宽成 0644
			if err := os.Chmod(f, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := BuildFileTree(root); err != nil {
				t.Fatal(err)
			}

			fi, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			node, err := GetNodeByPath("secret.txt")
			if err != nil {
				t.Fatal(err)
			}
			wantDisk, wantNode := os.FileMode(0o600), uint32(0o600)
			if mode == "reality" {
				wantDisk, wantNode = 0o644, 0o644
			}
			if fi.Mode().Perm() != wantDisk {
				t.Errorf("disk mode %o, want %o", fi.Mode().Perm(), wantDisk)
			}
			if node.Mode != wantNode {
				t.Errorf("node mode %o, want %o", node.Mode, wantNode)
			}
		})
	}
}
