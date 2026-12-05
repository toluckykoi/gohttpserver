package webdav

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	storedb "github.com/codeskyblue/gohttpserver/internal/store"
	"github.com/codeskyblue/gohttpserver/internal/util"
	gdav "golang.org/x/net/webdav"
)

// WebDAV 配额子系统：实施每账号存储上限、经 PROPFIND（RFC 4331）上报用量、超额写入返回 507。

// ErrInsufficientCapacity 在写入会超出配额时返回。
var ErrInsufficientCapacity = errors.New("webdav: insufficient storage capacity")

// UsageState 持久化各账号已用字节数，以 SQLite 为后端。
type UsageState struct {
	mu     sync.RWMutex
	used   map[string]int64
	db     *sql.DB
	dbPath string // 供测试重开同一 DB 验证持久化
	// pathLocks 按 (账号, 绝对路径) 串行化写入/删除，避免并发 DELETE 双扣、
	// 同路径并发 PUT 的 oldSize 快照互相覆盖。
	pathLocks keyedLocker
}

// keyedLocker 是按 key 的互斥锁（同一 key 不可嵌套获取）；无人持有时自动回收条目。
type keyedLocker struct {
	mu    sync.Mutex
	locks map[string]*keyedLockEntry
}

type keyedLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Lock 获取 key 的锁并返回幂等的释放函数。
func (l *keyedLocker) Lock(key string) func() {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[string]*keyedLockEntry)
	}
	e := l.locks[key]
	if e == nil {
		e = &keyedLockEntry{}
		l.locks[key] = e
	}
	e.refs++
	l.mu.Unlock()

	e.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Unlock()
			l.mu.Lock()
			e.refs--
			if e.refs == 0 {
				delete(l.locks, key)
			}
			l.mu.Unlock()
		})
	}
}

func (s *UsageState) lockPath(accountID, absPath string) func() {
	return s.pathLocks.Lock(accountID + "\x00" + filepath.Clean(absPath))
}

// LoadUsageState 读取 storage_usage 表。
func LoadUsageState(db *sql.DB) *UsageState {
	return loadUsageStateAt(db, "")
}

// loadUsageStateAt 额外记录 DB 路径（测试会重开该库）。
func loadUsageStateAt(db *sql.DB, path string) *UsageState {
	s := &UsageState{
		db:     db,
		dbPath: path,
		used:   make(map[string]int64),
	}
	rows, err := db.Query("SELECT account_id, used_bytes FROM storage_usage")
	if err != nil {
		log.Printf("webdav-quota: failed to read storage_usage (%v); starting with empty usage", err)
		return s
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var used int64
		if scanErr := rows.Scan(&id, &used); scanErr != nil {
			log.Printf("webdav-quota: scan storage_usage row failed: %v", scanErr)
			continue
		}
		s.used[id] = used
	}
	if err := rows.Err(); err != nil {
		log.Printf("webdav-quota: error iterating storage_usage: %v", err)
	}
	log.Printf("webdav-quota: loaded usage for %d account(s)", len(s.used))
	return s
}

// usageStateFromDB 打开 path 处的 DB 并加载用量表（仅供测试）。
func usageStateFromDB(path string) (*UsageState, error) {
	db, err := storedb.OpenDB(path)
	if err != nil {
		return nil, err
	}
	return loadUsageStateAt(db, path), nil
}

// Get 返回账号的缓存字节数。
func (s *UsageState) Get(accountID string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.used[accountID]
}

// IsEmpty 报告用量表是否为空（为空说明是新库，需要初始播种）。
func (s *UsageState) IsEmpty() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.used) == 0
}

// addDelta 原子更新缓存字节数并持久化；负 delta 会被截断到 0。
func (s *UsageState) addDelta(accountID string, delta int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.used[accountID] + delta
	if next < 0 {
		next = 0
	}
	if delta == 0 {
		return nil
	}
	s.used[accountID] = next
	return s.persistAccountLocked(accountID)
}

// setUsage 原子替换缓存字节数并持久化；已知绝对总量时用它代替 addDelta，避免 Get 与 addDelta 之间的 TOCTOU 窗口。
func (s *UsageState) setUsage(accountID string, total int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used[accountID] = total
	return s.persistAccountLocked(accountID)
}

// Recalculate 遍历 rootPath，用磁盘实际总量替换缓存；遍历出错不致命（仍采用部分和）。
func (s *UsageState) Recalculate(rootPath string, accountID string) error {
	total, walkErr := walkSize(rootPath)
	if walkErr != nil {
		log.Printf("webdav-quota: recalculate(%s, %s) walk error: %v (using partial sum %d)",
			rootPath, accountID, walkErr, total)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used[accountID] = total
	if err := s.persistAccountLocked(accountID); err != nil {
		return fmt.Errorf("persist after recalculate: %w", err)
	}
	if walkErr == nil {
		log.Printf("webdav-quota: recalculated usage for %s = %d bytes", accountID, total)
	}
	return nil
}

// RecalculateAll 遍历所有账号并刷新缓存。
func (s *UsageState) RecalculateAll(accounts []WebdavAccount, root string) []map[string]any {
	out := make([]map[string]any, 0, len(accounts))
	for _, acc := range accounts {
		full := filepath.Join(root, acc.RootPath)
		total, err := walkSize(full)
		if err != nil {
			out = append(out, map[string]any{
				"id":         acc.ID,
				"ok":         false,
				"error":      err.Error(),
				"used_bytes": int64(0),
			})
			continue
		}
		_ = s.setUsage(acc.ID, total)
		out = append(out, map[string]any{
			"id":         acc.ID,
			"ok":         true,
			"used_bytes": total,
		})
	}
	return out
}

// persistAccountLocked 只写单个账号的用量行（每个 PUT/COPY 的 Close 都会记账）；用量 ≤0 时删除该行。
// 调用方必须持有 s.mu 写锁。
func (s *UsageState) persistAccountLocked(accountID string) error {
	v := s.used[accountID]
	if v <= 0 {
		_, err := s.db.Exec("DELETE FROM storage_usage WHERE account_id = ?", accountID)
		return err
	}
	_, err := s.db.Exec(
		`INSERT INTO storage_usage (account_id, used_bytes) VALUES (?, ?)
		 ON CONFLICT(account_id) DO UPDATE SET used_bytes = excluded.used_bytes`,
		accountID, v)
	return err
}

// walkSize 累加 root 下所有普通文件的大小。
func walkSize(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// 根目录缺失时干净返回 0，让调用方视为「尚无上传」。
			if errors.Is(walkErr, fs.ErrNotExist) && p == root {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		// 跳过符号链接（可能指向根外或形成环）。
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil // 跳过不可读条目而非中止
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// quotaFileSystem 包装 webdav.FileSystem 以实施每账号配额：只在字节增减的边界拦截，硬保证来自写入后校验与管理员重算。
type quotaFileSystem struct {
	inner              gdav.FileSystem
	state              *UsageState
	accountID          string
	quotaBytes         int64 // 0 表示不限量
	root               string
	readOnly           bool
	protectSystemFiles bool
}

// Mkdir 创建目录（目录不占配额字节）。
func (q *quotaFileSystem) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	if q.readOnly {
		return errors.New("webdav: account is read-only")
	}
	if err := q.checkWriteAllowed(name); err != nil {
		return err
	}
	return q.inner.Mkdir(ctx, name, perm)
}

// createTempFileWithPerm 在 dir 下创建唯一临时文件，并用 perm 打开（最终权限由 umask 决定）。
// os.CreateTemp 固定 0600，会让 WebDAV 上传的文件与直接落盘（0666&^umask）的权限模型不一致，
// 同机其他账号读共享目录时会被拒绝。
func createTempFileWithPerm(dir, base string, perm os.FileMode) (*os.File, error) {
	var suffix [8]byte
	for i := 0; i < 100; i++ {
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, "."+base+".davtmp-"+hex.EncodeToString(suffix[:]))
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, errors.New("webdav: could not create unique temporary file")
}

// OpenFile 包装内层返回的 File 以便 Close 时对账字节差，写操作一律记账（不限量账号也需显示用量）。
// 读通道以 404 拒绝服务器私有文件与 .ghs.yml；整体替换型写先写同目录临时文件、Close 成功再改名，
// 避免上传中途断连把已有文件截断为零字节。
func (q *quotaFileSystem) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (gdav.File, error) {
	isWrite := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0

	if isWrite && q.readOnly {
		return nil, errors.New("webdav: account is read-only")
	}
	if isWrite {
		if err := q.checkWriteAllowed(name); err != nil {
			return nil, err
		}
	} else if err := q.checkReadAllowed(name); err != nil {
		return nil, readDenied("open", name)
	}

	// 必须在 inner.OpenFile 之前取旧文件大小：O_TRUNC 会先截断，之后再 Stat 就拿不到原值。
	// 仅当解析结果确实落在 chroot 内才启用临时文件/记账通道；路径逃逸时回退 inner.OpenFile。
	var oldSize int64
	var oldMode os.FileMode
	var existed bool
	var absPath string
	var pathUnlock func()
	if isWrite {
		if joined, inside := q.resolveInRoot(name); inside {
			absPath = joined
			if q.state != nil {
				// 同一路径的 PUT/DELETE 必须串行：oldSize 快照与 Close 记账
				// 之间若有并发删除，会重复扣减或按过期快照记错账。
				pathUnlock = q.state.lockPath(q.accountID, absPath)
			}
			// 取锁后必须重新 stat：preflightPut 与这里的加锁之间目标可能被并发
			// 删除/覆盖，复用 preflight 的旧大小会让 Close 按过期快照记账。
			if info, statErr := os.Stat(absPath); statErr == nil && info != nil {
				oldSize = info.Size()
				oldMode = info.Mode().Perm()
				existed = true
			}
		}
	}
	releaseOnError := func() {
		if pathUnlock != nil {
			pathUnlock()
		}
	}

	// 仅对整体替换语义（O_TRUNC/O_CREATE）走临时文件；纯追加/原位读写保持直开，避免破坏 append 语义。
	var tmpPath string
	var inner gdav.File
	if isWrite && absPath != "" && flag&(os.O_TRUNC|os.O_CREATE) != 0 {
		tmp, err := createTempFileWithPerm(filepath.Dir(absPath), filepath.Base(absPath), perm)
		if err != nil {
			releaseOnError()
			return nil, err
		}
		tmpPath = tmp.Name()
		inner = tmp // *os.File 满足 gdav.File 全部方法
		if existed {
			// 覆盖已有文件应保留其权限位；否则 0600 的私有文件会被换成 0666。
			if err := os.Chmod(tmpPath, oldMode); err != nil {
				tmp.Close()
				os.Remove(tmpPath) // 已创建的临时文件必须在失败路径清理，否则残留可见垃圾
				releaseOnError()
				return nil, err
			}
		}
	} else {
		var err error
		inner, err = q.inner.OpenFile(ctx, name, flag, perm)
		if err != nil {
			releaseOnError()
			return nil, err
		}
	}

	if !isWrite || absPath == "" {
		// 读操作或无法解析 chroot 的写入：直接透传，不记账。
		return inner, nil
	}

	// 把配额状态快照到局部变量，避免闭包依赖 q。
	preflight := q.quotaBytes
	acct := q.accountID
	stateRef := q.state

	// SECURITY: chunked PUT 没有可信的 Content-Length，preflightPut 会跳过预检；
	// 这里按当前用量给出本次写入的净增量上限，在写入边界硬性中断，堵住配额绕过。
	allowedDelta := int64(-1) // -1 表示不限量
	if preflight > 0 {
		// used 已包含旧文件大小；覆盖写会在提交时释放 oldSize，因此本次允许的
		// 净增量是 quota-(used-oldSize)。原先多减一次 oldSize，导致配额内的覆盖
		// 写被误判超限（且 Close 曾用空临时文件覆盖原文件）。
		allowedDelta = preflight - (stateRef.Get(acct) - oldSize)
		if allowedDelta < 0 {
			allowedDelta = 0
		}
	}

	transfer, _ := ctx.Value(bodyTransferKey{}).(*bodyTransferState)
	qf := &quotaFile{
		File:         inner,
		absPath:      absPath,
		oldSize:      oldSize,
		tmpPath:      tmpPath,
		allowedDelta: allowedDelta,
		transfer:     transfer,
		unlock:       pathUnlock,
		onClose: func() error {
			info, statErr := os.Stat(absPath)
			if statErr != nil {
				// 文件可能已被其他途径删除，跳过记账。
				return nil
			}
			newSize := info.Size()
			delta := newSize - oldSize
			if delta == 0 {
				return nil
			}
			// 写入后校验：即使超出配额也只记录日志并接受文件，避免拒绝已落盘的数据。
			if preflight > 0 && stateRef.Get(acct)+delta > preflight {
				log.Printf("webdav-quota: account %s overshot quota by %d bytes (post-check); accepting file",
					acct, stateRef.Get(acct)+delta-preflight)
			}
			return stateRef.addDelta(acct, delta)
		},
	}
	return qf, nil
}

// RemoveAll 删除路径并扣减其删除前的字节总量；内层删除失败则不扣减计数。
func (q *quotaFileSystem) RemoveAll(ctx context.Context, name string) error {
	if q.readOnly {
		return errors.New("webdav: account is read-only")
	}
	if err := q.checkWriteAllowed(name); err != nil {
		return err
	}
	if q.hasProtectedDescendant(name) {
		return errors.New("webdav: cannot delete a directory containing server-protected files")
	}
	abs, inside := q.resolveInRoot(name)
	var removed int64
	if inside && q.state != nil {
		// walkSize→删除→扣减必须原子：两个并发 DELETE 会各自统计同一份数据，
		// 把用量扣减两次（可能直接扣到 0，掩盖他人仍占用的额度）。
		unlock := q.state.lockPath(q.accountID, abs)
		defer unlock()
	}
	if inside {
		removed, _ = walkSize(abs) // 忽略错误：部分和聊胜于无
	} else {
		// chroot 外的路径绝不记账。
		log.Printf("webdav-quota: refusing to account out-of-chroot delete %q", name)
	}
	if err := q.inner.RemoveAll(ctx, name); err != nil {
		return err
	}
	if inside && removed > 0 {
		if err := q.state.addDelta(q.accountID, -removed); err != nil {
			log.Printf("webdav-quota: account %s RemoveAll accounting failed: %v", q.accountID, err)
		}
	}
	return nil
}

// Rename 在同一 root 内改名（大小不变，不计配额）。
func (q *quotaFileSystem) Rename(ctx context.Context, oldName, newName string) error {
	if q.readOnly {
		return errors.New("webdav: account is read-only")
	}
	if err := q.checkWriteAllowed(oldName); err != nil {
		return err
	}
	if err := q.checkWriteAllowed(newName); err != nil {
		return err
	}
	return q.inner.Rename(ctx, oldName, newName)
}

// Stat 透传元数据查询；服务器私有文件与 .ghs.yml 以 404 拒绝，不向客户端确认其存在。
func (q *quotaFileSystem) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if err := q.checkReadAllowed(name); err != nil {
		return nil, readDenied("stat", name)
	}
	return q.inner.Stat(ctx, name)
}

// quotaFile 包装 webdav.File，Close 时对账字节差；tmpPath 非空表示走临时文件，Close 负责改名替换目标。
// writeErr 或 transfer（请求体传输失败标记）任一命中，都丢弃临时文件而非把残缺内容提交到目标路径。
// allowedDelta 是本次写入允许的最大净增量（配额-已用-旧文件大小），-1 表示不限量：
// chunked PUT 等无法预检的写入在此处被硬性截断，超出部分不落盘。
type quotaFile struct {
	gdav.File
	absPath      string
	oldSize      int64
	tmpPath      string
	allowedDelta int64
	written      int64
	transfer     *bodyTransferState
	onClose      func() error
	unlock       func()
	closed       bool
	writeErr     error
}

// Write 转发底层写入并记录首个错误，供 Close 决定是否提交。
// 达到 allowedDelta 边界后返回 ErrInsufficientCapacity，Close 据此丢弃临时文件，
// 已写入的部分不会提交到目标路径，也不会计入用量。
func (f *quotaFile) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	remaining := int64(len(p))
	if f.allowedDelta >= 0 {
		remaining = f.allowedDelta - f.written
		if remaining <= 0 {
			// 必须记录 writeErr：否则 Close 会把 0 字节临时文件 rename 到目标路径，
			// 静默清空原文件（Coverity/CL-2024 类数据丢失）。
			f.writeErr = ErrInsufficientCapacity
			return 0, ErrInsufficientCapacity
		}
		if remaining < int64(len(p)) {
			n, err := f.File.Write(p[:remaining])
			f.written += int64(n)
			if err != nil && f.writeErr == nil {
				f.writeErr = err
			}
			if err == nil {
				err = ErrInsufficientCapacity
				if f.writeErr == nil {
					f.writeErr = err
				}
			}
			return n, err
		}
	}
	n, err := f.File.Write(p)
	f.written += int64(n)
	if err != nil && f.writeErr == nil {
		f.writeErr = err
	}
	return n, err
}

// Close 关闭内层文件，提交或丢弃写入，最后执行延迟记账。
func (f *quotaFile) Close() error {
	err := f.File.Close()
	if f.closed {
		return err
	}
	f.closed = true
	if f.unlock != nil {
		// 记账完成后再释放路径锁（defer 在 return 前执行）。
		defer f.unlock()
	}

	if f.writeErr != nil || f.transfer.transferFailed() {
		// 写入失败或请求体传输中断：丢弃临时文件，目标文件保持原样。
		if f.tmpPath != "" {
			os.Remove(f.tmpPath)
		}
		if f.writeErr != nil {
			return f.writeErr
		}
		return errors.New("webdav: request body transfer failed")
	}
	if f.tmpPath != "" {
		if err != nil {
			os.Remove(f.tmpPath)
			return err
		}
		if rerr := os.Rename(f.tmpPath, f.absPath); rerr != nil {
			os.Remove(f.tmpPath)
			return rerr
		}
	} else if err != nil {
		return err
	}

	if f.onClose != nil {
		if accErr := f.onClose(); accErr != nil && err == nil {
			err = accErr
		}
	}
	return err
}

// resolveInRoot 把 name 拼到账号 chroot 上并报告结果是否仍在其内。
// 切勿二次解码 name：net/http 已对 r.URL.Path 做过百分号解码，再解一次会让记账路径与内层 FS 操作的路径不一致。
func (q *quotaFileSystem) resolveInRoot(name string) (string, bool) {
	joined := filepath.Join(q.root, filepath.FromSlash(name))
	return joined, isUnderDir(joined, q.root)
}

// isUnderDir 判断 path 是 dir 本身还是其子孙。
func isUnderDir(path, dir string) bool {
	cleanDir := filepath.Clean(dir)
	cleanPath := filepath.Clean(path)
	if cleanPath == cleanDir {
		return true
	}
	return strings.HasPrefix(cleanPath+string(filepath.Separator),
		cleanDir+string(filepath.Separator))
}

// stripDavPrefix 从 URL 路径剥掉 "/dav/" 前缀；不是该前缀下的路径返回 false。
func stripDavPrefix(p string) (string, bool) {
	const prefix = "/dav/"
	switch {
	case strings.HasPrefix(p, prefix):
		return strings.TrimPrefix(p, prefix), true
	case p == "/dav":
		return "", true
	}
	return "", false
}

// bodyTransferState 跟踪 PUT 请求体的传输是否失败。失败发生在读取侧（客户端中断），
// 不经过 File.Write，由 ServeHTTP 包装请求体记录，Close 据此丢弃临时文件。
type bodyTransferState struct {
	failed atomic.Bool
}

func (b *bodyTransferState) markFailed() { b.failed.Store(true) }
func (b *bodyTransferState) transferFailed() bool {
	return b != nil && b.failed.Load()
}

// bodyTransferKey 是 bodyTransferState 在请求 context 中的键。
type bodyTransferKey struct{}

// putOldSizeInfo 由 ServeHTTP 在 preflightPut 后注入请求 context：PUT 目标的绝对路径与覆盖前大小。
// OpenFile 复用该值省去重复 stat；路径不一致时退回自行 stat。
type putOldSizeInfo struct {
	absPath string
	size    int64
}

type putOldSizeKey struct{}

// errorTrackingBody 包装请求体，任何非 EOF 的读取错误都回调 onErr。
type errorTrackingBody struct {
	rc    io.ReadCloser
	onErr func()
}

func (b *errorTrackingBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.onErr()
	}
	return n, err
}

func (b *errorTrackingBody) Close() error { return b.rc.Close() }

// handleSameFileCopy 拦截目标与源为同一文件的 COPY（Windows 大小写变体最常见）：
// x/net/webdav 对已存在目标先 RemoveAll 再重建，会丢掉唯一副本；按 RFC 4918 §9.8.4 返回 403 且不动数据。
// 其余 COPY 返回 false，交回底层 handler 按标准语义处理。
func (q *quotaFileSystem) handleSameFileCopy(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != "COPY" {
		return false
	}
	src, ok := stripDavPrefix(r.URL.Path)
	if !ok {
		return false
	}
	dstURL, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || dstURL.Path == "" {
		return false // 目标头非法，交给 gdav 返回 400
	}
	if dstURL.Host != "" && dstURL.Host != r.Host {
		return false // 跨主机目标，交给 gdav 按标准返回 502
	}
	dst, ok := stripDavPrefix(dstURL.Path)
	if !ok {
		return false // 跨 chroot 的目标，交给 gdav 报错
	}
	if dst == src {
		return false // gdav 已按 RFC 对 dst==src 返回 403
	}

	srcAbs, srcInside := q.resolveInRoot(src)
	dstAbs, dstInside := q.resolveInRoot(dst)
	if !srcInside || !dstInside {
		return false
	}
	srcInfo, err := os.Stat(srcAbs)
	if err != nil {
		return false // 源不存在，交给 gdav 返回 404
	}
	// 目录 COPY 到自身子树会让 gdav 递归 1000 层（每层再复制），单请求即可
	// 创建海量目录并返回 500；RFC 4918 也禁止该操作。根目录同样适用：
	// 任何目标都在根之下，先做子树判断再让根跳过同文件检查。
	if srcInfo.IsDir() && isUnderDir(dstAbs, srcAbs) {
		http.Error(w, "cannot copy a directory into its own subtree", http.StatusForbidden)
		return true
	}
	if srcInfo.IsDir() && q.hasProtectedDescendant(src) {
		http.Error(w, "cannot copy a directory containing server-protected files", http.StatusForbidden)
		return true
	}
	// chroot 根（"." 等解析到根的形式）不参与同文件判定，交回 gdav 由其
	// Dir 层根守卫处理。
	if filepath.Clean(srcAbs) == filepath.Clean(q.root) ||
		filepath.Clean(dstAbs) == filepath.Clean(q.root) {
		return false
	}
	dstInfo, err := os.Stat(dstAbs)
	if err != nil {
		return false // 目标不存在，属正常 COPY
	}
	if !os.SameFile(srcInfo, dstInfo) {
		return false
	}
	http.Error(w, "cannot copy a resource onto itself", http.StatusForbidden)
	return true
}

// handleMove 以安全语义处理全部 MOVE：x/net/webdav 先删目标再 Rename，中途失败会销毁或掏空目标目录。
// 同一文件（大小写改名）直接 Rename；目标存在且 Overwrite:T 时先把目标挪到同目录临时名，
// 搬入成功后清理、失败放回；目标不存在则普通 Rename。返回 true 表示已完整处理请求。
// 与 gdav 的偏差：不校验 Lock token（单管理员模型兜底）；目录与文件类型互换返回 403 而非先删后建。
func (q *quotaFileSystem) handleMove(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != "MOVE" {
		return false
	}
	src, ok := stripDavPrefix(r.URL.Path)
	if !ok {
		return false
	}
	dstURL, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || dstURL.Path == "" {
		return false // 目标头非法，交给 gdav 返回 400
	}
	if dstURL.Host != "" && dstURL.Host != r.Host {
		return false // 跨主机目标，交给 gdav 按标准返回 502
	}
	dst, ok := stripDavPrefix(dstURL.Path)
	if !ok {
		return false // 跨 chroot 的目标，交给 gdav 报错
	}
	if dst == src {
		http.Error(w, "source and destination are the same", http.StatusForbidden)
		return true
	}
	// 账号 chroot 根本身不可被改名或作为目标。
	if src == "" || dst == "" {
		http.Error(w, "cannot move the collection root", http.StatusForbidden)
		return true
	}
	if q.readOnly {
		http.Error(w, "webdav: account is read-only", http.StatusForbidden)
		return true
	}
	if err := q.checkWriteAllowed(src); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return true
	}
	if err := q.checkWriteAllowed(dst); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return true
	}

	srcAbs, srcInside := q.resolveInRoot(src)
	dstAbs, dstInside := q.resolveInRoot(dst)
	// chroot 根本身（解析到根的等价形式）不可作为 MOVE 的源或目标，否则挪走根会在共享目录上开窗。
	if !srcInside || !dstInside ||
		filepath.Clean(srcAbs) == filepath.Clean(q.root) ||
		filepath.Clean(dstAbs) == filepath.Clean(q.root) {
		http.Error(w, "invalid move source or destination", http.StatusBadRequest)
		return true
	}
	// 不允许把目录移动进它自己的子树（否则 Rename 部分完成后形成环）。
	if filepath.Clean(dstAbs) != filepath.Clean(srcAbs) && isUnderDir(dstAbs, srcAbs) {
		http.Error(w, "cannot move a collection into itself", http.StatusConflict)
		return true
	}

	// MOVE 绕过 gdav 的 OpenFile/RemoveAll，必须自己持有路径锁，否则与并发
	// PUT/DELETE 交错时按旧快照统计，用量会漂移。按路径字典序取锁避免死锁。
	if q.state != nil {
		first, second := filepath.Clean(srcAbs), filepath.Clean(dstAbs)
		if second < first {
			first, second = second, first
		}
		unlockFirst := q.state.lockPath(q.accountID, first)
		defer unlockFirst()
		if second != first {
			unlockSecond := q.state.lockPath(q.accountID, second)
			defer unlockSecond()
		}
	}

	srcInfo, err := os.Stat(srcAbs)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
		return true
	}
	if srcInfo.IsDir() && q.hasProtectedDescendant(src) {
		http.Error(w, "cannot move a directory containing server-protected files", http.StatusForbidden)
		return true
	}

	created := false
	var aside string
	dstInfo, dstErr := os.Stat(dstAbs)
	if dstErr == nil {
		if os.SameFile(srcInfo, dstInfo) {
			// 大小写改名等同一文件场景：直接改名，不做任何删除。
			if err := os.Rename(srcAbs, dstAbs); err != nil {
				log.Printf("webdav: same-file rename %q -> %q failed: %v", src, dst, err)
				http.Error(w, "move failed", http.StatusForbidden)
				return true
			}
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		// 覆盖目标目录会随 aside 清理一并删除其中的 .ghs.yml/DB，必须先拒绝。
		if dstInfo.IsDir() && q.hasProtectedDescendant(dst) {
			http.Error(w, "cannot overwrite a directory containing server-protected files", http.StatusForbidden)
			return true
		}
		if r.Header.Get("Overwrite") != "T" {
			http.Error(w, "destination exists", http.StatusPreconditionFailed)
			return true
		}
		// 先把既有目标原子地挪走（而非删除），搬入失败时原样放回。
		aside, err = reserveTempName(dstAbs)
		if err != nil {
			http.Error(w, "move failed", http.StatusInternalServerError)
			return true
		}
		if err := os.Rename(dstAbs, aside); err != nil {
			os.Remove(aside)
			log.Printf("webdav: stashing existing destination %q failed: %v", dst, err)
			http.Error(w, "move failed", http.StatusForbidden)
			return true
		}
	} else {
		created = true
	}

	if err := os.Rename(srcAbs, dstAbs); err != nil {
		if aside != "" {
			// 回滚：把原目标放回原位；失败时旧目标仍在 aside 临时名下，日志留痕供人工恢复。
			if rbErr := os.Rename(aside, dstAbs); rbErr != nil {
				log.Printf("webdav: ROLLBACK FAILED for move %q -> %q: %v (old destination preserved at %q)",
					src, dst, rbErr, aside)
			}
		}
		log.Printf("webdav: move %q -> %q failed: %v", src, dst, err)
		http.Error(w, "move failed", http.StatusForbidden)
		return true
	}
	if aside != "" {
		// 被替换的旧目标此刻才真正删除；其字节数需从账号用量中扣回。
		if removed, _ := walkSize(aside); removed > 0 {
			if derr := q.state.addDelta(q.accountID, -removed); derr != nil {
				log.Printf("webdav-quota: account %s move-replace accounting failed: %v", q.accountID, derr)
			}
		}
		os.RemoveAll(aside)
	}
	if created {
		w.WriteHeader(http.StatusCreated)
		return true
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// reserveTempName 在 target 同目录预留一个不存在的临时路径，供「先挪走目标」使用。
func reserveTempName(target string) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".davmove-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	os.Remove(name)
	return name, nil
}

// isAccessConfNameWindows 判断 base 是否为 .ghs.yml 的 Windows 等价名
// （名字归一化 + 大小写不敏感 + 8.3 短名 GHS~1.YML），封住尾点与 ADS 等与原文件同体的变体。
func isAccessConfNameWindows(base string) bool {
	base = util.WindowsNormaliseName(base)
	if strings.EqualFold(base, ".ghs.yml") {
		return true
	}
	// 8.3 短名模式：<前缀>~<数字>.<3 位扩展名>；.ghs.yml 的短名形如 GHS~1.YML。
	// 先确认原串含 '~'，避免为每个普通文件名分配大写副本；长度/索引以折叠后为准。
	if strings.IndexByte(base, '~') < 0 {
		return false
	}
	upper := strings.ToUpper(base)
	idx := strings.IndexByte(upper, '~')
	if idx <= 0 || idx > 7 {
		return false
	}
	rest := upper[idx+1:]
	dot := strings.IndexByte(rest, '.')
	if dot < 1 {
		return false
	}
	digits := rest[:dot]
	if digits == "" {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	ext := rest[dot+1:]
	return ext == "YML" || ext == "YAML"
}

// checkWriteAllowed 实施账号写限制：.ghs.yml（HTTP 访问控制文件）与服务器私有文件（DB/FRP 密钥）
// 无论 ProtectSystemFiles 开关如何都禁止写入；开启开关时系统文件与点文件同样受保护。
func (q *quotaFileSystem) checkWriteAllowed(name string) error {
	base := filepath.Base(filepath.FromSlash(name))
	if isAccessConfNameWindows(base) {
		return errors.New("webdav: .ghs.yml is protected")
	}
	if isServerStateNameWebdav(base) {
		return fmt.Errorf("webdav: %q is a protected system file", base)
	}
	if q.protectSystemFiles && isProtectedFilename(base) {
		return fmt.Errorf("webdav: %q is a protected system file", base)
	}
	return nil
}

// hasProtectedDescendant 判断目录（含任意深度）内是否有受保护的私有文件。
// 删除/MOVE/COPY 目录时只按 basename 检查会把 .ghs.yml 或服务器 DB 一并带走。
func (q *quotaFileSystem) hasProtectedDescendant(name string) bool {
	abs, inside := q.resolveInRoot(name)
	if !inside {
		return false
	}
	info, err := os.Lstat(abs)
	if err != nil || !info.IsDir() {
		return false
	}
	found := false
	_ = filepath.WalkDir(abs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == abs {
			return nil
		}
		base := d.Name()
		if isAccessConfNameWindows(base) || isServerStateNameWebdav(base) ||
			(q.protectSystemFiles && isProtectedFilename(base)) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// checkReadAllowed 与 ProtectSystemFiles 开关无关地拦截经 WebDAV 读取服务器私有文件与 .ghs.yml。
// 调用方把错误包装成 os.ErrNotExist 形式，不向客户端确认文件存在。
func (q *quotaFileSystem) checkReadAllowed(name string) error {
	base := filepath.Base(filepath.FromSlash(name))
	if isAccessConfNameWindows(base) || isServerStateNameWebdav(base) {
		return errProtectedRead
	}
	return nil
}

// errProtectedRead 表示目标属于服务器私有文件，以 ErrNotExist 语义呈现使 gdav 返回 404 而非 403。
var errProtectedRead = errors.New("webdav: protected system file")

// readDenied 返回伪装成「路径不存在」的错误，隐藏受保护文件的存在性。
func readDenied(op, name string) error {
	return &os.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
}

// quotaContext 是 ServeHTTP 暂存、handlePropfindRoot 读取的每请求配额快照。
type quotaContext struct {
	accountID  string
	quotaBytes int64
	root       string // 账号 chroot 的绝对文件系统路径
}

var quotaRequestContext sync.Map

// setQuotaContext 为 r 安装配额上下文；调用方必须 defer clearQuotaContext(r) 以防泄漏。
func setQuotaContext(r *http.Request, ctx quotaContext) {
	quotaRequestContext.Store(r, ctx)
}

// clearQuotaContext 移除 r 的配额上下文，可重复调用。
func clearQuotaContext(r *http.Request) {
	quotaRequestContext.Delete(r)
}

// getQuotaContext 返回 r 的配额上下文；未设置时返回零值（由调用方自行处理）。
func getQuotaContext(r *http.Request) quotaContext {
	v, ok := quotaRequestContext.Load(r)
	if !ok {
		return quotaContext{}
	}
	return v.(quotaContext)
}

// davHref 返回 PROPFIND 响应使用的规范 href，按 RFC 4918 § 8.3 始终以斜杠结尾。
func (s *WebdavServer) davHref() string {
	return "/dav/"
}

// handlePropfindRoot 处理 WebDAV 根上的 PROPFIND，返回带配额属性（RFC 4331）的 207 multistatus；忽略请求体，让发空体的客户端（Windows 资源管理器、RaiDrive）也能成功。
func (s *WebdavServer) handlePropfindRoot(w http.ResponseWriter, r *http.Request) {
	depth := parseDepthHeader(r.Header.Get("Depth"))
	if depth > 1 {
		depth = 1 // RFC 4918 禁止在未声明 children-infinity 时使用 infinity
	}

	qctx := getQuotaContext(r)

	used := int64(0)
	if s.usage != nil {
		used = s.usage.Get(qctx.accountID)
	}
	quota := qctx.quotaBytes
	root := qctx.root

	rootInfo, err := os.Stat(root)
	if err != nil {
		http.Error(w, "root not accessible", http.StatusInternalServerError)
		return
	}

	var children []childInfo
	if depth == 1 {
		entries, readErr := os.ReadDir(root)
		if readErr != nil {
			http.Error(w, "cannot list root", http.StatusInternalServerError)
			return
		}
		for _, e := range entries {
			info, infoErr := e.Info()
			if infoErr != nil {
				continue
			}
			// 与其他读通道对齐：服务器私有文件与 .ghs.yml 等价名一律 404 伪装，
			// 不经此处过滤会把存在性/大小/mtime 泄露给任意账号（L4）。
			if isServerStateNameWebdav(e.Name()) || isAccessConfNameWindows(e.Name()) {
				continue
			}
			children = append(children, childInfo{
				name:    e.Name(),
				size:    info.Size(),
				modTime: info.ModTime(),
				isDir:   e.IsDir(),
			})
		}
	}

	ms := buildMultistatusResponse(
		s.davHref(), rootInfo, used, quota, children,
	)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("DAV", "1, 2")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(xml.Header))
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(ms); err != nil {
		log.Printf("webdav-quota: PROPFIND encode error: %v", err)
	}
	_, _ = io.WriteString(w, "\n")
}

// parseDepthHeader 把 Depth 头转成 int（RFC 4918：0/1/infinity）。
func parseDepthHeader(v string) int {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1":
		return 1
	case "infinity":
		return 2 // "一直向下"的哨兵值；调用方反正会截断到 1
	default:
		return 0
	}
}

// Multistatus XML 类型（RFC 4918 / RFC 4331）。
type msResponse struct {
	XMLName   xml.Name     `xml:"D:response"`
	Href      string       `xml:"D:href"`
	Propstats []msPropstat `xml:"D:propstat"`
}

type msPropstat struct {
	XMLName xml.Name `xml:"D:propstat"`
	Prop    msProp   `xml:"D:prop"`
	Status  string   `xml:"D:status"`
}

type msProp struct {
	Resourcetype     msResourcetype `xml:"D:resourcetype"`
	DisplayName      string         `xml:"D:displayname,omitempty"`
	CreationDate     string         `xml:"D:creationdate,omitempty"`
	GetLastModified  string         `xml:"D:getlastmodified,omitempty"`
	GetContentLength *int64         `xml:"D:getcontentlength,omitempty"`
	GetContentType   string         `xml:"D:getcontenttype,omitempty"`
	GetEtag          string         `xml:"D:getetag,omitempty"`
	SupportedLock    string         `xml:"D:supportedlock,omitempty"`
	QuotaUsedBytes   *int64         `xml:"D:quota-used-bytes,omitempty"`
	QuotaAvailBytes  *int64         `xml:"D:quota-available-bytes,omitempty"`
}

type msResourcetype struct {
	XMLName    xml.Name  `xml:"D:resourcetype"`
	Collection *struct{} `xml:"D:collection,omitempty"`
}

type msMultistatus struct {
	XMLName   xml.Name     `xml:"D:multistatus"`
	DAVNS     string       `xml:"xmlns:D,attr"`
	Responses []msResponse `xml:"D:response"`
}

// childInfo 是 depth-1 子项列表所需的 os.FileInfo 精简版。
type childInfo struct {
	name    string
	size    int64
	modTime time.Time
	isDir   bool
}

// buildMultistatusResponse 组装 207 响应体。
func buildMultistatusResponse(
	rootHref string,
	rootInfo os.FileInfo,
	used, quota int64,
	children []childInfo,
) msMultistatus {
	rootProps := msProp{
		Resourcetype:    msResourcetype{Collection: &struct{}{}},
		DisplayName:     rootInfo.Name(),
		CreationDate:    rootInfo.ModTime().UTC().Format(time.RFC3339),
		GetLastModified: formatHTTPDate(rootInfo.ModTime()),
		SupportedLock:   "",
	}
	if quota > 0 {
		u := used
		rootProps.QuotaUsedBytes = &u
		avail := quota - used
		if avail < 0 {
			avail = 0
		}
		rootProps.QuotaAvailBytes = &avail
	}
	rootResp := msResponse{
		Href: rootHref,
		Propstats: []msPropstat{{
			Prop:   rootProps,
			Status: "HTTP/1.1 200 OK",
		}},
	}

	responses := []msResponse{rootResp}
	for _, c := range children {
		href := strings.TrimRight(rootHref, "/") + "/" + urlPathEscape(c.name)
		props := msProp{
			Resourcetype:    msResourcetype{}, // 空表示普通文件或非集合
			DisplayName:     c.name,
			CreationDate:    c.modTime.UTC().Format(time.RFC3339),
			GetLastModified: formatHTTPDate(c.modTime),
			GetEtag:         weakEtag(c.modTime, c.size),
		}
		if !c.isDir {
			size := c.size
			props.GetContentLength = &size
		} else {
			props.Resourcetype = msResourcetype{Collection: &struct{}{}}
		}
		responses = append(responses, msResponse{
			Href: href,
			Propstats: []msPropstat{{
				Prop:   props,
				Status: "HTTP/1.1 200 OK",
			}},
		})
	}

	return msMultistatus{
		DAVNS:     "DAV:",
		Responses: responses,
	}
}

// formatHTTPDate 返回适合 DAV:getlastmodified 的 RFC 1123 日期。
func formatHTTPDate(t time.Time) string {
	return t.UTC().Format(http.TimeFormat)
}

// weakEtag 生成 "W/<unix>-<size>" 形式的弱校验标签，足够满足只需变更检测的客户端。
func weakEtag(t time.Time, size int64) string {
	return fmt.Sprintf(`W/"%x-%x"`, t.Unix(), size)
}

// isWebdavRootPath 判断 p 是否为 WebDAV 挂载根（带不带结尾斜杠均可），供 ServeHTTP 决定是否自行处理该请求。
func isWebdavRootPath(p string) bool {
	trimmed := strings.TrimRight(p, "/")
	return trimmed == "" || trimmed == "/dav"
}

// preflightQuota 在写入 contentLength 字节会超出配额时返回 ErrInsufficientCapacity；未设配额或长度未知时返回 nil。
func preflightQuota(used, quotaBytes, oldSize, contentLength int64) error {
	if quotaBytes <= 0 {
		return nil
	}
	if contentLength < 0 {
		// 长度未知，交给写入后校验兜底。
		return nil
	}
	after := used - oldSize + contentLength
	if after < 0 {
		// 文件在缩小。
		return nil
	}
	if after > quotaBytes {
		return ErrInsufficientCapacity
	}
	return nil
}

// urlPathEscape 自实现路径转义，避免净引入 net/url（纯路径测试中会形成导入环）。
func urlPathEscape(s string) string {
	const safe = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.~"
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c > 0x7f || strings.IndexByte(safe, c) < 0 {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}
