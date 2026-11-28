package main

// oscTitleFilter removes window-title sequences (OSC 0, 1 and 2) from a
// child's output before it reaches the emulator. The emulator's parser
// mishandles UTF-8 inside OSC strings: Claude Code sets titles like
// "✳ my session", and the parser would print the rest of the title as
// text over the screen. A pane doesn't need a window title anyway. Other
// OSC sequences (links, color queries) pass through unchanged. State is
// kept across calls, so sequences split between reads are handled.
type oscTitleFilter struct {
	state int    // 0 normal, 1 saw ESC, 2 in OSC, 3 in OSC and saw ESC
	buf   []byte // the OSC sequence so far (from ESC ])
}

func (f *oscTitleFilter) feed(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for _, c := range in {
		switch f.state {
		case 0:
			if c == 0x1b {
				f.state = 1
				continue
			}
			out = append(out, c)
		case 1:
			if c == ']' {
				f.state = 2
				f.buf = append(f.buf[:0], 0x1b, ']')
				continue
			}
			out = append(out, 0x1b)
			if c == 0x1b {
				continue // another ESC: stay in state 1
			}
			f.state = 0
			out = append(out, c)
		case 2:
			f.buf = append(f.buf, c)
			switch c {
			case 0x07: // BEL ends it
				out = f.flush(out)
			case 0x1b:
				f.state = 3
			default:
				if len(f.buf) > 1<<16 { // runaway: give up filtering it
					out = append(out, f.buf...)
					f.buf, f.state = f.buf[:0], 0
				}
			}
		case 3:
			f.buf = append(f.buf, c)
			if c == '\\' { // ESC \ (ST) ends it
				out = f.flush(out)
			} else {
				f.state = 2
			}
		}
	}
	return out
}

// flush ends an OSC sequence: titles are dropped, the rest passed on.
func (f *oscTitleFilter) flush(out []byte) []byte {
	b := f.buf[2:] // after ESC ]
	isTitle := len(b) >= 2 && (b[0] == '0' || b[0] == '1' || b[0] == '2') && b[1] == ';'
	if !isTitle {
		out = append(out, f.buf...)
	}
	f.buf, f.state = f.buf[:0], 0
	return out
}
