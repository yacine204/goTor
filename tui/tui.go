package tui

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"
)

func GetTerminalDimensions(fd uintptr) (int, int, error) {
	col, row, err := term.GetSize(fd)
	if err != nil {
		return 0, 0, err
	}
	return col, row, nil
}

func GetTerminalCurrCorsorDimensions(fd uintptr) (int, int, error) {
	oldState, err := term.MakeRaw(fd)

	var currRow, currCol int
	fmt.Printf("\033[6n")
	_, err = fmt.Fscanf(os.Stdin, "\033[%d;%dR", &currRow, &currCol)

	defer term.Restore(fd, oldState)
	if err != nil {
		return 0, 0, err
	}
	return currRow, currCol, nil
}

var (
	termCols atomic.Int64
	termRows atomic.Int64
)

func WatchResize(fd uintptr) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGWINCH)

	for range sigCh {
		if col, row, err := GetTerminalDimensions(fd); err == nil {
			termCols.Store(int64(col))
			termRows.Store(int64(row))
		}
	}
}

const maxLogBuffer = 1000

var (
	mu          sync.Mutex
	realOut     *os.File
	progress    float64
	logs        []string
	drawnHeight int
	
)

var ReserveTop = 2

func truncate(s string, w int) string {
	r := []rune(s)
	if len(r) > w {
		return string(r[:w])
	}
	return s
}

func progressLine(cols int) string {
	prefix := "Progress : ["
	suffix := fmt.Sprintf("] %3d%%", int(progress*100))
	barW := (cols)/2 - len(prefix) - len(suffix)
	if barW < 1 {
		barW = 1
	}
	filled := int(progress * float64(barW))
	if filled > barW {
		filled = barW
	}
	return prefix + strings.Repeat("█", filled) + strings.Repeat(" ", barW-filled) + suffix
}

func render() {
	cols := int(termCols.Load())
	rows := int(termRows.Load()) - ReserveTop
	if cols <= 0 {
		cols = 80
	}
	if rows < 3 {
		rows = 3
	}
	logRows := rows - 2

	var b strings.Builder
	b.WriteString("\r")
	if drawnHeight > 1 {
		fmt.Fprintf(&b, "\033[%dA", drawnHeight-1)
	}

	lines := make([]string, 0, rows)
	lines = append(lines, progressLine(cols), "Logs:")

	start := 0
	if len(logs) > logRows {
		start = len(logs) - logRows
	}
	for _, l := range logs[start:] {
		lines = append(lines, "    "+truncate(l, cols))
	}
	for len(lines) < rows {
		lines = append(lines, "")
	}

	for i, l := range lines {
		b.WriteString("\033[2K" + l)
		if i < len(lines)-1 {
			b.WriteString("\n")
		}
	}
	b.WriteString("\033[J")

	drawnHeight = rows
	realOut.WriteString(b.String())
}

func SetProgress(p float64) {
	if p < 0 {
		p = 0
	} else if p > 1 {
		p = 1
	}
	mu.Lock()
	defer mu.Unlock()
	progress = p
	render()
}

func addLog(line string) {
	mu.Lock()
	defer mu.Unlock()
	logs = append(logs, line)
	if len(logs) > maxLogBuffer {
		logs = logs[len(logs)-maxLogBuffer:]
	}
	render()
}


func Start(logOut io.Writer, progressFn func() float64) (func(), error) {
	fd := os.Stdin.Fd()
	col, row, err := GetTerminalDimensions(fd)
	if err != nil {
		return nil, err
	}
	termCols.Store(int64(col))
	termRows.Store(int64(row))
	go WatchResize(fd)

	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	realOut = os.Stdout
	os.Stdout = w
	log.SetOutput(w)

	readerDone := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			line := sc.Text()
			if logOut != nil {
				fmt.Fprintln(logOut, line)
			}
			addLog(line)
		}
		close(readerDone)
	}()

	quit := make(chan struct{})
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if progressFn != nil {
					SetProgress(progressFn())
				}
			case <-quit:
				return
			}
		}
	}()

	realOut.WriteString("\033[?25l") 

	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(quit)
			<-tickerDone
			if progressFn != nil {
				SetProgress(progressFn())
			}
			w.Close()
			<-readerDone 
			os.Stdout = realOut
			log.SetOutput(os.Stderr)
			mu.Lock()
			realOut.WriteString("\n\033[?25h") 
			mu.Unlock()
		})
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; stop(); os.Exit(1) }()

	return stop, nil
}