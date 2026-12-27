package escape

import (
	"strings"
	"testing"
	"time"
)

func TestLongEscapeRunsAreLinear(t *testing.T) {
	s := strings.Repeat("\r", 100<<10)
	start := time.Now()
	segs := Segments(s, Layout)
	if len(segs) != 1 || len(segs[0].Text) != 200<<10 {
		t.Fatalf("%d segments", len(segs))
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("100 KB of escapes took %v", d)
	}
}
