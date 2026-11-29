package cli

import (
	"strings"
	"testing"
)

func TestCappedBufferTruncationMarker(t *testing.T) {
	b := newCappedBuffer(32)
	_, _ = b.Write([]byte(strings.Repeat("a", 20)))
	_, _ = b.Write([]byte(strings.Repeat("b", 50)))
	got := b.StringWithMarker("/tmp/report.md")
	if !strings.HasPrefix(got, strings.Repeat("a", 20)+strings.Repeat("b", 12)) {
		t.Errorf("unexpected truncated prefix: %q", got)
	}
	if !strings.Contains(got, "... (truncated; see reportPath: /tmp/report.md)") {
		t.Errorf("missing truncation marker: %q", got)
	}
}
