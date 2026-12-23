package cli

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/spf13/cobra"
)

// stepProgress prints step-by-step progress with a live elapsed timer on TTY stderr.
type stepProgress struct {
	out     io.Writer
	isTTY   bool
	mu      sync.Mutex
	curStep int
	total   int
	label   string
	started time.Time
	stopCh  chan struct{}
	doneCh  chan struct{}
}

func newStepProgress(out io.Writer) *stepProgress {
	if out == nil {
		out = os.Stderr
	}
	tty := false
	if f, ok := out.(*os.File); ok {
		if fi, err := f.Stat(); err == nil {
			tty = (fi.Mode() & os.ModeCharDevice) != 0
		}
	}
	return &stepProgress{out: out, isTTY: tty}
}

// Step transitions from the previous active step (if any) to a new step.
func (p *stepProgress) Step(step, total int, label string) {
	p.stopCurrent(nil)

	p.mu.Lock()
	p.curStep = step
	p.total = total
	p.label = label
	p.started = time.Now()
	p.stopCh = make(chan struct{})
	p.doneCh = make(chan struct{})
	stopCh := p.stopCh
	doneCh := p.doneCh
	p.mu.Unlock()

	if !p.isTTY {
		_, _ = fmt.Fprintf(p.out, "[%d/%d] %s...\n", step, total, label)
		close(doneCh)
		return
	}

	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		idx := 0
		for {
			elapsed := time.Since(p.started).Round(time.Second)
			_, _ = fmt.Fprintf(p.out, "\r\033[K%s [%d/%d] %s... (%s)", frames[idx%len(frames)], step, total, label, elapsed)
			idx++
			select {
			case <-stopCh:
				return
			case <-ticker.C:
			}
		}
	}()
}

// Finish completes the active step (printing checkmark or error mark).
func (p *stepProgress) Finish(err error) {
	p.stopCurrent(err)
}

func runWithProgress(cmd *cobra.Command, quiet bool, label string, fn func() error) error {
	if quiet {
		return fn()
	}
	prog := newStepProgress(cmd.ErrOrStderr())
	prog.Step(1, 1, label)
	err := fn()
	prog.Finish(err)
	return err
}

func (p *stepProgress) stopCurrent(err error) {
	p.mu.Lock()
	if p.curStep == 0 {
		p.mu.Unlock()
		return
	}
	stopCh := p.stopCh
	doneCh := p.doneCh
	step := p.curStep
	total := p.total
	label := p.label
	elapsed := time.Since(p.started).Round(100 * time.Millisecond)
	p.curStep = 0
	p.stopCh = nil
	p.doneCh = nil
	p.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}

	mark := "✔"
	if err != nil {
		mark = "✖"
	}
	if p.isTTY {
		_, _ = fmt.Fprintf(p.out, "\r\033[K%s [%d/%d] %s (%s)\n", mark, step, total, label, elapsed)
	} else {
		_, _ = fmt.Fprintf(p.out, "%s [%d/%d] %s (%s)\n", mark, step, total, label, elapsed)
	}
}
