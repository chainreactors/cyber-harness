package truncate

import (
	"strings"
	"testing"
)

func TestSamplesCountsAllAndKeepsDistinctClippedExamples(t *testing.T) {
	s := NewSamples(2, 20)
	s.Add("dial tcp: connection refused")
	s.Add("dial tcp:\n  connection refused")
	s.Add("")
	s.Add("i/o timeout")
	s.Add("EOF")

	if got := s.Total(); got != 5 {
		t.Fatalf("Total() = %d, want 5", got)
	}
	items := s.Items()
	want := []string{"dial tcp: connect...", "i/o timeout"}
	if strings.Join(items, "|") != strings.Join(want, "|") {
		t.Fatalf("Items() = %q, want %q", items, want)
	}
}
