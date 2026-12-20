package main

/* Some general tips to understand this code.
* Use netlink to get stats about all ending processes.
* Two maps. One per PID, one per command.
* Any dead process will trigger a walk up its list of ancestors (using ppid fields). All ancestors will be credited this process resource usage.
 */

/*
#include <linux/taskstats.h>
int init_tgid_stats(void);
int init_nlstats(void);
int get_exit_stats(void);
int request_pid_stats(unsigned int pid);
void cleanup_nlstats(void);
void get_error_msg(char *buf, size_t len);
*/
import "C"

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	scCount = iota
	scTime  = iota
)

var scStrings = [2]string{}
var sortCriteria int
var vanishedCount uint64   // number of failed read in /proc/#/stat == vanished process count.
var removedCount uint64    // how many removed processes.
var exitCount uint64       // how many exit events sent from kernel.
var sessionStart time.Time // This process start time.
var sampleStart time.Time  // Current sample start time.
var ehist = [32]uint64{}   // execution time histogram
var sample uint = 0        // number of samples done.
var display uint = 0       // number of displays done.

// mutInfos protects the procInfos/cmdInfos maps and all the counters below.
var mutInfos = sync.Mutex{}

// statsMu serializes full stats displays/resets (and terminal size updates).
var statsMu = sync.Mutex{}

// queryMu serializes netlink per-PID query calls (and baselineMode).
var queryMu = sync.Mutex{}

// baselineMode is true while the first /proc scan initializes CPU counters.
// Protected by mutInfos because goUpdateStats reads it from a C callback.
var baselineMode bool

type cmdInfo struct {
	cmd   string // command
	subec uint64 // count how many sub processes this command has owned (all descendents)
	subet uint64 // sum of execution time in all sub processes. [in us]
	ec    uint64 // number of times this command has been seen.
	et    uint64 // sum of exec time in all instances of this command. [in us]
}

type procInfo struct {
	pid  int       // this process PID
	ppid int       // parent PID
	ppi  *procInfo // Parent process info.
	ci   *cmdInfo  // Info about all processes sharing this command.
	cpu  uint64    // cpu exec time since start of process (in us)
}

type cmdInfoSnap struct {
	cmd   string
	subec uint64
	subet uint64
	ec    uint64
	et    uint64
}

// For every command stores its informations.
var cmdInfos = map[string](*cmdInfo){}

// For every PID stores its informations.
var procInfos = map[int](*procInfo){}

func init() {
	sessionStart = time.Now()
	sampleStart = sessionStart
	sortCriteria = scTime
	scStrings[scCount] = "number of exit"
	scStrings[scTime] = "execution time"
}

func cErrorMsg() string {
	var buf [2048]C.char
	C.get_error_msg(&buf[0], C.size_t(len(buf)))
	return C.GoString(&buf[0])
}

func sanitizeCmd(cmd string, rawMode bool) string {
	if cmd == "" {
		return "(vanished)"
	}
	var b strings.Builder
	for _, r := range cmd {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte('?')
		case rawMode && r == ':':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "(vanished)"
	}
	return b.String()
}

func durationFromUsec(u uint64) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	const maxUsec = uint64(maxDuration / time.Microsecond)
	if u > maxUsec {
		return maxDuration
	}
	return time.Duration(u) * time.Microsecond
}

// Reset all counters for a new sample (like a fresh start).
func clearCounters() {
	statsMu.Lock()
	defer statsMu.Unlock()
	mutInfos.Lock()
	sample++
	procInfos = map[int](*procInfo){}
	cmdInfos = map[string](*cmdInfo){}
	ehist = [32]uint64{}
	exitCount = 0
	vanishedCount = 0
	removedCount = 0
	sampleStart = time.Now()
	mutInfos.Unlock()
	// Re-establish CPU baselines for long lived processes without holding
	// mutInfos (goUpdateStats callbacks lock it).
	if err := updateLongLivedStats(true); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
	}
}

func snapshotCmds() []cmdInfoSnap {
	mutInfos.Lock()
	defer mutInfos.Unlock()
	snaps := make([]cmdInfoSnap, 0, len(cmdInfos))
	for _, ci := range cmdInfos {
		snaps = append(snaps, cmdInfoSnap{
			cmd:   ci.cmd,
			subec: ci.subec,
			subet: ci.subet,
			ec:    ci.ec,
			et:    ci.et,
		})
	}
	return snaps
}

// Display the per command stats.
func statsByCommand(ts int64, dts, dtus float64) {
	if raw {
		if display == 0 {
			fmt.Fprintf(out, "## top %d commands sorted by %s\n", top, scStrings[sortCriteria])
			fmt.Fprintf(out, "## [time stamp s]:cmd:[command]:[CPU percent]:[time usec]:[nb exec percent]:[nb exec]:[nb exec per s]\n")
		}
	} else {
		printSep(out, " top %d commands sorted by %s ", top, scStrings[sortCriteria])
	}

	rows := make([]cmdInfoSnap, 0)
	for _, ci := range snapshotCmds() {
		var ui uint64
		switch sortCriteria {
		case scCount:
			ui = ci.ec
		case scTime:
			ui = ci.et
		}
		if ui != 0 {
			rows = append(rows, ci)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		var vi, vj uint64
		switch sortCriteria {
		case scCount:
			vi, vj = rows[i].ec, rows[j].ec
		case scTime:
			vi, vj = rows[i].et, rows[j].et
		}
		if vi != vj {
			return vi > vj
		}
		return rows[i].cmd < rows[j].cmd
	})

	// Compute sum of values (required to get percents)
	var sec, set uint64 // sum of ec/et
	for _, ci := range rows {
		sec += ci.ec
		set += ci.et
	}
	_ = set

	// Display sorted stats.
	for i, ci := range rows {
		if i >= top {
			break
		}
		cmd := sanitizeCmd(ci.cmd, raw)
		ecpc := 0.0
		if sec > 0 {
			ecpc = (float64(ci.ec) * 100) / float64(sec)
		}
		eps := 0.0
		if dts > 0 {
			eps = float64(ci.ec) / dts
		}
		et := ci.et // *et in usec (microseconds 1e-6)
		etpc := cpuPercent(float64(et), dtus)
		det := durationFromUsec(et)
		if raw {
			fmt.Fprintf(out, "%d:cmd:%s:%.2f:%d:%.2f:%d:%f\n", ts, cmd, etpc, et, ecpc, ci.ec, eps)
		} else {
			switch sortCriteria {
			case scCount:
				fmt.Fprintf(out, "%15s: %.2f%%ec (%d) %.2fe/s   %.2f%%et (%s)\n", cmd, ecpc, ci.ec, eps, etpc, det.String())
			case scTime:
				fmt.Fprintf(out, "%15s: %.2f%%et (%s)   %.2f%%ec (%d) %.2fe/s\n", cmd, etpc, det.String(), ecpc, ci.ec, eps)
			}
		}
	}
}

// Display stats about the command and all its subprocesses (the whole tree).
func statsSub(ts int64, dts, dtus float64) {
	if raw {
		if display == 0 {
			fmt.Fprintf(out, "## top %d commands sorted by sum of subprocesses %s\n", top, scStrings[sortCriteria])
			fmt.Fprintf(out, "## [time stamp s]:sub:[command]:[CPU percent]:[time usec]:[nb exec percent]:[nb exec]:[nb exec per s]\n")
		}
	} else {
		printSep(out, " top %d commands sorted by sum of subprocesses %s ", top, scStrings[sortCriteria])
	}

	rows := make([]cmdInfoSnap, 0)
	for _, ci := range snapshotCmds() {
		if (ci.subec == 0 && ci.subet == 0) || ci.cmd == "" || ci.cmd == "init" || ci.cmd == "systemd" {
			// No sub processes or we know that every process is sub of init, no need to mess stats with this one.
			continue
		}
		var ui uint64
		switch sortCriteria {
		case scCount:
			ui = ci.subec
		case scTime:
			ui = ci.subet
		}
		if ui != 0 {
			rows = append(rows, ci)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		var vi, vj uint64
		switch sortCriteria {
		case scCount:
			vi, vj = rows[i].subec, rows[j].subec
		case scTime:
			vi, vj = rows[i].subet, rows[j].subet
		}
		if vi != vj {
			return vi > vj
		}
		return rows[i].cmd < rows[j].cmd
	})

	// Compute sum of values (required to get percents)
	var ssubec, ssubet uint64 // sum of ec/et
	for _, ci := range rows {
		ssubec += ci.subec
		ssubet += ci.subet
	}
	_ = ssubet

	// Display sorted stats.
	for i, ci := range rows {
		if i >= top {
			break
		}
		cmd := sanitizeCmd(ci.cmd, raw)
		subecpc := 0.0
		if ssubec > 0 {
			subecpc = (float64(ci.subec) * 100) / float64(ssubec)
		}
		subeps := 0.0
		if dts > 0 {
			subeps = float64(ci.subec) / dts
		}
		subet := ci.subet // *et in usec (microseconds 1e-6)
		subetpc := cpuPercent(float64(subet), dtus)
		det := durationFromUsec(subet)
		if raw {
			fmt.Fprintf(out, "%d:sub:%s:%.2f:%d:%.2f:%d:%f\n", ts, cmd, subetpc, subet, subecpc, ci.subec, subeps)
		} else {
			switch sortCriteria {
			case scCount:
				fmt.Fprintf(out, "%15s: %.2f%%ec (%d) %.2fe/s   %.2f%%et (%s)\n", cmd, subecpc, ci.subec, subeps, subetpc, det.String())
			case scTime:
				fmt.Fprintf(out, "%15s: %.2f%%et (%s)   %.2f%%ec (%d) %.2fe/s\n", cmd, subetpc, det.String(), subecpc, ci.subec, subeps)
			}
		}
	}
}

// Display the histogram for command execution time.
func statsEHist(exitTotal uint64) {
	var firsti, lasti int
	var s uint64 // sum of all values in the histogram.
	firsti = -1

	mutInfos.Lock()
	eh := ehist
	mutInfos.Unlock()

	for l := 0; l < len(eh); l++ {
		if eh[l] != 0 {
			lasti = l
			s += eh[l]
			if firsti < 0 {
				firsti = l // index of the first non 0 sample
			}
		}
	}
	if firsti < 0 {
		// nothing in the histogram, skip its display.
		return
	}
	printSep(out, " command execution time histogram (%d executed commands) ", exitTotal)
	fmt.Fprintf(out, "|")
	bound := uint64(10) // upper bound in microseconds for bucket 0
	for l := 0; l <= lasti; l++ {
		if l >= firsti {
			if bound > uint64((time.Duration(1<<63-1))/time.Microsecond) {
				fmt.Fprintf(out, " >max  |")
			} else {
				fmt.Fprintf(out, " <%5s |", durationFromUsec(bound).String())
			}
		}
		if bound > ^uint64(0)/10 {
			bound = ^uint64(0)
		} else {
			bound *= 10
		}
	}
	fmt.Fprintf(out, "\n|")
	for l := firsti; l <= lasti; l++ {
		if eh[l] != 0 {
			p5 := math.Ceil(float64(10000*eh[l]) / float64(s))
			pc := p5 / 100
			pcs := strconv.FormatFloat(pc, 'f', -1, 64)
			fmt.Fprintf(out, "%6s%% |", pcs)
		} else {
			fmt.Fprintf(out, "        |")
		}
	}
	fmt.Fprintf(out, "\n")
}

// Display a summary of gathered stats.
func stats() {
	statsMu.Lock()
	defer statsMu.Unlock()
	// Update the terminal width from stdout every display.
	wColNb, wRowNb = getTermDimensions()
	t := time.Now().Unix()
	// Update stats about all long lived processes.
	if err := updateLongLivedStats(false); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
	}
	dt := time.Since(sampleStart)
	dts := dt.Seconds()
	dtus := dts * 1e6 // us is microseconds 1e-6

	mutInfos.Lock()
	nCmds := len(cmdInfos)
	ecTotal := exitCount
	mutInfos.Unlock()

	var pref string
	if !raw {
		pref = ""
	} else {
		pref = "# " // in raw mode we prefix the header lines with #
	}
	hn, _ := os.Hostname()
	fmt.Fprintf(out, "%shostname:           %s\n", pref, hn)
	fmt.Fprintf(out, "%sdate:               %s\n", pref, time.Now().Format(time.RFC3339))
	fmt.Fprintf(out, "%scpus:               %d\n", pref, cpuNb)
	fmt.Fprintf(out, "%ssample duration:    %s\n", pref, dt)
	rate := 0.0
	if dts > 0 {
		rate = float64(ecTotal) / dts
	}
	fmt.Fprintf(out, "%sexit count:         %d (%.2fe/s)\n", pref, ecTotal, rate)
	fmt.Fprintf(out, "%snumber of commands: %d\n", pref, nCmds)

	if top > 0 {
		statsByCommand(t, dts, dtus)
	}
	if !raw && hist {
		statsEHist(ecTotal)
	}
	if top > 0 {
		statsSub(t, dts, dtus)
	}
	printSep(out, "")
	display++
}

// parseProcStatLine extracts the command (and ppid) from a /proc/[pid]/stat
// line. The comm field is enclosed in parentheses and may itself contain
// spaces or ')', so we find the last ')' in the line rather than the first.
func parseProcStatLine(s []byte) (string, int) {
	open := bytes.IndexByte(s, '(')
	if open < 0 {
		return "", -1
	}
	closeRel := bytes.LastIndexByte(s[open+1:], ')')
	if closeRel < 0 {
		return "", -1
	}
	closeIdx := open + 1 + closeRel
	cmd := string(s[open+1 : closeIdx])
	rest := s[closeIdx+1:]
	i := 0
	for i < len(rest) && rest[i] == ' ' {
		i++
	}
	for i < len(rest) && rest[i] != ' ' { // skip state field
		i++
	}
	for i < len(rest) && rest[i] == ' ' {
		i++
	}
	ppid, idx := fastParseInt(rest, i)
	if idx == i {
		return cmd, -1
	}
	return cmd, int(ppid)
}

// readProcStat extracts the command (and ppid) from /proc/[pid]/stat.
func readProcStat(pid int) (string, int) {
	fn := fmt.Sprintf("/proc/%d/stat", pid)
	var buf [2048]byte
	s, err := fastRead(fn, buf[:])
	if err != nil || len(s) == 0 {
		vanishedCount++
		return "", -1
	}
	return parseProcStatLine(s)
}

// Update stats for long lived processes found in /proc.
func updateLongLivedStats(init bool) error {
	queryMu.Lock()
	defer queryMu.Unlock()

	mutInfos.Lock()
	baselineMode = init
	mutInfos.Unlock()
	defer func() {
		mutInfos.Lock()
		baselineMode = false
		mutInfos.Unlock()
	}()

	d, err := os.Open("/proc/")
	if err != nil {
		return err
	}
	defer d.Close()
	fnames, err := d.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, fname := range fnames {
		if len(fname) == 0 || fname[0] < '0' || fname[0] > '9' {
			// Skip the conversion attempt if we know beforehand this is not a PID.
			continue
		}
		// Probably a PID.
		pid, err := strconv.ParseInt(fname, 10, 32)
		if err != nil {
			// If not numeric name then skip.
			continue
		}
		// This sends a request for stats then reads the answer, which triggers
		// goUpdateStats() from C.
		if rc := C.request_pid_stats(C.uint(pid)); rc != 0 {
			return fmt.Errorf("request pid %d stats: %s", pid, cErrorMsg())
		}
	}
	return nil
}

// Remove all dead processes from the global procInfos map.
// The exit event callback should handle this but in some cases we may miss events.
func cleanProcInfos() {
	mutInfos.Lock()
	defer mutInfos.Unlock()
	for pid := range procInfos {
		process, err := os.FindProcess(pid) // On UNIX always succeeds.
		if err != nil {
			continue
		}
		err = process.Signal(syscall.Signal(0))
		if err == nil {
			continue
		}
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
			delete(procInfos, pid)
			removedCount++
		}
		// EPERM (and other errors) means the process may still exist: keep it.
	}
}

// getOrCreateCmdLocked returns the cmdInfo for cmd, creating it if needed.
// mutInfos must be held.
func getOrCreateCmdLocked(cmd string) *cmdInfo {
	if ci, ok := cmdInfos[cmd]; ok {
		return ci
	}
	ci := &cmdInfo{cmd: cmd}
	cmdInfos[cmd] = ci
	return ci
}

type walkSeen struct {
	pids map[int]bool
	cmds map[*cmdInfo]bool
}

func newWalkSeen() *walkSeen {
	return &walkSeen{
		pids: make(map[int]bool),
		cmds: make(map[*cmdInfo]bool),
	}
}

// propagateStats walks up the pid chain and adds CPU and execution count to
// parent commands. mutInfos must be held. seen is per-event: it prevents both
// a pid cycle and crediting the same command twice when nested instances of a
// command appear in one ancestry chain, without suppressing later events.
func propagateStats(seen *walkSeen, pi *procInfo, pid int, et uint64, ec uint64) *procInfo {
	if pid <= 1 {
		return nil
	}
	if seen.pids[pid] {
		return nil
	}
	if pi == nil {
		// Is this PID already known?
		pi = procInfos[pid]
	}
	if pi == nil {
		// First time we see this pid.
		cmd, ppid := readProcStat(pid)
		if ppid < 0 {
			return nil
		}
		pi = &procInfo{pid: pid, ppid: ppid}
		procInfos[pid] = pi
		if cmd != "" {
			pi.ci = getOrCreateCmdLocked(cmd)
		}
	}
	seen.pids[pid] = true
	if pi.ci != nil && (et != 0 || ec != 0) && !seen.cmds[pi.ci] {
		pi.ci.subec += ec
		pi.ci.subet += et
		seen.cmds[pi.ci] = true
	}
	if pi.ppid > 0 {
		if pi.ppi != nil {
			propagateStats(seen, pi.ppi, pi.ppid, et, ec)
		} else {
			pi.ppi = propagateStats(seen, nil, pi.ppid, et, ec)
		}
	}
	return pi
}

// updateProcessStats credits a sampled (still running) process with the CPU
// delta since the previous sample.
func updateProcessStats(pid, ppid int, cpu uint64, cmd string) {
	mutInfos.Lock()
	defer mutInfos.Unlock()

	pi, known := procInfos[pid]
	if known {
		var det uint64
		if baselineMode {
			// New sample => (re)init cpu counters for long lived processes.
			det = 0
		} else if cpu >= pi.cpu {
			// exec time since last sampling.
			det = cpu - pi.cpu
		} else {
			// CPU counter wrapped or PID reused.
			det = cpu
		}
		ci := pi.ci
		if ci == nil || (cmd != "" && ci.cmd != cmd) {
			if cmd == "" && ci != nil {
				// Keep the previous command when the kernel gave none.
			} else {
				ci = getOrCreateCmdLocked(cmd)
			}
		}
		pi.ci = ci
		if det > 0 {
			ci.et += det
		}
		if ppid >= 0 {
			pi.ppid = ppid
		}
		// Build/link the ancestor chain even during baseline, but only credit
		// non-zero deltas (and never an execution count while sampling).
		if pi.ppid > 0 {
			seen := newWalkSeen()
			if pi.ppi != nil {
				propagateStats(seen, pi.ppi, pi.ppid, det, 0)
			} else {
				pi.ppi = propagateStats(seen, nil, pi.ppid, det, 0)
			}
		}
		pi.cpu = cpu
	} else {
		// First time we see this process.
		pi = &procInfo{pid: pid, ppid: ppid, cpu: cpu}
		procInfos[pid] = pi
		pi.ci = getOrCreateCmdLocked(cmd)
		var det uint64
		if baselineMode {
			det = 0
		} else {
			det = cpu // this process was not here at the start of the sample. count all its cpu for this sample.
		}
		if det > 0 {
			pi.ci.et += det
		}
		if ppid > 1 {
			seen := newWalkSeen()
			pi.ppi = propagateStats(seen, nil, ppid, det, 0)
		}
	}
}

// exitProcessStats credits an exiting process. ec is 1 for the thread-group
// leader (one process execution) and 0 for extra threads.
func exitProcessStats(pid, ppid int, cpu uint64, cmd string, ec uint64) {
	if ec > 1 {
		ec = 1
	}
	mutInfos.Lock()
	defer mutInfos.Unlock()

	exitCount++
	// We update histogram only on exit (not on update)
	histCPU := cpu
	if histCPU == 0 {
		histCPU = 1 // avoid log(0)
	}
	if hist {
		i := int(math.Log10(float64(histCPU)))
		if i < 0 {
			i = 0
		}
		if i >= len(ehist) {
			i = len(ehist) - 1
		}
		ehist[i]++
	}

	pi, known := procInfos[pid]
	if known {
		delete(procInfos, pid)
		var det uint64
		if cpu >= pi.cpu {
			det = cpu - pi.cpu
		} else {
			det = cpu
		}
		ci := pi.ci
		if ci == nil || (cmd != "" && ci.cmd != cmd) {
			if cmd == "" && ci != nil {
				// Keep previous command when the event gives none.
			} else {
				ci = getOrCreateCmdLocked(cmd)
			}
		}
		pi.ci = ci
		ci.et += det
		ci.ec += ec
		parentPid := ppid
		if parentPid < 0 {
			parentPid = pi.ppid
		}
		if parentPid > 1 {
			seen := newWalkSeen()
			propagateStats(seen, pi.ppi, parentPid, det, ec)
		}
	} else {
		// First time we see this pid (usual case for a short lived process).
		ci := getOrCreateCmdLocked(cmd)
		ci.et += cpu
		ci.ec += ec
		if ppid > 1 {
			seen := newWalkSeen()
			propagateStats(seen, nil, ppid, cpu, ec)
		}
	}
}

func initNetlink() error {
	// Set a high scheduling priority to give this process better chances to access /proc/[pid]/stat fast enough once it gets a netlink event.
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, -20)

	if rc := C.init_nlstats(); rc != 0 {
		return fmt.Errorf("init_nlstats failed (%s).", cErrorMsg())
	}
	// Prepare a netlink socket where we will ask for stats.
	if rc := C.init_tgid_stats(); rc != 0 {
		return fmt.Errorf("Fatal error with the Netlink socket (%s).\n Remember that you need to have root permissions to use netlink sockets.", cErrorMsg())
	}
	return nil
}

// This method is called from C every time a process stats is read (after a request for update).
//
//export goUpdateStats
func goUpdateStats(cpid, cppid C.int, ccpu C.ulonglong, ccmd *C.char) {
	updateProcessStats(int(cpid), int(cppid), uint64(ccpu), C.GoString(ccmd))
}

// This method is called from C every time a process exits and sends its stats on the netlink socket.
// cpu is the sum of system and user execution time in usec (from taskstat ac_utime+ac_stime).
// cec is 1 for the thread-group leader (a process execution) and 0 for extra threads.
//
//export goExitStats
func goExitStats(cpid, cppid C.int, ccpu C.ulonglong, ccmd *C.char, cec C.int) {
	ec := uint64(1)
	if cec == 0 {
		ec = 0
	}
	exitProcessStats(int(cpid), int(cppid), uint64(ccpu), C.GoString(ccmd), ec)
}

// Get process events directly from the Linux kernel (via netlink). Blocking call that will handle netlink events and call back into Go when a process exit stats are available.
func getExitStats() error {
	if rc := C.get_exit_stats(); rc != 0 {
		return fmt.Errorf("Fatal error with the Netlink socket (%s).\n Remember that you need to have root permissions to use netlink sockets.", cErrorMsg())
	}
	return nil
}
