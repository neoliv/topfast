# topfast (top replacement for short lived processes)

This tool helps when `top` is not able to find the origin of a CPU load on your
Linux system. It relies on the netlink/taskstats interface to the kernel to track
all processes, even the very short lived ones. For example if a script forks
`grep`, `perl`, `awk`, `expr`, `basename` and so on, the CPU load may be high
while these processes stay under the radar of usual sampling tools like `top`.
topfast gathers data about all processes and publishes a summary of the most CPU
intensive commands and their origin.

## Requirements

- Linux (taskstats) and **root** privileges (netlink taskstats requires admin
  capability in the initial user namespace).
- Go and a C compiler (cgo) plus the Linux kernel headers for building.

## Build and install

```bash
# from a checkout
make                 # builds ./topfast
make test            # go test -race + C syntax check
./topfast -h

# or with the Go tool (module-aware)
go build -o topfast .
go install github.com/neoliv/topfast@latest
```

For interactive use, run as root:

```bash
sudo ./topfast
```

## Usage

```
Usage for topfast:
  -H	display execution time history.
  -c	clear counters every time we display stats.
  -i duration
    	interval between automatic stats output (eg: 30s, 10m, 2h, 0 to disable). (default 10s)
  -o string
    	output file (default is stdout).
  -r	output stats in a raw format easier to parse using scripts.
  -s string
    	sort criteria (time or count, default is time). (default "time")
  -t int
    	number of lines in the top sections. (default 10)
```

Examples:

```bash
# redraw every 30s and also keep a copy in a file
sudo ./topfast -i 30s -o /tmp/topfast.out

# display and store stats every 10m, resetting counters each time
sudo ./topfast -c -i 10m | tee /tmp/topfast.out

# sort by number of executions, ask for 20 lines
sudo ./topfast -s count -t 20
```

`SIGUSR1` prints the current stats immediately
(`sudo pkill -USR1 topfast`). `SIGUSR2` prints them and resets the counters.

A typical display contains a per-command list (all instances of the same
command are merged, e.g. every `grep` run), an optional execution-time
histogram (`-H`, non-raw mode), and a list for each command plus all its
descendant subprocesses. `et` is user+system CPU time and `ec` is the number of
times the command was executed. With `-c`, each display covers only the period
since the previous reset; long-lived processes are re-baselined at each reset.
Command names are sanitized for output and colons in command names are replaced
with `_` in raw mode.

The first list is sorted by total execution time by default; `-s count` sorts
by execution count. The second list sums the command and all its descendants.
Note that the kernel only reports per-CPU taskstats exit events for the CPUs
registered by topfast (it registers all possible CPUs), and that receiving a
very high fork rate may still outrun a busy machine's netlink buffering.

See `LICENSE` for the license and the source for details. Contact:
topfast@arsac.org.
