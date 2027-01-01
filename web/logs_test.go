package main

import (
	"fmt"
	"log"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLogBuffer(t *testing.T) {
	b := &logBuffer{}
	app, runner := b.Writer(), b.Writer()
	fmt.Fprint(app, "2027/01/02 03:01:43 INFO started\n2027/01/02 03:01:44 INFO request method=GET path=/\n")
	fmt.Fprint(runner, "ERROR web_runner: failed\nTraceback (most recent call last):\n  File \"a")
	fmt.Fprint(app, "2027/01/02 03:01:45 WARN login failed\n")
	fmt.Fprint(runner, ".py\"\nValueError\nINFO web_runner: results\nTraceback (most recent call last):\nKilled")
	runner.Flush()
	all, problems := b.Recent(false), b.Recent(true)
	check(t, len(all) == 5 && all[4].Text == "started" && all[1].Text == "web_runner: results", fmt.Sprintf("%+v", all))
	check(t, len(problems) == 3 && problems[0].Text == "Traceback (most recent call last):\nKilled", fmt.Sprintf("%+v", problems))
	check(t, problems[2].Text == "web_runner: failed\nTraceback (most recent call last):\n  File \"a.py\"\nValueError", "a traceback belongs to its error")

	for i := range logEntries + 5 {
		fmt.Fprintf(app, "INFO n%d\n", i)
	}
	all = b.Recent(false)
	check(t, len(all) == logEntries && all[0].Text == fmt.Sprintf("n%d", logEntries+4), "only recent entries are kept")
	for _, end := range []string{"", "\n"} {
		b := &logBuffer{}
		w := b.Writer()
		fmt.Fprint(w, strings.Repeat("あ", logEntryMax)+end+"続き\n")
		for _, e := range b.Recent(false) {
			check(t, len(e.Text) <= logEntryMax && utf8.ValidString(e.Text), "a long line must be cut")
		}
		check(t, len(w.rest) == 0 && len(b.entries) > 0, "a long line must not use up the memory")
	}
}

func TestAdminReadsLogs(t *testing.T) {
	original, flags := log.Writer(), log.Flags()
	log.SetOutput(serverLogs.Writer())
	defer func() { log.SetOutput(original); log.SetFlags(flags) }()
	b := newApp(t).admin()
	slog.Info("good news")
	slog.Error("<b>bad</b>")
	_, body := b.do("GET", "/admin/logs", nil)
	check(t, strings.Contains(body, "good news") && strings.Contains(body, "&lt;b&gt;bad"), body)
	_, body = b.do("GET", "/admin/logs?only=problems", nil)
	check(t, !strings.Contains(body, "good news") && strings.Contains(body, "&lt;b&gt;bad"), body)
}

func TestRunnerLogsAreKept(t *testing.T) {
	a := newApp(t)
	a.config.RunnerCommand = []string{"sh", "-c", `echo "ERROR web_runner: user $1" >&2; printf "Traceback (most recent call last):\nKeyError"; exit 1`, "sh"}
	err := a.server.runner.command(t.Context(), []int64{4242}, false)
	recent := serverLogs.Recent(true)
	check(t, err != nil && len(recent) > 0, "the failure should be reported")
	check(t, recent[0].Text == "web_runner: user 4242\nTraceback (most recent call last):\nKeyError", recent[0].Text)
}
