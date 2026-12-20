package main

import (
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

var wColNb, wRowNb uint

func init() {
	wColNb, wRowNb = getTermDimensions()
}

func getTermDimensions() (col, row uint) {
	ws := &winsize{}
	retCode, _, _ := syscall.Syscall(syscall.SYS_IOCTL, uintptr(syscall.Stdout), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(ws)))
	if int(retCode) == -1 || ws.Col == 0 || ws.Row == 0 {
		col = 80
		row = 40
	} else {
		col = uint(ws.Col)
		row = uint(ws.Row)
	}
	return
}

// display a separator with an insert.
func printSep(f *os.File, format string, a ...interface{}) {
	lm := 5 // left margin
	sc := "-"
	i := fmt.Sprintf(format, a...)
	if raw {
		fmt.Fprintf(f, "#\t%s %s\n", strings.Repeat(sc, lm), i)
		return
	}
	w := int(wColNb) // Separator width will match terminal width.
	if w <= 0 {
		w = 80
	}
	li := len(i)
	ri := w - li - lm
	if ri < 0 {
		// two lines (the sep then the insert)
		fmt.Fprintf(f, "%s\n%s\n", strings.Repeat(sc, w), i)
	} else {
		// one line with the insert in the sep
		fmt.Fprintf(f, "%s%s%s\n", strings.Repeat(sc, lm), i, strings.Repeat(sc, ri))
	}
}

var traceOn = true

func tron() {
	traceOn = true
}

func troff() {
	traceOn = false
}

// fastRead reads a short file (such as /proc/[PID]/stat or statm, both < 400
// bytes) into the caller-provided buffer. Using a caller buffer avoids a
// shared package-level buffer and keeps concurrent readers isolated.
func fastRead(fn string, buf []byte) ([]byte, error) {
	f, err := os.OpenFile(fn, syscall.O_RDONLY, 0) // Skip the Open() call.
	if err != nil {
		return nil, err
	}
	n, err := f.Read(buf)
	f.Close()
	if n < 0 {
		n = 0
	}
	if err != nil && err != io.EOF {
		return nil, err
	}
	return buf[:n], nil
}

// WARNING: to be fast this function assumes that we are on the first digit of the integer to parse.
func fastParseInt(s []byte, i int) (res int64, index int) {
	res = 0
	sl := len(s)
	for ; i < sl; i++ {
		if s[i] < '0' || '9' < s[i] {
			return res, i
		}
		// TODO bench and find faster algo? (precomputed tables?)
		res = 10*res + int64(s[i]-'0')
	}
	return res, i
}

// Search s for the previous integer.
// Assume we are scanning a file structured like /proc/[pid]/status where we have lines like: key : value.
// In this case we assume i points at the last digit of the integer and value is an int followed by an optional unit.
// eg: VmSwap:	     384 kB
func fastParsePrevInt(s []byte, i int) (res int64) {
	if len(s) == 0 {
		return 0
	}
	if i >= len(s) {
		i = len(s) - 1
	}
	for i >= 0 && (s[i] < '0' || s[i] > '9') {
		if s[i] == ':' {
			return 0
		}
		i--
	}
	if i < 0 {
		return 0
	}
	start := i
	for start >= 0 && s[start] >= '0' && s[start] <= '9' {
		start--
	}
	start++
	m := int64(1)
	for j := i; j >= start; j-- {
		res += m * int64(s[j]-'0')
		m *= 10
	}
	return res
}

// fastParseUntil returns the string between current position and first occurrence of delim (delim not included) or end of string. index points on the delim.
func fastParseUntil(s []byte, i int, delim byte) (res string, index int) {
	if i < 0 {
		i = 0
	}
	if i > len(s) {
		i = len(s)
	}
	si := i
	for ; i < len(s); i++ {
		if s[i] == delim {
			return string(s[si:i]), i
		}
	}
	return string(s[si:]), len(s)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func findNextIndex(s []byte, start int, char byte) int {
	sl := len(s)
	if start < 0 {
		start = 0
	}
	for ; start < sl; start++ {
		if s[start] == char {
			return start
		}
	}
	return sl
}

// UInt64Slice attaches the methods of Interface to []uint64, sorting in increasing order.
type UInt64Slice []uint64

func (p UInt64Slice) Len() int           { return len(p) }
func (p UInt64Slice) Less(i, j int) bool { return p[i] < p[j] }
func (p UInt64Slice) Swap(i, j int)      { p[i], p[j] = p[j], p[i] }

// Sort is a convenience method.
func (p UInt64Slice) Sort() { sort.Sort(p) }

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

var kernelVersionRe = regexp.MustCompile("version ([^ ]+)")

// kernelVersion get the Linux kernel version.
func kernelVersion() (string, error) {
	vb, err := ioutil.ReadFile("/proc/version")
	if err != nil {
		return "", err
	}
	kvs := string(vb)
	fss := kernelVersionRe.FindStringSubmatch(kvs)
	if fss != nil {
		return fss[1], nil
	}
	return "", nil
}
