package main

import (
	"bytes"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	logEntries  = 300      // 管理画面に出す記録の数。再起動すると消えるので、古いものはサーバーのログで見る
	logEntryMax = 16 << 10 // 1件の長さの上限
)

var (
	slogLine   = regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d (.*)$`)
	levelLine  = regexp.MustCompile(`^(DEBUG|INFO|WARN|WARNING|ERROR|CRITICAL) (.*)$`)
	serverLogs = &logBuffer{}
)

type logEntry struct {
	At      time.Time
	Text    string
	Problem bool
}

func (e logEntry) Time() string { return e.At.In(jst).Format("1月2日 15:04:05") }

// logBuffer は、サーバーのログの最近の分を、管理画面で見られるように残す
type logBuffer struct {
	mu      sync.Mutex
	entries []*logEntry
}

// Recent は、新しい順に返す
func (b *logBuffer) Recent(onlyProblems bool) []logEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	var result []logEntry
	for _, e := range slices.Backward(b.entries) {
		if e.Problem || !onlyProblems {
			result = append(result, *e)
		}
	}
	return result
}

// Writer は、標準エラー出力に書きながら記録も残す。書き手ごとに作り、ほかの書き手の行と混ざらないようにする
func (b *logBuffer) Writer() *logWriter { return &logWriter{buffer: b} }

type logWriter struct {
	buffer  *logBuffer
	mu      sync.Mutex
	rest    []byte
	current *logEntry
}

// Write は、ログを書けなくてもアプリや同期を止めないよう、いつも成功を返す
func (w *logWriter) Write(p []byte) (int, error) {
	os.Stderr.Write(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.rest = append(w.rest, p...)
	for {
		line, rest, found := bytes.Cut(w.rest, []byte("\n"))
		if !found {
			break
		}
		w.add(string(line))
		w.rest = rest
	}
	if len(w.rest) > logEntryMax {
		w.add(string(w.rest))
		w.rest = nil
	}
	return len(p), nil
}

// Flush は、改行で終わらなかった最後の行を記録する
func (w *logWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.rest) > 0 {
		w.add(string(w.rest))
		w.rest = nil
	}
}

func (w *logWriter) add(line string) {
	if len(line) > logEntryMax {
		// 文字の途中で切れた分は捨てる
		line = strings.ToValidUTF8(line[:logEntryMax], "")
	}
	if m := slogLine.FindStringSubmatch(line); m != nil {
		line = m[1]
	}
	w.buffer.mu.Lock()
	defer w.buffer.mu.Unlock()
	entry := &logEntry{At: time.Now(), Text: line}
	if m := levelLine.FindStringSubmatch(line); m != nil {
		// ページを開いた記録は多いうえ、誰が何を見たかまで出さなくてよい
		if strings.HasPrefix(line, "INFO request ") {
			w.current = nil
			return
		}
		entry.Text, entry.Problem = m[2], m[1] != "INFO" && m[1] != "DEBUG"
	} else if crash := strings.HasPrefix(line, "Traceback "); w.current != nil && (w.current.Problem || !crash) {
		// エラーの詳しい内容は、直前の行の続き
		if len(w.current.Text)+len(line) < logEntryMax {
			w.current.Text += "\n" + line
		}
		return
	} else {
		entry.Problem = crash
	}
	w.current = entry
	w.buffer.entries = append(w.buffer.entries, entry)
	if extra := len(w.buffer.entries) - logEntries; extra > 0 {
		w.buffer.entries = slices.Delete(w.buffer.entries, 0, extra)
	}
}
