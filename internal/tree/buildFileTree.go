package tree

import (
	"errors"
	"fmt"
	"io/fs"
	"local-mirror/config"
	"local-mirror/pkg/utils"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

var (
	// recentChangedDirs 批次内的变更目录集合。用 map 而非 slice 去重：批窗内
	// 大批量目录变更（代码生成/解压/批量移动）时，slice + slices.Contains 追加第 N 项
	// 要线扫前 N-1 项，总成本 O(N²)；map 键去重是 O(1)，落库时再转 slice（PERF-02）
	recentChangedDirs    = make(map[string]struct{})
	mu                   sync.Mutex
	addChangeTimerActive bool
)

// 变更广播：目录变更落库后唤醒服务端挂起的长轮询请求。
// 用"关闭并替换 channel"实现一对多广播——等待方每次 select 前
// 通过 ChangeSignal() 取当前 channel，落库时 close 唤醒所有等待者。
var (
	changeSignalMu sync.Mutex
	changeSignalCh = make(chan struct{})
)

// ChangeSignal 返回一个在下一次变更落库时会被关闭的 channel。
// 调用方必须在每次查询前重新获取，才能捕捉到查询与等待之间发生的变更。
func ChangeSignal() <-chan struct{} {
	changeSignalMu.Lock()
	defer changeSignalMu.Unlock()
	return changeSignalCh
}

func broadcastChange() {
	changeSignalMu.Lock()
	defer changeSignalMu.Unlock()
	close(changeSignalCh)
	changeSignalCh = make(chan struct{})
}

// changedDirFlushDelay 变更目录的落库节流间隔，直接计入每次变更的端到端
// 延迟。每次落库是一个 bolt 写事务（含 fsync），节流把事件风暴下的事务数
// 封顶在每秒 1/changedDirFlushDelay 个
const changedDirFlushDelay = 250 * time.Millisecond

// AddRecentChangedDir 记录发生变更的目录，节流后批量落库。
// 注意是节流不是防抖：持续的事件流不会不断推迟落库，
// 否则客户端按时间窗查询时会错过这些迟到的记录。
func AddRecentChangedDir(dirPath string) {
	mu.Lock()
	defer mu.Unlock()

	recentChangedDirs[dirPath] = struct{}{}

	if addChangeTimerActive {
		return
	}
	time.AfterFunc(changedDirFlushDelay, func() {
		// 回调运行在独立 goroutine，取快照后再落库，避免与并发的 Add 竞争
		mu.Lock()
		batch := make([]string, 0, len(recentChangedDirs))
		for d := range recentChangedDirs {
			batch = append(batch, d)
		}
		recentChangedDirs = make(map[string]struct{})
		addChangeTimerActive = false
		mu.Unlock()

		if len(batch) == 0 {
			return
		}
		if err := addChangedDir(batch); err != nil {
			log.Error("Failed to add changed directories:", err)
			return
		}
		// 落库成功后才广播：客户端查询的是持久化的 changed_dirs，
		// 广播早于落库会让被唤醒的查询扑空
		broadcastChange()
	})
	addChangeTimerActive = true
}

// permRestoreFailed 本进程内改回权限失败过的路径（exFAT 等不支持 Unix 权限的文件系统上
// 必然失败）。只提示一次、不再重试：否则每次重建都对整棵树逐个 chmod 失败并刷日志
var permRestoreFailed sync.Map

// restorePerm 纯汇端的磁盘权限与记录的上游权限不一致（本地被改过）时按上游改回，
// 与内容漂移（重建时重算哈希、下一轮 diff 纠正）对称。上游权限未知不处理
func restorePerm(fullPath, relPath string, isDir bool, disk, upstream uint32) {
	want := EffectiveMode(isDir, upstream)
	if want == 0 || disk == want {
		return
	}
	if _, failed := permRestoreFailed.Load(relPath); failed {
		return
	}
	err := ApplyPerm(fullPath, isDir, upstream)
	if err == nil {
		// 有的文件系统 chmod 不报错却不生效，回读确认
		if fi, serr := os.Lstat(fullPath); serr == nil && PermOf(fi) != want {
			err = fmt.Errorf("mode is still %o after chmod", PermOf(fi))
		}
	}
	if err != nil {
		permRestoreFailed.Store(relPath, struct{}{})
		log.Warnf("cannot restore permissions %o on %s (the filesystem may not support Unix permissions): %v", want, relPath, err)
		return
	}
	log.Infof("restored permissions %o on %s (changed locally, was %o)", want, relPath, disk)
}

// BuildFileTree 遍历磁盘构建目录树并写入数据库。
// 若数据库中已有上次运行的缓存（见 InitDB），则按校准模式运行：
// 复用未变化文件（size+mtime 一致）的哈希，只重算变化的文件，
// 并清理磁盘上已不存在的失效节点
func BuildFileTree(path string) error {
	startTime := time.Now().UnixMilli()
	log.Info("start build file tree with concurrent WalkDir from path:", path)

	// 获取根节点信息
	rootInfo, err := os.Stat(path)
	if err != nil {
		log.Error("Failed to get root node info, path may not exist:", path)
		return err
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("not a directory: %s", path)
	}

	// 上次运行留下的节点缓存（首次运行为空表）
	existing, err := LoadAllNodesByPath()
	if err != nil {
		return fmt.Errorf("failed to load cached nodes: %w", err)
	}
	ResetUnreadableDirs()

	// 创建根节点。已有缓存时必须复用旧 ID：
	// children 索引以节点 ID 为键，换新 ID 会切断所有既有的父子关系
	rootID := ""
	if old, ok := existing["."]; ok {
		rootID = old.ID
	} else {
		rootID, _ = utils.RandomString(16)
	}
	rootNode := &Node{
		ID:      rootID,
		Path:    ".",
		Name:    rootInfo.Name(),
		IsDir:   true,
		Size:    uint64(rootInfo.Size()),
		ModTime: rootInfo.ModTime(),
		Mode:    PermOf(rootInfo),
	}

	// 用于存储路径到节点ID的映射
	pathToID := make(map[string]string)
	pathToID["."] = rootNode.ID

	// 磁盘上实际存在的路径集合，遍历结束后据此清理失效节点
	seen := make(map[string]struct{})
	seen["."] = struct{}{}
	reusedHashes := 0

	// 使用并发安全的集合
	var allNodes []*Node
	var computedHashes int
	var mu sync.Mutex

	// 使用工作池处理节点收集
	var workerCount = hashWorkers()
	nodeChan := make(chan *Node, 1000)
	var wg sync.WaitGroup

	// 启动工作池：并发计算文件哈希后再收集。
	// 哈希是 diff 比对的依据；校准模式下未变化的文件已带哈希，跳过重算
	for range workerCount {
		wg.Go(func() {
			for node := range nodeChan {
				if !node.IsDir && node.Hash == "" {
					hashStart := time.Now()
					if hash, err := utils.CalcBlake3(filepath.Join(path, node.Path)); err != nil {
						// 哈希缺失的节点仍进树：客户端会确定性跳过它（不发注定失败的
						// 请求），但因节点存在，镜像侧已有副本不会被 --allow-delete 误删。
						// 同时登记进不可读列表，由 watcher 的恢复循环定期探测
						MarkUnreadable(filepath.Join(path, node.Path))
						log.Errorf("cannot read %s (%v); the file is excluded from sync and recovers automatically once readable", node.Path, err)
					} else {
						node.Hash = fmt.Sprintf("%x", hash)
						node.HashRacy = RacyHash(node.ModTime, hashStart)
						mu.Lock()
						computedHashes++
						mu.Unlock()
					}
				}
				mu.Lock()
				allNodes = append(allNodes, node)
				mu.Unlock()
			}
		})
	}

	// 先添加根节点
	nodeChan <- rootNode

	// 使用WalkDir遍历
	walkErr := filepath.WalkDir(path, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			log.Warnf("Error accessing path %s: %v", fullPath, walkErr)
			// 目录列不出内容（权限、I/O 错误）≠ 目录变空：登记后其子树沿用缓存、不剪枝，
			// 否则汇端 --allow-delete 会把镜像副本整片删掉。目录中途消失才是真删除
			if d != nil && d.IsDir() && !errors.Is(walkErr, fs.ErrNotExist) {
				MarkUnreadableDir(utils.RelPath(config.StartPath, fullPath))
			}
			return nil
		}

		if fullPath == path {
			return nil
		}

		// 检查忽略列表
		relPath := utils.RelPath(config.StartPath, fullPath)
		if utils.IsIgnored(relPath, config.IgnoreFileList) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// 跳过符号链接：绝不追踪、绝不解引用。
		// 否则服务端会把链接目标（可能在同步根目录之外）的内容当作普通文件
		// 发给客户端，造成信息泄露/路径穿越；且符号链接的删除也无法被可靠检测。
		// WalkDir 用 Lstat 语义，d.Type() 能识别链接本身而不追踪目标
		if d.Type()&fs.ModeSymlink != 0 {
			log.Warnf("skipping symlink (not synced): %s", relPath)
			return nil
		}

		// 跳过 socket / FIFO / 设备节点等非普通文件：它们没有可复制的字节内容，
		// 打开只会报 "operation not supported"。若放进树，每次重建都记一条 error，
		// 还会被登记进不可读列表由恢复循环反复重试——而这类文件永远不会变成可读，
		// 条目就此永久滞留（实测 git fsmonitor 的 .git/fsmonitor--daemon.ipc）
		if !d.IsDir() && !d.Type().IsRegular() {
			log.Debugf("skipping non-regular file (not synced): %s", relPath)
			return nil
		}

		// 获取文件信息
		info, err := d.Info()
		if err != nil {
			// 同 watcher：目录项被读出到取 Info 之间文件可能已被删除，
			// 长时间的全量遍历撞上这个窗口是常态，不必按异常记
			if os.IsNotExist(err) {
				log.Debugf("path vanished during walk, skipping: %s", relPath)
			} else {
				log.Warnf("Error getting file info for %s: %v", fullPath, err)
				// 条目还在、只是 stat 失败：保留缓存节点，不当作删除
				if old, ok := existing[relPath]; ok {
					seen[relPath] = struct{}{}
					pathToID[relPath] = old.ID
				}
			}
			return nil
		}

		seen[relPath] = struct{}{}

		// 已缓存的节点复用 ID；size+mtime 未变的文件同时复用哈希
		id := ""
		hash := ""
		mode := PermOf(info)
		if old, ok := existing[relPath]; ok {
			id = old.ID
			if !info.IsDir() && old.Hash != "" && !old.HashRacy &&
				old.Size == uint64(info.Size()) && old.ModTime.Equal(info.ModTime()) {
				hash = old.Hash
				reusedHashes++
			}
			// 纯汇端的权限以上游为准（记的是最近应用的上游值），不从磁盘回读；
			// 磁盘被本地改过则按上游改回。注意 mode == 0 有两种含义：无 Unix
			// 权限语义的平台（Windows）上 PermOf 恒返回 0，那是"未知"，无从
			// 改回；Unix 上 0 是真实权限（被 chmod 0000 的条目），恰恰要改回
			// 上游值——按平台区分，不能拿 0 当"未知"
			if !PermKnown() || !config.ServesDownstream() {
				if PermKnown() && !config.ServesDownstream() {
					restorePerm(fullPath, relPath, info.IsDir(), mode, old.Mode)
				}
				mode = old.Mode
			}
		} else {
			id, _ = utils.RandomString(16)
		}

		// 计算父节点路径
		parentPath := utils.RelPath(config.StartPath, filepath.Dir(fullPath))

		node := &Node{
			ID:       id,
			Path:     relPath,
			Name:     info.Name(),
			ParentID: pathToID[parentPath],
			IsDir:    info.IsDir(),
			Size:     uint64(info.Size()),
			ModTime:  info.ModTime(),
			Hash:     hash,
			Depth:    strings.Count(relPath, string(filepath.Separator)),
			Mode:     mode,
		}

		// 记录路径到ID的映射
		pathToID[relPath] = id

		// 发送到工作池
		nodeChan <- node
		return nil
	})

	close(nodeChan)
	wg.Wait()

	if walkErr != nil {
		log.Error("Error walking directory:", walkErr)
		return walkErr
	}

	// 批量写入数据库
	log.Infof("Collected %d nodes with concurrent processing, writing to database...", len(allNodes))

	// 分批写入数据库
	batchSize := 1000
	for i := 0; i < len(allNodes); i += batchSize {
		end := i + batchSize
		end = min(end, len(allNodes))
		batch := allNodes[i:end]
		if err := AddNodes(batch); err != nil {
			log.Error("Failed to add nodes to database:", err)
			return err
		}
	}

	// 清理缓存中磁盘上已不存在的节点（进程离线期间被删除的文件/目录）
	var stale []string
	for p := range existing {
		if _, ok := seen[p]; !ok && !UnderUnreadableDir(p) {
			stale = append(stale, p)
		}
	}
	if len(stale) > 0 {
		if err := DeleteNodes(stale); err != nil {
			return fmt.Errorf("failed to prune stale nodes: %w", err)
		}
	}

	log.Infof("file tree build completed, time taken: %d ms (hashes reused %d, computed %d, stale pruned %d)",
		time.Now().UnixMilli()-startTime, reusedHashes, computedHashes, len(stale))

	fileCount, _ := GetMeta("file_count")
	dirCount, _ := GetMeta("dir_count")
	log.Infof("file tree build completed - dirs: %d, files: %d", dirCount, fileCount)

	return nil
}
