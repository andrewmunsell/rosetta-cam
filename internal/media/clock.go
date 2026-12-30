package media

import (
	"fmt"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // Named zones also work in minimal Docker images.
)

const layoutEnv = "ROSETTA_CAM_DATETIME_FORMAT"

// Keep the user-facing format independent of the Go reference date.
// Format one directive at a time so literal digits are never reinterpreted.
var directives = map[byte]string{
	'Y': "2006", 'y': "06", 'm': "01", 'd': "02", 'e': "_2",
	'a': "Mon", 'A': "Monday", 'b': "Jan", 'B': "January",
	'H': "15", 'I': "03", 'M': "04", 'S': "05", 'p': "PM",
	'Z': "MST", 'z': "-0700", 'F': "2006-01-02", 'T': "15:04:05",
	'R': "15:04", 'r': "03:04:05 PM", '%': "%",
}

type sleepClock struct {
	zone   *time.Location
	layout string
}

// ValidateClock allows configuration validation without starting media.
func ValidateClock() error {
	_, err := clockFromEnv()
	return err
}

func clockFromEnv() (sleepClock, error) {
	key := layoutEnv
	format := os.Getenv(key)
	if format == "" {
		// Apple Silicon's amd64 emulator reserves all ROSETTA_ variables.
		key = "RCAM_DATETIME_FORMAT"
		format = os.Getenv(key)
	}
	c := sleepClock{zone: time.Local, layout: format}
	if name, ok := os.LookupEnv("TZ"); ok {
		if name == "" {
			c.zone = time.UTC
		} else {
			var err error
			c.zone, err = time.LoadLocation(name)
			if err != nil {
				return c, fmt.Errorf("TZ: use an IANA time zone such as America/Los_Angeles or UTC")
			}
		}
	}
	if c.layout == "" {
		c.layout = "%Y-%m-%d %H:%M:%S"
	}
	if len(c.layout) > 96 {
		return c, fmt.Errorf("%s: format exceeds 96 bytes", key)
	}
	hasTime := false
	for i := 0; i < len(c.layout); i++ {
		ch := c.layout[i]
		if ch == '%' {
			i++
			if i == len(c.layout) || directives[c.layout[i]] == "" {
				return c, fmt.Errorf("%s: invalid time directive at position %d", key, i)
			}
			hasTime = hasTime || c.layout[i] != '%'
		} else if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune(" #?.-_/:,;+'\"()[]|\\@=!", rune(ch))) {
			return c, fmt.Errorf("%s: unsupported display character at position %d", key, i+1)
		}
	}
	if !hasTime {
		return c, fmt.Errorf("%s: expected date or time directives such as %%Y-%%m-%%d %%H:%%M:%%S", key)
	}
	return c, nil
}

func (c sleepClock) subtitle(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	at = at.In(c.zone)
	var b strings.Builder
	b.WriteString("SINCE ")
	for i := 0; i < len(c.layout); i++ {
		if c.layout[i] != '%' {
			b.WriteByte(c.layout[i])
			continue
		}
		i++
		b.WriteString(at.Format(directives[c.layout[i]]))
	}
	return b.String()
}
