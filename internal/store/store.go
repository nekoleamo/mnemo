// Package store 负责 mnemo 的 SQLite 建库、连接池与事件写入。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

// DB 持有 1 写 2 读三条连接（SQLite WAL 下的标准配比）。
// 写连接与读连接必须分开：写事务持锁时读连接仍能走 WAL 快照，读延迟不被写入拖住。
//
// OpenRead 打开的 DB（ro=true）没有写连接：召回路径（inject / mcp）只用它，
// 于是既不跑迁移、也不和后台索引争写锁。
type DB struct {
	path string
	w    *sql.DB
	r    [2]*sql.DB
	mu   sync.Mutex
	next int  // 读连接轮转
	ro   bool // 只读打开（w == nil）
}

// ErrReadOnly 只读连接上尝试写入。
//
// 为什么返回错误而不是静默忽略：写不进去是**事实**，调用方（维护探测、召回记账）
// 自己决定降级即可；把它吞掉会让"为什么记账没有数据"变成玄学。
var ErrReadOnly = errors.New("store: 只读连接不接受写入")

// WriteCacheKB 写连接页缓存（KB，负数表示 KB 单位）。一次性索引可调小以压峰值内存。
var WriteCacheKB = 32768

const (
	// writePragmas 写连接：WAL + NORMAL 同步，默认 32MB 页缓存。
	// 写连接**不开 mmap**：全量索引时 mmap 会把触到的库页算进 RSS（实测峰值 289MB → 关掉后达预算）。
	writePragmas = "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=cache_size(-%d)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(0)"
	// readPragmas 读连接：只读池 + 同样的页缓存。
	readPragmas = "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=cache_size(-32768)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&mode=ro"
)

// Open 打开（必要时创建）数据库，并在 user_version=0 时应用内嵌 schema。
//
// 顺手建出父目录：零介入要求"第一次跑任意命令都行"，而 ~/.mnemo 在全新机器上
// 本来就不存在（以前只有 `mnemo init` 会建目录，其余入口一律 unable to open database file）。
func Open(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("建库目录 %s: %w", dir, err)
		}
	}
	w, err := sql.Open("sqlite", "file:"+path+fmt.Sprintf(writePragmas, WriteCacheKB))
	if err != nil {
		return nil, fmt.Errorf("打开写连接: %w", err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	if err := ensureSchema(w, path); err != nil {
		w.Close()
		return nil, err
	}

	d := &DB{path: path, w: w}
	for i := range d.r {
		r, err := sql.Open("sqlite", "file:"+path+readPragmas)
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("打开读连接 %d: %w", i, err)
		}
		r.SetMaxOpenConns(4)
		d.r[i] = r
	}
	return d, nil
}

// OpenRead 只读打开（不建库、不迁移、不开写连接）。
//
// 使用场景是每轮都会跑的召回入口：inject 的预算是 300 ms，`mcp` 是常驻进程，
// 两者都只需要读。库不存在时返回 os.ErrNotExist，由调用方决定是"没有记忆"还是报错。
func OpenRead(path string) (*DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	d := &DB{path: path, ro: true}
	for i := range d.r {
		r, err := sql.Open("sqlite", "file:"+path+readPragmas)
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("打开读连接 %d: %w", i, err)
		}
		r.SetMaxOpenConns(4)
		d.r[i] = r
	}
	return d, nil
}

// ReadOnly 是否只读打开。
func (d *DB) ReadOnly() bool { return d.ro }

// Writable 这个句柄能不能写（MCP 常驻进程默认只读打开；写路径要按需另开一条写连接）。
func (d *DB) Writable() bool { return d.w != nil }

// W 返回写连接。
func (d *DB) W() *sql.DB { return d.w }

// R 返回一条读连接（轮转，避免单连接串行化）。
func (d *DB) R() *sql.DB {
	d.mu.Lock()
	i := d.next
	d.next = (d.next + 1) % len(d.r)
	d.mu.Unlock()
	return d.r[i]
}

// Path 返回数据库文件路径。
func (d *DB) Path() string { return d.path }

// Close 关闭全部连接。
func (d *DB) Close() error {
	var err error
	if d.w != nil {
		err = d.w.Close()
	}
	for _, r := range d.r {
		if r != nil {
			if e := r.Close(); e != nil && err == nil {
				err = e
			}
		}
	}
	return err
}
