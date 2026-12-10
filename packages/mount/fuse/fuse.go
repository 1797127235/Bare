// Package fuse 通过真实的 Linux FUSE 挂载提供 vfs 投影
// （hanwen/go-fuse，纯 Go）。静态能力（tools/resources/skills）直接从内存提供；
// 活状态（context/、meter、trace/）由 daemon 的状态目录承载，
// 因此 FUSE 回调保持微秒级，且不会阻塞在治理逻辑上（设计 §4.2 快慢分离）。
//
// 挂上 contextguard 后，transcript 的写入会在两条路径上被拦截
// （原地 Flush 与 sed 风格的 Rename），提交前校验，提交后生成快照（设计 §4.3）。
package fuse

import (
	"bytes"
	"context"
	"errors"
	"hash/fnv"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/1797127235/bare/packages/agent/contextguard"
	"github.com/1797127235/bare/packages/mount/vfs"
	gofs "github.com/hanwen/go-fuse/v2/fs"
	gfuse "github.com/hanwen/go-fuse/v2/fuse"
)

// liveNames 是由 daemon 状态目录提供的顶层条目。
var liveNames = map[string]bool{"context": true, "meter": true, "trace": true}

// Server 是一个已挂载的 FUSE 文件系统。
type Server struct{ srv *gfuse.Server }

// Mount 把混合树挂载到 target。contextDir 承载 context/（按会话持久化），
// stateDir 承载 meter/trace（临时的活状态）；guard 可以为 nil
// （关闭上下文保护 = 裸透传）。
func Mount(target string, tree *vfs.Node, contextDir, stateDir string, guard *contextguard.Guard) (*Server, error) {
	zero := time.Duration(0)
	opts := &gofs.Options{
		MountOptions: gfuse.MountOptions{
			FsName:  "bare",
			Name:    "bare",
			Options: []string{"default_permissions"},
		},
		EntryTimeout: &zero,
		AttrTimeout:  &zero,
		Logger:       log.New(io.Discard, "", 0),
	}
	if os.Getenv("BARE_FUSE_DEBUG") != "" {
		opts.Debug = true
		opts.Logger = log.New(os.Stderr, "bare-fuse: ", log.LstdFlags)
	}
	root := &rootNode{tree: tree, contextDir: contextDir, stateDir: stateDir, guard: guard}
	srv, err := gofs.Mount(target, root, opts)
	if err != nil {
		return nil, err
	}
	return &Server{srv: srv}, nil
}

// Unmount 卸载文件系统（会阻塞，直到正在处理的请求结束）。
func (s *Server) Unmount() error { return s.srv.Unmount() }

// Wait 阻塞到服务端停止服务。
func (s *Server) Wait() { s.srv.Wait() }

// --- root：把活名称路由到磁盘节点，其余路由到内存节点 ---

type rootNode struct {
	gofs.Inode
	tree       *vfs.Node
	contextDir string
	stateDir   string
	guard      *contextguard.Guard
}

func (r *rootNode) Lookup(ctx context.Context, name string, out *gfuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	if liveNames[name] {
		p := filepath.Join(r.stateDir, name)
		if name == "context" {
			p = r.contextDir
		}
		st, err := os.Lstat(p)
		if err != nil {
			return nil, syscall.ENOENT
		}
		n := &liveNode{path: p, contextDir: r.contextDir, stateDir: r.stateDir, guard: r.guard}
		return r.NewInode(ctx, n, statAttr(p, st)), 0
	}
	for _, c := range r.tree.Children {
		if c.Name == name {
			return r.NewInode(ctx, &staticNode{n: c, path: "/" + name}, staticAttr("/"+name, c)), 0
		}
	}
	return nil, syscall.ENOENT
}

func (r *rootNode) Readdir(context.Context) (gofs.DirStream, syscall.Errno) {
	var entries []gfuse.DirEntry
	for _, c := range r.tree.Children {
		entries = append(entries, gfuse.DirEntry{Name: c.Name, Mode: modeBits(c), Ino: ino("s:/" + c.Name)})
	}
	return gofs.NewListDirStream(entries), 0
}

func (r *rootNode) Getattr(_ context.Context, _ gofs.FileHandle, out *gfuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFDIR | 0755
	out.Uid, out.Gid = uint32(os.Getuid()), uint32(os.Getgid())
	out.Nlink = 2
	out.SetTimeout(0)
	return 0
}

// --- 静态节点：内存中的能力投影（只读） ---

type staticNode struct {
	gofs.Inode
	n    *vfs.Node
	path string
}

func (s *staticNode) Lookup(ctx context.Context, name string, out *gfuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	if !s.n.IsDir() {
		return nil, syscall.ENOTDIR
	}
	for _, c := range s.n.Children {
		if c.Name == name {
			p := s.path + "/" + name
			return s.NewInode(ctx, &staticNode{n: c, path: p}, staticAttr(p, c)), 0
		}
	}
	return nil, syscall.ENOENT
}

func (s *staticNode) Readdir(context.Context) (gofs.DirStream, syscall.Errno) {
	var entries []gfuse.DirEntry
	for _, c := range s.n.Children {
		entries = append(entries, gfuse.DirEntry{Name: c.Name, Mode: modeBits(c), Ino: ino("s:" + s.path + "/" + c.Name)})
	}
	return gofs.NewListDirStream(entries), 0
}

type readHandle struct {
	data []byte
}

func (s *staticNode) Getattr(ctx context.Context, fh gofs.FileHandle, out *gfuse.AttrOut) syscall.Errno {
	out.Mode = modeBits(s.n)
	switch h := fh.(type) {
	case *readHandle:
		out.Size = uint64(len(h.data))
	default:
		if s.n.Read != nil {
			if data, err := s.n.Read(ctx); err == nil {
				out.Size = uint64(len(data))
			} else {
				out.Size = uint64(len(s.n.Data))
			}
		} else {
			out.Size = uint64(len(s.n.Data))
		}
	}
	out.Uid, out.Gid = uint32(os.Getuid()), uint32(os.Getgid())
	out.Nlink = 1
	if s.n.IsDir() {
		out.Nlink = 2
	}
	out.SetTimeout(0)
	return 0
}

func (s *staticNode) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR) != 0 {
		return nil, 0, syscall.EROFS
	}
	if s.n.Read != nil {
		// 打开时取一份快照挂在只读句柄上，确保单次打开读到的内容前后一致，
		// 同时又能拿到工具调用清缓存后的最新资料。
		data, err := s.n.Read(ctx)
		if err != nil {
			return nil, 0, syscall.EIO
		}
		return &readHandle{data: data}, gfuse.FOPEN_DIRECT_IO, 0
	}
	return nil, gfuse.FOPEN_DIRECT_IO, 0
}

func (s *staticNode) Read(_ context.Context, fh gofs.FileHandle, dest []byte, off int64) (gfuse.ReadResult, syscall.Errno) {
	if h, ok := fh.(*readHandle); ok {
		return sliceResult(h.data, dest, off), 0
	}
	return sliceResult(s.n.Data, dest, off), 0
}

// --- 活节点：磁盘承载的状态（meter、trace/、context/） ---

type liveNode struct {
	gofs.Inode
	path       string
	contextDir string
	stateDir   string
	guard      *contextguard.Guard

	// 内核会把 O_TRUNC 拆成不带 O_TRUNC 的 OPEN，再加一次无句柄的
	// SETATTR(size)（go-fuse 没有协商原子 O_TRUNC）。因此无句柄的
	// truncate 会作用在当前写句柄的缓冲区上，校验发生在 Flush，
	// 绝不会落在中间的“空状态”上。没有活动句柄时（裸 truncate(1)），
	// 先暂存为 pending，等下一次 Read 再落定。
	mu         sync.Mutex
	handles    map[*liveHandle]struct{}
	pending    []byte
	hasPending bool
}

type liveHandle struct {
	path     string
	buf      []byte
	append   bool
	didFlush bool
	flushed  []byte // 最近一次提交的内容；用于对 dup 后的 fd 上重复的 FLUSH 去重
}

func (l *liveNode) transcriptPath() string {
	return filepath.Join(l.contextDir, "transcript.md")
}

// dirKind 分类变更规则：context 允许受控的临时文件，
// snapshots 和 trace 由 daemon 管理，通过挂载点不可变。
func (l *liveNode) dirKind() string {
	contextDir := l.contextDir
	snapshots := filepath.Join(contextDir, "snapshots")
	trace := filepath.Join(l.stateDir, "trace")
	switch {
	case l.path == contextDir:
		return "context"
	case l.path == snapshots || strings.HasPrefix(l.path, snapshots+string(filepath.Separator)):
		return "snapshots"
	case l.path == trace || strings.HasPrefix(l.path, trace+string(filepath.Separator)):
		return "trace"
	default:
		return "other"
	}
}

func (l *liveNode) Lookup(ctx context.Context, name string, out *gfuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	p := filepath.Join(l.path, name)
	st, err := os.Lstat(p)
	if err != nil {
		return nil, syscall.ENOENT
	}
	n := &liveNode{path: p, contextDir: l.contextDir, stateDir: l.stateDir, guard: l.guard}
	return l.NewInode(ctx, n, statAttr(p, st)), 0
}

func (l *liveNode) Readdir(context.Context) (gofs.DirStream, syscall.Errno) {
	des, err := os.ReadDir(l.path)
	if err != nil {
		return nil, syscall.EIO
	}
	var entries []gfuse.DirEntry
	for _, de := range des {
		mode := uint32(syscall.S_IFREG)
		if de.IsDir() {
			mode = syscall.S_IFDIR
		}
		entries = append(entries, gfuse.DirEntry{Name: de.Name(), Mode: mode, Ino: ino("l:" + filepath.Join(l.path, de.Name()))})
	}
	return gofs.NewListDirStream(entries), 0
}

func (l *liveNode) Getattr(_ context.Context, fh gofs.FileHandle, out *gfuse.AttrOut) syscall.Errno {
	st, err := os.Lstat(l.path)
	if err != nil {
		return syscall.ENOENT
	}
	out.FromStat(st.Sys().(*syscall.Stat_t))
	if h, ok := fh.(*liveHandle); ok {
		out.Size = uint64(len(h.buf))
	}
	out.SetTimeout(0)
	return 0
}

func (l *liveNode) Open(_ context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR) != 0 {
		if l.dirKind() == "snapshots" || l.dirKind() == "trace" {
			return nil, 0, syscall.EROFS
		}
		buf, err := os.ReadFile(l.path)
		if err != nil {
			return nil, 0, syscall.EIO
		}
		l.mu.Lock()
		if flags&syscall.O_TRUNC != 0 {
			buf = nil
			l.hasPending = false
		} else if l.hasPending {
			buf = l.pending
			l.hasPending = false
		}
		h := &liveHandle{path: l.path, buf: buf, append: flags&syscall.O_APPEND != 0}
		if l.handles == nil {
			l.handles = map[*liveHandle]struct{}{}
		}
		l.handles[h] = struct{}{}
		l.mu.Unlock()
		return h, gfuse.FOPEN_DIRECT_IO, 0
	}
	return nil, gfuse.FOPEN_DIRECT_IO, 0
}

// Release 丢弃写句柄，让后续无句柄 truncate 暂存为 pending，
// 而不是去碰一个已经失效的缓冲区。
func (l *liveNode) Release(_ context.Context, fh gofs.FileHandle) syscall.Errno {
	if h, ok := fh.(*liveHandle); ok {
		l.mu.Lock()
		delete(l.handles, h)
		l.mu.Unlock()
	}
	return 0
}

func (l *liveNode) Read(_ context.Context, fh gofs.FileHandle, dest []byte, off int64) (gfuse.ReadResult, syscall.Errno) {
	if h, ok := fh.(*liveHandle); ok {
		return sliceResult(h.buf, dest, off), 0
	}
	// 读取前先把裸 truncate（SETATTR 后没有 open）落定。
	l.mu.Lock()
	if l.hasPending && l.guard != nil && l.path == l.transcriptPath() {
		data := l.pending
		l.hasPending = false
		l.mu.Unlock()
		if err := l.guard.Commit(data); err != nil {
			if errors.Is(err, contextguard.ErrInvalid) {
				return nil, syscall.EINVAL
			}
			return nil, syscall.EIO
		}
		return sliceResult(data, dest, off), 0
	}
	l.hasPending = false
	l.mu.Unlock()
	data, err := os.ReadFile(l.path)
	if err != nil {
		return nil, syscall.EIO
	}
	return sliceResult(data, dest, off), 0
}

func (l *liveNode) Write(_ context.Context, fh gofs.FileHandle, data []byte, off int64) (uint32, syscall.Errno) {
	h, ok := fh.(*liveHandle)
	if !ok {
		return 0, syscall.EBADF
	}
	if h.append {
		off = int64(len(h.buf))
	}
	end := off + int64(len(data))
	if end > int64(len(h.buf)) {
		grown := make([]byte, end)
		copy(grown, h.buf)
		h.buf = grown
	}
	copy(h.buf[off:], data)
	return uint32(len(data)), 0
}

// Flush 提交写缓冲区。对挂上 guard 的 transcript.md，提交是事务性的：
// 校验 -> 快照 -> 原子落盘；失败返回 EINVAL，原内容保持不变
// （设计 §4.3 原地写路径）。
func (l *liveNode) Flush(_ context.Context, fh gofs.FileHandle) syscall.Errno {
	h, ok := fh.(*liveHandle)
	if !ok {
		return 0
	}
	if h.didFlush && bytes.Equal(h.buf, h.flushed) {
		return 0 // dup 后的 fd 上没有新写入时重复 FLUSH
	}
	if l.guard != nil && h.path == l.transcriptPath() {
		// 空操作写入（例如 bash 在重定向建立前先 FLUSH）：
		// 内容未变时不应生成快照。
		if current, err := os.ReadFile(l.path); err == nil && bytes.Equal(h.buf, current) {
			h.flushed = append([]byte(nil), h.buf...)
			h.didFlush = true
			return 0
		}
		if err := l.guard.Commit(h.buf); err != nil {
			if errors.Is(err, contextguard.ErrInvalid) {
				return syscall.EINVAL
			}
			return syscall.EIO
		}
		h.flushed = append([]byte(nil), h.buf...)
		h.didFlush = true
		return 0
	}
	if errno := flushPlain(h); errno != 0 {
		return errno
	}
	h.flushed = append([]byte(nil), h.buf...)
	h.didFlush = true
	return 0
}

func flushPlain(h *liveHandle) syscall.Errno {
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, h.buf, 0644); err != nil {
		return syscall.EIO
	}
	if err := os.Rename(tmp, h.path); err != nil {
		return syscall.EIO
	}
	return 0
}

func (l *liveNode) Setattr(ctx context.Context, fh gofs.FileHandle, in *gfuse.SetAttrIn, out *gfuse.AttrOut) syscall.Errno {
	if in.Valid&gfuse.FATTR_SIZE != 0 {
		size := int64(in.Size)
		if h, ok := fh.(*liveHandle); ok {
			if size <= int64(len(h.buf)) {
				h.buf = h.buf[:size]
			} else {
				grown := make([]byte, size)
				copy(grown, h.buf)
				h.buf = grown
			}
		} else if l.guard != nil && l.path == l.transcriptPath() {
			// 无句柄 truncate：作用到活动写缓冲区（内核的
			// OPEN->SETATTR 拆分），或者为裸 truncate(1) 暂存 pending。
			// 绝不在这里提交中间状态。
			l.mu.Lock()
			if len(l.handles) > 0 {
				for h := range l.handles {
					h.buf = resizeBuf(h.buf, size)
				}
			} else {
				data, err := os.ReadFile(l.path)
				if err != nil {
					l.mu.Unlock()
					return syscall.EIO
				}
				l.pending = resizeBuf(data, size)
				l.hasPending = true
			}
			l.mu.Unlock()
		} else if err := os.Truncate(l.path, size); err != nil {
			return syscall.EIO
		}
	}
	return l.Getattr(ctx, fh, out)
}

// Create 允许在 context/ 中创建受控临时文件（sed -i、编辑器）；
// snapshots/ 和 trace/ 通过挂载点保持不可变。
func (l *liveNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *gfuse.EntryOut) (*gofs.Inode, gofs.FileHandle, uint32, syscall.Errno) {
	if l.dirKind() != "context" {
		return nil, nil, 0, syscall.EROFS
	}
	p := filepath.Join(l.path, name)
	if err := os.WriteFile(p, nil, 0644); err != nil {
		return nil, nil, 0, syscall.EIO
	}
	st, err := os.Lstat(p)
	if err != nil {
		return nil, nil, 0, syscall.EIO
	}
	child := &liveNode{path: p, contextDir: l.contextDir, stateDir: l.stateDir, guard: l.guard}
	inode := l.NewInode(ctx, child, statAttr(p, st))
	out.FromStat(st.Sys().(*syscall.Stat_t))
	return inode, &liveHandle{path: p, buf: nil, append: flags&syscall.O_APPEND != 0}, gfuse.FOPEN_DIRECT_IO, 0
}

// Unlink 删除 context/ 中的临时文件；transcript 和 daemon 管理的文件受保护，
// snapshots/trace 不可变。
func (l *liveNode) Unlink(_ context.Context, name string) syscall.Errno {
	if l.dirKind() != "context" {
		return syscall.EROFS
	}
	if name == "transcript.md" || name == "last_error" {
		return syscall.EPERM
	}
	if err := os.Remove(filepath.Join(l.path, name)); err != nil {
		return syscall.EIO
	}
	return 0
}

// Rename 拦截原子替换路径（sed -i、编辑器）：把文件重命名到
// transcript.md 时，执行与 Flush 相同的校验/快照事务。
func (l *liveNode) Rename(_ context.Context, name string, newParent gofs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	if l.dirKind() != "context" {
		return syscall.EROFS
	}
	np, ok := newParent.(*liveNode)
	if !ok || np.path != l.path {
		return syscall.EXDEV
	}
	src := filepath.Join(l.path, name)
	dst := filepath.Join(l.path, newName)
	if l.guard != nil && newName == "transcript.md" {
		data, err := os.ReadFile(src)
		if err != nil {
			return syscall.EIO
		}
		if err := l.guard.Commit(data); err != nil {
			if errors.Is(err, contextguard.ErrInvalid) {
				return syscall.EINVAL
			}
			return syscall.EIO
		}
		_ = os.Remove(src)
		return 0
	}
	if newName == "last_error" {
		return syscall.EPERM
	}
	if err := os.Rename(src, dst); err != nil {
		return syscall.EIO
	}
	return 0
}

// --- 辅助函数 ---

func resizeBuf(buf []byte, size int64) []byte {
	if size <= int64(len(buf)) {
		return buf[:size]
	}
	grown := make([]byte, size)
	copy(grown, buf)
	return grown
}

func sliceResult(data, dest []byte, off int64) gfuse.ReadResult {
	if off >= int64(len(data)) {
		return gfuse.ReadResultData(nil)
	}
	end := min(off+int64(len(dest)), int64(len(data)))
	return gfuse.ReadResultData(data[off:end])
}

func modeBits(n *vfs.Node) uint32 {
	if n.IsDir() {
		return syscall.S_IFDIR | uint32(n.Mode.Perm())
	}
	return syscall.S_IFREG | uint32(n.Mode.Perm())
}

func staticAttr(path string, n *vfs.Node) gofs.StableAttr {
	return gofs.StableAttr{Mode: modeBits(n), Ino: ino("s:" + path), Gen: 1}
}

func statAttr(path string, st os.FileInfo) gofs.StableAttr {
	mode := uint32(syscall.S_IFREG)
	if st.IsDir() {
		mode = syscall.S_IFDIR
	}
	return gofs.StableAttr{Mode: mode | uint32(st.Mode().Perm()), Ino: ino("l:" + path), Gen: 1}
}

// ino 从节点路径推导出一个稳定且非零的 inode 编号。
func ino(key string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	v := h.Sum64()
	if v < 2 {
		v += 2
	}
	return v
}

var (
	_ gofs.NodeLookuper  = (*rootNode)(nil)
	_ gofs.NodeReaddirer = (*rootNode)(nil)
	_ gofs.NodeGetattrer = (*rootNode)(nil)
	_ gofs.NodeLookuper  = (*staticNode)(nil)
	_ gofs.NodeReaddirer = (*staticNode)(nil)
	_ gofs.NodeGetattrer = (*staticNode)(nil)
	_ gofs.NodeOpener    = (*staticNode)(nil)
	_ gofs.NodeReader    = (*staticNode)(nil)
	_ gofs.NodeLookuper  = (*liveNode)(nil)
	_ gofs.NodeReaddirer = (*liveNode)(nil)
	_ gofs.NodeGetattrer = (*liveNode)(nil)
	_ gofs.NodeOpener    = (*liveNode)(nil)
	_ gofs.NodeReader    = (*liveNode)(nil)
	_ gofs.NodeWriter    = (*liveNode)(nil)
	_ gofs.NodeFlusher   = (*liveNode)(nil)
	_ gofs.NodeSetattrer = (*liveNode)(nil)
	_ gofs.NodeReleaser  = (*liveNode)(nil)
	_ gofs.NodeCreater   = (*liveNode)(nil)
	_ gofs.NodeUnlinker  = (*liveNode)(nil)
	_ gofs.NodeRenamer   = (*liveNode)(nil)
)
