// Package applog 將錯誤寫入記錄檔。從 Finder 啟動時看不到標準錯誤輸出，
// 使用者回報問題時需要有檔案可查。
//
// 記錄只存在本機，不會上傳。
package applog

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
)

const (
	// LogName 記錄一般錯誤與已攔截的 panic。
	LogName = "ww-excel.log"
	// CrashName 由 Go runtime 寫入無法攔截的崩潰，例如記憶體耗盡。
	CrashName = "crash.log"
	// maxBytes 是單一檔案的上限；超過時改名為 .1，只保留一份舊檔。
	maxBytes = 2 << 20
)

// DefaultDir 是 ~/Library/Logs/ww-excel，「系統監視程式」（Console）也能開啟。
// 無法取得家目錄時回傳 ""。
func DefaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Library", "Logs", "ww-excel")
}

// Setup 讓標準 log 同時寫入 dir 的記錄檔與標準錯誤輸出，並記錄 runtime
// 崩潰。失敗時回傳錯誤，log 仍可照常使用標準錯誤輸出。
func Setup(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := openFile(filepath.Join(dir, LogName), maxBytes)
	if err != nil {
		return err
	}
	log.SetOutput(tee{f, os.Stderr})

	crash, err := openFile(filepath.Join(dir, CrashName), maxBytes)
	if err != nil {
		return err
	}
	defer crash.f.Close() // SetCrashOutput 會自行複製 file descriptor
	return debug.SetCrashOutput(crash.f, debug.CrashOptions{})
}

// tee 寫入兩處；其中一處失敗不影響另一處（io.MultiWriter 會中止）。
type tee struct{ file, std io.Writer }

func (t tee) Write(p []byte) (int, error) {
	_, _ = t.std.Write(p)
	return t.file.Write(p)
}

// file 是有大小上限的記錄檔，可同時由多個 goroutine 寫入。
type file struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

func openFile(path string, limit int64) (*file, error) {
	l := &file{path: path, max: limit}
	if err := l.open(); err != nil {
		return nil, err
	}
	if l.size >= limit {
		if err := l.rotate(); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *file) open() error {
	// 記錄可能包含檔案路徑，只允許使用者本人讀取
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, fi.Size()
	return nil
}

func (l *file) rotate() error {
	l.f.Close()
	l.f = nil
	if err := os.Rename(l.path, l.path+".1"); err != nil {
		return err
	}
	return l.open()
}

func (l *file) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil && l.size > 0 && l.size+int64(len(p)) > l.max {
		_ = l.rotate()
	}
	if l.f == nil { // 上次輪替失敗，再試一次
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}
