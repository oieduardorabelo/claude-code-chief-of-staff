package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	tea "github.com/charmbracelet/bubbletea"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

// prog is set in main so pane goroutines can wake the UI.
var prog *tea.Program

// paneSettings is the --settings JSON (hooks) given to every claude cccos runs.
var paneSettings string

type paneOutputMsg struct{}
type paneExitMsg struct {
	id  string
	err error
}

// pane is a claude session running inside cccos, on its own pty, drawn by a
// virtual terminal emulator.
type pane struct {
	s      *Session
	cmd    *exec.Cmd
	pty    *os.File
	mu     sync.RWMutex // guards emu; held only for in-memory work, never for I/O
	emu    *vt.Emulator
	w, h   int
	dirty  atomic.Bool // a redraw msg is in flight
	exited atomic.Bool
	typed  bool // the user typed into this pane since the last submit
	in     *inQueue

	mouseOn atomic.Bool // the child turned on mouse reporting
	scroll  int         // lines scrolled back into history (0 = live); UI goroutine only
}

var decModeRe = regexp.MustCompile(`\x1b\[\?([0-9;]+)([hl])`)

// trackModes watches child output for mouse reporting being switched on
// or off (DEC modes 1000, 1002, 1003).
func (p *pane) trackModes(b []byte) {
	if !bytes.Contains(b, []byte("\x1b[?")) {
		return
	}
	for _, m := range decModeRe.FindAllSubmatch(b, -1) {
		for _, n := range strings.Split(string(m[1]), ";") {
			if n == "1000" || n == "1002" || n == "1003" {
				p.mouseOn.Store(string(m[2]) == "h")
			}
		}
	}
}

// inQueue buffers input for the child without limit, so the UI never
// blocks on a child that is busy. Never write input through the emulator:
// its Send*/Paste hold the emulator lock while writing, which deadlocks
// when the child is blocked printing output that we can't take in.
type inQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool
}

func newInQueue() *inQueue {
	q := &inQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *inQueue) push(b []byte) {
	q.mu.Lock()
	if !q.closed {
		q.buf = append(q.buf, b...)
	}
	q.mu.Unlock()
	q.cond.Signal()
}

func (q *inQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.buf = nil
	q.mu.Unlock()
	q.cond.Broadcast()
}

// drain writes queued input to w until the queue is closed or w fails.
func (q *inQueue) drain(w io.Writer) {
	for {
		q.mu.Lock()
		for len(q.buf) == 0 && !q.closed {
			q.cond.Wait()
		}
		if q.closed {
			q.mu.Unlock()
			return
		}
		b := q.buf
		q.buf = nil
		q.mu.Unlock()
		if _, err := w.Write(b); err != nil {
			q.close()
			return
		}
	}
}

// write sends raw input to the child. It never blocks.
func (p *pane) write(s string) { p.in.push([]byte(s)) }

// paste sends text as a bracketed paste, so newlines don't submit it.
func (p *pane) paste(s string) { p.write("\x1b[200~" + s + "\x1b[201~") }

// childEnv is our env minus anything that tells claude which outer
// terminal or parent session it runs in: inside cccos, the terminal is
// cccos's emulator and every agent is a top-level session.
func childEnv() []string {
	drop := []string{"TERM=", "TERM_PROGRAM=", "TERM_PROGRAM_VERSION=", "COLORTERM=",
		"GHOSTTY_", "ITERM_", "KITTY_", "WEZTERM_", "ALACRITTY_", "TMUX", "ZELLIJ", "VSCODE_", "LC_TERMINAL",
		// markers of a parent claude session (set when cccos runs from inside one);
		// a worker must be its own top-level session
		"CLAUDECODE=", "CLAUDE_PID=", "CLAUDE_EFFORT=", "CLAUDE_CODE_ENTRYPOINT=", "CLAUDE_CODE_EXECPATH=",
		"CLAUDE_CODE_SESSION_ID=", "CLAUDE_CODE_SESSION_ATTENDED=", "CLAUDE_CODE_CHILD_",
		"CLAUDE_CODE_MESSAGING_"}
	var env []string
outer:
	for _, kv := range os.Environ() {
		for _, d := range drop {
			if strings.HasPrefix(kv, d) {
				continue outer
			}
		}
		env = append(env, kv)
	}
	return append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
}

// paneStarter starts agent sessions; tests swap it for something harmless.
var paneStarter = startPaneCmd

func startPane(s *Session, w, h int) (*pane, error) {
	return startPaneCmd(s, s.Cwd, w, h, "claude", "--resume", s.ID)
}

func startPaneCmd(s *Session, dir string, w, h int, name string, args ...string) (*pane, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return nil, err
	}
	if name == "claude" && paneSettings != "" {
		args = append([]string{"--settings", paneSettings}, args...)
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = childEnv()
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
	if err != nil {
		return nil, err
	}
	p := &pane{s: s, cmd: cmd, pty: f, emu: vt.NewEmulator(w, h), w: w, h: h, in: newInQueue()}
	go p.in.drain(f)

	// child output -> emulator
	go func() {
		buf := make([]byte, 64*1024)
		var osc oscTitleFilter
		for {
			n, err := f.Read(buf)
			if n > 0 {
				p.trackModes(buf[:n])
				data := osc.feed(buf[:n])
				p.mu.Lock()
				_, _ = p.emu.Write(data)
				p.mu.Unlock()
				p.wake()
			}
			if err != nil {
				return
			}
		}
	}()
	// emulator replies to terminal queries -> input queue. This must never
	// block: the emulator writes replies while holding its lock.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := p.emu.Read(buf)
			if n > 0 {
				p.in.push(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	// exit
	go func() {
		err := cmd.Wait()
		p.exited.Store(true)
		p.in.close()
		// end the reply reader by closing the emulator's reply pipe. Not
		// emu.Close(): that flips a flag the readers check without a lock.
		if c, ok := p.emu.InputPipe().(io.Closer); ok {
			_ = c.Close()
		}
		_ = f.Close()
		if prog != nil {
			prog.Send(paneExitMsg{s.ID, err})
		}
	}()
	return p, nil
}

// wake asks the UI for a redraw, coalescing bursts of output into one msg.
func (p *pane) wake() {
	if prog != nil && p.dirty.CompareAndSwap(false, true) {
		go prog.Send(paneOutputMsg{})
	}
}

func (p *pane) resize(w, h int) {
	if w < 10 || h < 3 || (w == p.w && h == p.h) || p.exited.Load() {
		return
	}
	p.w, p.h = w, h
	p.mu.Lock()
	p.emu.Resize(w, h)
	p.mu.Unlock()
	_ = pty.Setsize(p.pty, &pty.Winsize{Cols: uint16(w), Rows: uint16(h)})
}

func (p *pane) close() {
	if p.cmd.Process != nil && !p.exited.Load() {
		_ = p.cmd.Process.Signal(syscall.SIGHUP)
	}
}

// scrollBy moves the view n lines back into history (negative = toward
// live). It returns the new offset.
func (p *pane) scrollBy(n int) int {
	p.mu.RLock()
	max := p.emu.ScrollbackLen()
	if p.emu.IsAltScreen() {
		max = 0
	}
	p.mu.RUnlock()
	p.scroll += n
	if p.scroll > max {
		p.scroll = max
	}
	if p.scroll < 0 {
		p.scroll = 0
	}
	return p.scroll
}

// render draws the emulator screen as h lines of exactly w cells. When
// scrolled back, the top of the view comes from the scrollback.
func (p *pane) render(focused bool) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	cur := p.emu.CursorPosition()
	sb := 0
	if !p.emu.IsAltScreen() {
		sb = p.emu.ScrollbackLen()
	}
	off := p.scroll
	if off > sb {
		off = sb
	}
	showCur := focused && off == 0 && !p.emu.CursorHidden()
	top := sb - off // index of the first visible line in scrollback+screen
	lines := make([]string, p.h)
	var b strings.Builder
	for y := 0; y < p.h; y++ {
		b.Reset()
		var prev uv.Style
		li := top + y
		for x := 0; x < p.w; {
			var c *uv.Cell
			if li < sb {
				c = p.emu.ScrollbackCellAt(x, li)
			} else {
				c = p.emu.CellAt(x, li-sb)
			}
			content, width, st := " ", 1, uv.Style{}
			if c != nil {
				st = c.Style
				if c.Content != "" {
					content, width = c.Content, c.Width
				}
				if width < 1 {
					width = 1
				}
			}
			if showCur && x == cur.X && li-sb == cur.Y {
				st.Attrs ^= uv.AttrReverse
			}
			if !st.Equal(&prev) {
				b.WriteString("\x1b[0m")
				b.WriteString(st.String())
				prev = st
			}
			if x+width > p.w { // wide char that doesn't fit
				content, width = " ", 1
			}
			b.WriteString(content)
			x += width
		}
		b.WriteString("\x1b[0m")
		lines[y] = b.String()
	}
	return lines
}

// sendKey forwards a key press from cccos to the child.
func (p *pane) sendKey(k tea.KeyMsg) {
	p.scroll = 0 // typing jumps back to live
	if p.exited.Load() {
		return
	}
	switch k.Type {
	case tea.KeyEnter, tea.KeyCtrlC, tea.KeyEsc:
		p.typed = false // submitted, or input cleared / cancelled
	case tea.KeyRunes, tea.KeySpace:
		p.typed = true
	}
	if k.Paste {
		p.paste(string(k.Runes))
		return
	}
	alt := ""
	if k.Alt {
		alt = "\x1b"
	}
	// control codes: bubbletea key types 0..31 and 127 are the raw bytes
	// (enter, tab, backspace, esc, ctrl+letter, ...)
	if k.Type >= 0 && (k.Type < 32 || k.Type == 127) {
		p.write(alt + string(rune(k.Type)))
		return
	}
	switch k.Type {
	case tea.KeyRunes:
		p.write(alt + string(k.Runes))
		return
	case tea.KeySpace:
		p.write(alt + " ")
		return
	}
	if seq, ok := keySeq(k.Type, k.Alt); ok {
		p.write(seq)
	}
}

// keySeq is the xterm sequence for a special key. Modifiers use the
// CSI 1;<mod> form (2 shift, 3 alt, 5 ctrl).
func keySeq(t tea.KeyType, alt bool) (string, bool) {
	csi := func(final string, mod int) string {
		if alt {
			mod += 2 // xterm: alt adds 2 (1+2=3 alt, 2+2=4 shift+alt, 5+2=7 ctrl+alt)
		}
		if mod <= 1 {
			return "\x1b[" + final
		}
		return fmt.Sprintf("\x1b[1;%d%s", mod, final)
	}
	tilde := func(n int) string {
		if alt {
			return fmt.Sprintf("\x1b[%d;3~", n)
		}
		return fmt.Sprintf("\x1b[%d~", n)
	}
	switch t {
	case tea.KeyUp:
		return csi("A", 1), true
	case tea.KeyDown:
		return csi("B", 1), true
	case tea.KeyRight:
		return csi("C", 1), true
	case tea.KeyLeft:
		return csi("D", 1), true
	case tea.KeyShiftUp:
		return csi("A", 2), true
	case tea.KeyShiftDown:
		return csi("B", 2), true
	case tea.KeyShiftRight:
		return csi("C", 2), true
	case tea.KeyShiftLeft:
		return csi("D", 2), true
	case tea.KeyCtrlUp:
		return csi("A", 5), true
	case tea.KeyCtrlDown:
		return csi("B", 5), true
	case tea.KeyCtrlRight:
		return csi("C", 5), true
	case tea.KeyCtrlLeft:
		return csi("D", 5), true
	case tea.KeyHome:
		return csi("H", 1), true
	case tea.KeyEnd:
		return csi("F", 1), true
	case tea.KeyShiftTab:
		return "\x1b[Z", true
	case tea.KeyInsert:
		return tilde(2), true
	case tea.KeyDelete:
		return tilde(3), true
	case tea.KeyPgUp:
		return tilde(5), true
	case tea.KeyPgDown:
		return tilde(6), true
	case tea.KeyF1:
		return "\x1bOP", true
	case tea.KeyF2:
		return "\x1bOQ", true
	case tea.KeyF3:
		return "\x1bOR", true
	case tea.KeyF4:
		return "\x1bOS", true
	case tea.KeyF5:
		return tilde(15), true
	case tea.KeyF6:
		return tilde(17), true
	case tea.KeyF7:
		return tilde(18), true
	case tea.KeyF8:
		return tilde(19), true
	case tea.KeyF9:
		return tilde(20), true
	case tea.KeyF10:
		return tilde(21), true
	case tea.KeyF11:
		return tilde(23), true
	case tea.KeyF12:
		return tilde(24), true
	}
	return "", false
}
