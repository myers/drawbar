package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/myers/drawbar/pkg/types"
)

// maxLogLine is the longest line relayed whole; a longer one is cut into
// lines of this length.
const maxLogLine = 64 * 1024

// drainGrace bounds how long a step's end waits for its output when a
// background process it started still holds it open. Tests shorten it.
var drainGrace = time.Second

// jobLog is the job's log while runEntrypoint runs; nil otherwise.
var jobLog *stepLog

// stderr is where the entrypoint writes its own messages: the job's log,
// tagged, while a job runs.
func stderr() io.Writer {
	if jobLog != nil {
		return jobLog
	}
	return os.Stderr
}

// stepLog writes the job's log: every line a step prints and every message
// the entrypoint prints, each tagged with the time it was produced and the
// forge step running then (types.FormatLogLine, #24). The controller reads
// the log long after, in bursts, and apart from state.jsonl, so it can't
// place a line itself.
type stepLog struct {
	mu   sync.Mutex
	out  io.Writer
	step int
}

func newStepLog(out io.Writer) *stepLog {
	return &stepLog{out: out, step: -1}
}

// setStep tags the lines from here on with a forge step (-1 for none).
func (l *stepLog) setStep(step int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.step = step
}

func (l *stepLog) emit(content []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// A lost line can't be reported anywhere but the log itself.
	_, _ = io.WriteString(l.out, types.FormatLogLine(time.Now(), l.step, string(content))+"\n")
}

// Write logs p, the entrypoint's own message, a tagged line per line.
func (l *stepLog) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimSuffix(string(p), "\n"), "\n") {
		l.emit([]byte(line))
	}
	return len(p), nil
}

// relay logs each line read from r until r ends; a last line without a
// newline is logged too.
func (l *stepLog) relay(r io.Reader) {
	br := bufio.NewReaderSize(r, maxLogLine)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			l.emit(bytes.TrimSuffix(line, []byte("\n")))
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return
		}
	}
}

// run runs cmd with its stdout and stderr on one pipe relayed into the log,
// and returns once cmd has exited and all it wrote is logged, so that the
// step's end event follows its last line. A background process still holding
// the pipe gets drainGrace; what it writes later is logged under whichever
// step is running then.
func (l *stepLog) run(cmd *exec.Cmd) error {
	r, w, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("creating output pipe: %w", err)
	}
	cmd.Stdout, cmd.Stderr = w, w
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer r.Close()
		l.relay(r)
	}()
	err = runCommand(cmd)
	w.Close()
	select {
	case <-done:
	case <-time.After(drainGrace):
	}
	return err
}
