package eufy

import (
	"bytes"
	"io"
	"log"
	"strings"
	"testing"
)

func TestTraceWriterRejectsArbitraryWorkerOutput(t *testing.T) {
	var output bytes.Buffer
	writer := &traceWriter{logger: log.New(&output, "", 0)}
	for _, data := range []string{
		"SDK diagnostic\nRC1 123 ",
		"first-keyframe 456\nRC1 1 unknown 8\nRC1 2 cold 34 device\n",
		"RC1 0 warm 8\nRC1 -1 warm 9\nRC1 2 cold 86400001\nRC1 2 cold -1\n",
		"RC1 18446744073709551616 failed 1\nRC1 1 warm 9\r\n",
		strings.Repeat("x", 256<<10), "RC1 22 warm 1\n",
		"RC1 18446744073709551615 wake 0\nRC1 3 unfinished",
	} {
		if n, err := io.WriteString(writer, data); n != len(data) || err != nil {
			t.Fatal("writer failed to drain child stdout")
		}
	}
	want := "perf adapter=eufy session=123 stage=first-keyframe elapsed_ms=456\n" +
		"perf adapter=eufy session=18446744073709551615 stage=wake elapsed_ms=0\n"
	if output.String() != want {
		t.Fatalf("unexpected output %q", output.String())
	}
}
