// Package capture 提供各 harness 共用的采集原语：字节偏移游标 + 流式逐行解析。
//
// 契约：适配器只负责「一行 JSON → 若干事件」，读文件、记偏移、攒批由这里统一做，
// 保证 pi / claude / 后续源的行为一致（增量只读新增字节，绝不整文件读入）。
package capture

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
)

// MaxLine 单行上限（生产日志里撞到过 6MB+ 的 tool 输出）。
const MaxLine = 32 << 20

// FileCursor 单文件游标。
type FileCursor struct {
	Offset int64 `json:"offset"`
	Size   int64 `json:"size"`
}

// Cursor 整源游标：文件路径 → 偏移。
type Cursor struct {
	Files map[string]FileCursor `json:"files"`
}

// Ensure 初始化 map。
func (c *Cursor) Ensure() {
	if c.Files == nil {
		c.Files = map[string]FileCursor{}
	}
}

// Fresh 判断该文件在本次运行中是否需要解析。
func Fresh(path string, fs os.FileInfo, prev FileCursor) bool {
	return !(prev.Size == fs.Size() && prev.Offset == fs.Size())
}

// LineFunc 一行内容的处理函数，返回本行产生的事件数（由调用方累加）。
type LineFunc func(line []byte) error

// Stream 从 start 偏移开始流式逐行读，返回新游标、读取字节数与坏行提示。
func Stream(path string, start int64, fn LineFunc) (FileCursor, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return FileCursor{}, 0, err
	}
	defer f.Close()
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return FileCursor{}, 0, err
	}

	rd := bufio.NewReaderSize(f, 1<<20)
	var lineBuf []byte
	offset := start
	var read int64

	for {
		chunk, err := rd.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(lineBuf)+len(chunk) > MaxLine {
				return FileCursor{}, read, fmt.Errorf("单行超过 %d 字节", MaxLine)
			}
			lineBuf = append(lineBuf, chunk...)
			continue
		}
		complete := err == nil
		lineBuf = append(lineBuf, chunk...)
		consumed := len(lineBuf)
		line := lineBuf
		if complete && len(line) > 0 && line[len(line)-1] == '\n' {
			line = line[:len(line)-1]
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		offset += int64(consumed)
		read += int64(consumed)

		if len(line) > 0 {
			if e := fn(line); e != nil {
				return FileCursor{}, read, e
			}
		}
		lineBuf = lineBuf[:0]

		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return FileCursor{}, read, err
		}
	}

	fs, err := os.Stat(path)
	if err != nil {
		return FileCursor{}, read, err
	}
	return FileCursor{Offset: offset, Size: fs.Size()}, read, nil
}

// FirstLine 读文件第 0 行（会话元信息永远从它取，增量续读会错过）。
func FirstLine(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 256<<10)
	line, err := rd.ReadSlice('\n')
	if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return TrimEOL(line), nil
}

// TrimEOL 去掉行尾换行。
func TrimEOL(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}
