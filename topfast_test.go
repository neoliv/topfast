package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func resetState() {
	mutInfos.Lock()
	procInfos = map[int](*procInfo){}
	cmdInfos = map[string](*cmdInfo){}
	ehist = [32]uint64{}
	exitCount = 0
	vanishedCount = 0
	removedCount = 0
	baselineMode = false
	sampleStart = time.Now()
	mutInfos.Unlock()
	raw = false
	hist = false
	clear = false
	top = 10
	sortCriteria = scTime
	display = 0
	cpuNb = 1
	out = os.Stdout
}

func seedProc(pid, ppid int, cmd string, cpu uint64) {
	mutInfos.Lock()
	defer mutInfos.Unlock()
	ci := getOrCreateCmdLocked(cmd)
	procInfos[pid] = &procInfo{pid: pid, ppid: ppid, ci: ci, cpu: cpu}
}

func TestFastParsers(t *testing.T) {
	res, idx := fastParseInt([]byte("123 45"), 0)
	if res != 123 || idx != 3 {
		t.Fatalf("fastParseInt: got %d,%d", res, idx)
	}
	if res, idx = fastParseInt([]byte("999"), 3); res != 0 || idx != 3 {
		t.Fatalf("fastParseInt empty: got %d,%d", res, idx)
	}

	got, idx := fastParseUntil([]byte("abc)def"), 0, ')')
	if got != "abc" || idx != 3 {
		t.Fatalf("fastParseUntil found: got %q,%d", got, idx)
	}
	got, idx = fastParseUntil([]byte("abcdef"), 0, ')')
	if got != "abcdef" || idx != 6 {
		t.Fatalf("fastParseUntil missing delim: got %q,%d", got, idx)
	}
	got, idx = fastParseUntil([]byte("("), 1, ')')
	if got != "" || idx != 1 {
		t.Fatalf("fastParseUntil truncated: got %q,%d", got, idx)
	}

	s := []byte("VmSwap:\t     384 kB")
	if res := fastParsePrevInt(s, len(s)-4); res != 384 {
		t.Fatalf("fastParsePrevInt: got %d", res)
	}
	if res := fastParsePrevInt([]byte("VmSwap:\t     kB"), 13); res != 0 {
		t.Fatalf("fastParsePrevInt no digit: got %d", res)
	}
}

func TestParseProcStatLine(t *testing.T) {
	cases := []struct {
		line string
		cmd  string
		ppid int
	}{
		{"123 (sleep) S 456 789 0 0", "sleep", 456},
		{"123 (a)b c) S 456 0 0", "a)b c", 456},
		{"1 (systemd) S 0 1 1", "systemd", 0},
	}
	for _, tc := range cases {
		cmd, ppid := parseProcStatLine([]byte(tc.line))
		if cmd != tc.cmd || ppid != tc.ppid {
			t.Errorf("parseProcStatLine(%q) = %q,%d; want %q,%d",
				tc.line, cmd, ppid, tc.cmd, tc.ppid)
		}
	}
	if _, ppid := parseProcStatLine([]byte("no parens")); ppid != -1 {
		t.Errorf("malformed line should return -1, got %d", ppid)
	}
	if _, ppid := parseProcStatLine([]byte("1 (x)")); ppid != -1 {
		t.Errorf("truncated line should return -1, got %d", ppid)
	}
}

func TestBaselineAndExitDoNotDoubleCount(t *testing.T) {
	resetState()
	mutInfos.Lock()
	baselineMode = true
	mutInfos.Unlock()
	updateProcessStats(10, 1, 1000, "app")
	mutInfos.Lock()
	if cmdInfos["app"].et != 0 || cmdInfos["app"].ec != 0 {
		t.Fatalf("baseline should not count: %+v", cmdInfos["app"])
	}
	baselineMode = false
	mutInfos.Unlock()

	updateProcessStats(10, 1, 1500, "app")
	updateProcessStats(10, 1, 1800, "app")
	exitProcessStats(10, 1, 2000, "app", 1)

	mutInfos.Lock()
	ci := cmdInfos["app"]
	gotEt, gotEc := ci.et, ci.ec
	mutInfos.Unlock()
	if gotEt != 1000 || gotEc != 1 {
		t.Fatalf("want et=1000 ec=1 (CPU since baseline, counted once), got et=%d ec=%d", gotEt, gotEc)
	}
}

func TestPropagateRepeatedSamplesAndExit(t *testing.T) {
	resetState()
	seedProc(2, 1, "shell", 0)
	seedProc(10, 2, "worker", 100)

	updateProcessStats(10, 2, 250, "worker")
	updateProcessStats(10, 2, 400, "worker")
	exitProcessStats(10, 2, 500, "worker", 1)

	mutInfos.Lock()
	shell := cmdInfos["shell"]
	worker := cmdInfos["worker"]
	gotSubEt, gotSubEc := shell.subet, shell.subec
	gotEt, gotEc := worker.et, worker.ec
	mutInfos.Unlock()
	if gotSubEt != 400 || gotSubEc != 1 {
		t.Fatalf("shell sub stats: want et=400 ec=1, got et=%d ec=%d", gotSubEt, gotSubEc)
	}
	if gotEt != 400 || gotEc != 1 {
		t.Fatalf("worker stats: want et=400 ec=1, got et=%d ec=%d", gotEt, gotEc)
	}
}

func TestExecChangesCommand(t *testing.T) {
	resetState()
	seedProc(10, 1, "oldcmd", 100)
	updateProcessStats(10, 1, 200, "newcmd")
	exitProcessStats(10, 1, 250, "newcmd", 1)

	mutInfos.Lock()
	defer mutInfos.Unlock()
	if _, ok := cmdInfos["oldcmd"]; ok && cmdInfos["oldcmd"].et != 0 {
		t.Fatalf("old command should not get new CPU: %+v", cmdInfos["oldcmd"])
	}
	ci := cmdInfos["newcmd"]
	if ci == nil || ci.et != 150 || ci.ec != 1 {
		t.Fatalf("newcmd stats: %+v", ci)
	}
}

func TestThreadExitDoesNotCountAsExecution(t *testing.T) {
	resetState()
	exitProcessStats(11, 1, 500, "worker", 0) // extra thread
	exitProcessStats(10, 1, 700, "worker", 1) // thread-group leader
	mutInfos.Lock()
	ci := cmdInfos["worker"]
	gotEt, gotEc := ci.et, ci.ec
	mutInfos.Unlock()
	if gotEt != 1200 || gotEc != 1 {
		t.Fatalf("want et=1200 ec=1, got et=%d ec=%d", gotEt, gotEc)
	}
}

func TestStatsSubDurationUnits(t *testing.T) {
	if d := durationFromUsec(1); d != time.Microsecond {
		t.Fatalf("durationFromUsec(1) = %v, want 1µs", d)
	}
	if d := durationFromUsec(1_000_000); d != time.Second {
		t.Fatalf("durationFromUsec(1e6) = %v, want 1s", d)
	}
}

func TestTopLimit(t *testing.T) {
	resetState()
	raw = true
	top = 2
	seedProc(10, 1, "a", 100)
	mutInfos.Lock()
	cmdInfos["a"].et = 1000
	cmdInfos["a"].ec = 1
	cmdInfos["b"] = &cmdInfo{cmd: "b", et: 2000, ec: 1}
	cmdInfos["c"] = &cmdInfo{cmd: "c", et: 3000, ec: 1}
	mutInfos.Unlock()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out = w
	statsByCommand(0, 1, 1e6)
	w.Close()
	out = os.Stdout
	data, _ := io.ReadAll(r)
	r.Close()

	var dataLines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "0:cmd:") {
			dataLines = append(dataLines, line)
		}
	}
	if len(dataLines) != 2 {
		t.Fatalf("top=2 should print 2 rows, got %d:\n%s", len(dataLines), data)
	}
	text := string(data)
	if !strings.Contains(text, ":cmd:c:") || !strings.Contains(text, ":cmd:b:") ||
		strings.Contains(text, ":cmd:a:") {
		t.Fatalf("unexpected top rows:\n%s", text)
	}
	if !bytes.Contains(data, []byte("[nb exec]:[nb exec per s]")) {
		t.Fatalf("raw header missing nb exec field:\n%s", text)
	}
}

func TestCPUPercentGuards(t *testing.T) {
	resetState()
	if p := cpuPercent(100, 0); p != 0 {
		t.Fatalf("zero duration percent = %v", p)
	}
	if p := cpuPercent(0, 100); p != 0 {
		t.Fatalf("zero execution percent = %v", p)
	}
	cpuNb = 2
	if p := cpuPercent(100, 100); p != 50 {
		t.Fatalf("expected 50%%, got %v", p)
	}
}

func TestConcurrentAccounting(t *testing.T) {
	resetState()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				updateProcessStats(100+n, 1, uint64(j*10), "cmd")
				_ = snapshotCmds()
				exitProcessStats(100+n, 1, uint64(j*10+5), "cmd", 1)
			}
		}(i)
	}
	wg.Wait()
}
