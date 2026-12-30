package eufy

import (
	"log"
	"strconv"
	"strings"
)

// Never forward worker stdout. Accept only the small timing vocabulary and
// two unsigned numbers, even if an SDK accidentally prints diagnostic data.
// One writer per child also prevents partial lines surviving a restart.
type traceWriter struct {
	logger *log.Logger
	line   [64]byte
	used   int
}

func (w *traceWriter) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			if w.used < len(w.line) {
				w.report(string(w.line[:w.used]))
			}
			w.used = 0
		} else if w.used < len(w.line) {
			w.line[w.used] = b
			w.used++
		}
	}
	return len(p), nil
}

func (w *traceWriter) report(line string) {
	fields := strings.Split(line, " ")
	if len(fields) != 4 || fields[0] != "RC1" {
		return
	}
	session, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || session == 0 {
		return
	}
	elapsed, err := strconv.ParseUint(fields[3], 10, 32)
	if err != nil || elapsed > 86_400_000 {
		return
	}
	switch stage := fields[2]; stage {
	case "wake", "warm", "cold", "inventory-ready", "connect-start", "lookup-channels",
		"station-ready", "session-connected", "live-request", "media-command",
		"first-video-command", "first-video-unit", "first-keyframe", "first-packet",
		"battery-budget", "stopped", "ended", "failed":
		w.logger.Printf("perf adapter=eufy session=%d stage=%s elapsed_ms=%d", session, stage, elapsed)
	}
}
