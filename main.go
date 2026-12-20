package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path"
	"regexp"
	"runtime"
	"syscall"
	"time"
)

var myUsage = func() {
	c := path.Base(os.Args[0])
	fmt.Fprintf(os.Stderr, "Usage for %s:\n", c)
	flag.PrintDefaults()
	fmt.Fprintf(os.Stderr, `
Display statistics about (short lived) processes.
Usual tools like top are sampling the running processes and thus will miss most of the short lived ones.
This tool does that but also uses the taskstats netlink kernel API to get stats about all dying processes. So it should be able to give a more accurate view of CPU usage by command.

Note that you need to have root privileges.
You can ask for an updated display by sending SIGUSR1 (eg: pkill -USR1 %s)
You can reset the counters with SIGUSR2.

eg: %s -i 30s -o /tmp/%s.out
  This will store stats every 30s in the %s.out file.

eg: %s -c -i 10m | tee /tmp/%s.out
  This will display and store stats every 10m. But -c resets the counters so stats displayed are for the last 10m only.

Notes about the displayed informations:

The execution time (et) is the user+system CPU usage.
The execution count (ec) is the number of times the command was executed.

The header should be self explanatory.

The histogram helps understand the processes execution time distribution. Every time a process dies its execution time is accounted in a power of 10 microseconds histogram.

The first list displays statistics on a per command basis. The default ordering sorts them by execution time. This is the sum of execution time for all instances of the same command. eg: all 'grep' forked on the server will be shown as one grep line.

The second list displays statistics for a command and all its subprocesses. The displayed counters (et, ec, ...) are sums for the command and all its descendant subprocesses.

You can sort commands by execution time or number of executions.

If you need more help feel free to contact Olivier Arsac topfast@arsac.org.
`, c, c, c, c, c, c)
}

var sortKey string
var outfn string
var out *os.File
var interval time.Duration
var top int
var raw, clear, hist bool
var cpuNb uint // Number of CPUs(cores) on this server. Set during init().

// Check e, if not nil print to stderr and exit.
func check(e error) {
	if e != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", e)
		os.Exit(1)
	}
}

func init() {
	cpuNb = uint(runtime.NumCPU())
	if cpuNb == 0 {
		cpuNb = 1
	}
}

// cpuPercent return the cpu percent usage given an execution time and a period over which it occurred. It takes the number of CPUs into account to return 100% only if all CPUs are used full time.
func cpuPercent(et, st float64) float32 {
	if cpuNb == 0 || st <= 0 || et <= 0 {
		return 0
	}
	return float32(100 * et / (float64(cpuNb) * st))
}

func parseOpts() {
	sortCriteria = scTime
	flag.Usage = myUsage
	flag.StringVar(&outfn, "o", "", "output file (default is stdout).")
	flag.StringVar(&sortKey, "s", "time", "sort criteria (time or count, default is time).")
	defi, _ := time.ParseDuration("10s")
	flag.DurationVar(&interval, "i", defi, "interval between automatic stats output (eg: 30s, 10m, 2h, 0 to disable).")
	flag.BoolVar(&raw, "r", false, "output stats in a raw format easier to parse using scripts.")
	flag.BoolVar(&clear, "c", false, "clear counters every time we display stats.")
	flag.BoolVar(&hist, "H", false, "display execution time history.")
	flag.IntVar(&top, "t", 10, "number of lines in the top sections.")
	flag.Parse()
	switch sortKey {
	case "count":
		sortCriteria = scCount
	case "time":
		sortCriteria = scTime
	default:
		check(fmt.Errorf("unknown sort criteria '%s'. Use -s 'count' or -s 'time'.", sortKey))
	}
	if interval < 0 {
		check(fmt.Errorf("invalid negative interval %s", interval))
	}
	if top < 0 {
		check(fmt.Errorf("invalid negative top count %d", top))
	}
	if flag.NArg() != 0 {
		check(fmt.Errorf("unexpected argument '%s'", flag.Arg(0)))
	}
}

// openOutput opens the -o file after setup has succeeded, without following
// a pre-existing symlink and with private permissions (topfast runs as root).
func openOutput() {
	if outfn == "" {
		out = os.Stdout
		return
	}
	f, err := os.OpenFile(outfn, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0600)
	check(err)
	out = f
}

func closeOutput() {
	if out != nil && out != os.Stdout {
		out.Sync()
		out.Close()
	}
}

// Handle signals (output stats).
func trap(c <-chan os.Signal) {
	for s := range c {
		switch s {
		case syscall.SIGUSR1:
			displayStats()
		case syscall.SIGUSR2:
			stats()
			clearCounters()
		case syscall.SIGTERM, os.Interrupt:
			stats()
			if raw {
				fmt.Fprintf(out, "# Received %s Signal. Exiting.\n", s)
			} else {
				fmt.Fprintf(out, "Received %s Signal. Exiting.\n", s)
			}
			closeOutput()
			os.Exit(0)
		}
	}
}

func displayStats() {
	stats()
	if clear {
		clearCounters()
	}
}

// Output stats periodically.
func tickDisplay(i time.Duration) {
	ticker := time.NewTicker(i)
	for range ticker.C {
		displayStats()
	}
}

// Clean process info map periodically.
func tickCPIs(i time.Duration) {
	ticker := time.NewTicker(i)
	for range ticker.C {
		cleanProcInfos()
	}
}

// Check if the kernel version supports all the parameters of the taskstat API that we will use.
func checkKernel() {
	kv, err := kernelVersion()
	if err != nil || kv == "" {
		return
	}
	// The old 2.6.1 release is the only exact 2.6.1 version rejected here;
	// 2.6.10 and later are fine.
	re := regexp.MustCompile(`^2\.6\.1([^0-9]|$)`)
	if re.MatchString(kv) {
		fmt.Fprintf(os.Stderr, "This tool does not work for this Linux (kernel %s)\n", kv)
		os.Exit(1)
	}
}

func main() {
	parseOpts()
	checkKernel()
	// Create netlink sockets before starting the goroutines that may sample or
	// query them.
	if err := initNetlink(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
		os.Exit(1)
	}
	// Init cpu counters for all current processes (to get long lived ones).
	if err := updateLongLivedStats(true); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
		if os.Geteuid() != 0 {
			fmt.Fprintln(os.Stderr, "topfast needs root privileges (taskstats netlink).")
		}
		os.Exit(1)
	}
	openOutput()
	// Register signals before starting the handling goroutine so no early
	// SIGUSR1/SIGTERM is delivered with the default action.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGTERM, os.Interrupt)
	go trap(sigCh)
	if interval != 0 {
		// Display periodically.
		go tickDisplay(interval)
	}
	// clean process infos map every 5min
	go tickCPIs(5 * 60 * time.Second)
	// Wait for exit events.
	err := getExitStats()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err)
		closeOutput()
		os.Exit(1)
	}
	closeOutput()
}
