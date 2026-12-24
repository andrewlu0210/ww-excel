package applog

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFileRotatesAndKeepsOneOldFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	l, err := openFile(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		fmt.Fprintf(l, "line %02d\n", i)
	}
	l.f.Close()
	cur, old := read(t, path), read(t, path+".1")
	if len(cur) > 100 || len(old) > 100 {
		t.Fatalf("sizes %d, %d exceed the limit", len(cur), len(old))
	}
	if !strings.HasSuffix(old+cur, "line 28\nline 29\n") {
		t.Fatalf("latest lines lost: %q", old+cur)
	}
	if m, _ := filepath.Glob(path + "*"); len(m) != 2 {
		t.Fatalf("files = %v", m)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode())
	}
}

func TestFileConcurrentWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	l, err := openFile(path, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer l.f.Close()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Go(func() {
			for i := 0; i < 100; i++ {
				io.WriteString(l, "entry\n")
			}
		})
	}
	wg.Wait()
	if got := strings.Count(read(t, path), "entry\n"); got != 800 {
		t.Fatalf("entries = %d", got)
	}
}

type broken struct{}

func (broken) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestTeeSurvivesBrokenStderr(t *testing.T) {
	var b strings.Builder
	if _, err := (tee{&b, broken{}}).Write([]byte("x")); err != nil || b.String() != "x" {
		t.Fatalf("err=%v got=%q", err, b.String())
	}
}

func TestSetupReportsUnusableDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Setup(filepath.Join(path, "logs")); err == nil {
		t.Fatal("no error for an unusable directory")
	}
}

// 在子程序中真的崩潰，確認一般記錄與 runtime 崩潰都寫入檔案。
func TestSetupRecordsCrash(t *testing.T) {
	if dir := os.Getenv("WW_APPLOG_CRASH"); dir != "" {
		if err := Setup(dir); err != nil {
			t.Fatal(err)
		}
		log.Print("before the crash")
		done := make(chan bool)
		go func() { panic("injected unrecovered panic") }()
		<-done
	}
	dir := filepath.Join(t.TempDir(), "logs")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSetupRecordsCrash$")
	cmd.Env = append(os.Environ(), "WW_APPLOG_CRASH="+dir)
	if err := cmd.Run(); err == nil {
		t.Fatal("the child did not crash")
	}
	if got := read(t, filepath.Join(dir, LogName)); !strings.Contains(got, "before the crash") {
		t.Fatalf("log = %q", got)
	}
	if got := read(t, filepath.Join(dir, CrashName)); !strings.Contains(got, "injected unrecovered panic") || !strings.Contains(got, "goroutine ") {
		t.Fatalf("crash log = %q", got)
	}
}
