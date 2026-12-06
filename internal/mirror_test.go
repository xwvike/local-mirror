package app

import (
	"testing"

	"local-mirror/internal/tree"
)

// 上游哈希缺失（服务端读不了的文件）必须被确定性跳过：
// 不触网络（fileClient 传 nil，若走到下载会直接 panic）、不报错
func TestProcessDiffItemSkipsUnreadableUpstream(t *testing.T) {
	v := DiffResult{
		Path:   "secret.txt",
		Action: "create",
		IsDir:  false,
		Hash:   "", // 服务端扫描时哈希失败
		Size:   123,
	}
	if err := processDiffItem(v, nil, &tree.Batch{}, nil); err != nil {
		t.Fatalf("空哈希文件应被跳过而非报错: %v", err)
	}
	// modify 同样跳过
	v.Action = "modify"
	if err := processDiffItem(v, nil, &tree.Batch{}, nil); err != nil {
		t.Fatalf("空哈希文件的 modify 应被跳过而非报错: %v", err)
	}
}

func TestFindDifferencesUnknownLocalHash(t *testing.T) {
	for _, mode := range []uint32{0600, 0644} {
		remote := tree.Node{Path: "f", Name: "f", Size: 4, Hash: "upstream-hash", Mode: 0644}
		local := tree.Node{Path: "f", Name: "f", Size: 4, Mode: mode}
		diffs := FindDifferences([]tree.Node{remote}, []tree.Node{local})
		if len(diffs) != 1 || diffs[0].Action != "modify" {
			t.Fatalf("missing local hash requires download even with mode %o: %+v", mode, diffs)
		}
		var q fileQueue
		if err := processDiffItem(diffs[0], nil, &tree.Batch{}, &q); err != errQueued || len(q) != 1 {
			t.Fatalf("expected queued download, got queue=%+v err=%v", q, err)
		}
		remote.Hash = ""
		if diffs := FindDifferences([]tree.Node{remote}, []tree.Node{local}); len(diffs) != 0 {
			t.Fatalf("unreadable upstream must still be skipped: %+v", diffs)
		}
	}
}
