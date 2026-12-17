package tool

import (
	"slices"
	"testing"
)

func TestSplitAndJoinCommandLineRoundTrip(t *testing.T) {
	args := []string{
		"",
		"plain",
		"two words",
		"a'b",
		`a"b`,
		`C:\foo\bar\`,
		`\\server\share`,
		"$(id)",
		"`id`",
		"{a,b}",
		"*.txt",
		"file?.log",
		"[a-z]",
		"~root",
		"#not-a-comment",
		"!bang",
		"VAR=val",
		"http://example.test/?q=$(id)&x=1",
		"line1\n# line2\nline3",
	}

	line := JoinCommandLine("scan", args)
	got, err := SplitCommandLine(line)
	if err != nil {
		t.Fatalf("SplitCommandLine(%q): %v", line, err)
	}
	want := append([]string{"scan"}, args...)
	if !slices.Equal(got, want) {
		t.Fatalf("round-trip mismatch:\n got: %q\nwant: %q\nline: %s", got, want, line)
	}
}

func TestSplitCommandLinePreservesEmptyQuotesAndSingleQuoteBackslashes(t *testing.T) {
	got, err := SplitCommandLine(`cmd '' "" 'C:\foo\' 'a\nb' "#kept"`)
	if err != nil {
		t.Fatalf("SplitCommandLine: %v", err)
	}
	want := []string{"cmd", "", "", `C:\foo\`, `a\nb`, "#kept"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestJoinCommandLineQuotesShellMetacharacters(t *testing.T) {
	for _, dangerous := range []string{
		"$(touch /tmp/pwn)",
		"`id`",
		"http://target/?a=1&b=$(id)",
		"{a,b}",
		"*.go",
		"~user",
		"#comment",
		"!history",
		"FOO=bar",
		"",
	} {
		joined := JoinCommandLine("cmd", []string{dangerous})
		if joined == "cmd "+dangerous {
			t.Fatalf("dangerous arg %q was left unquoted: %q", dangerous, joined)
		}
	}
}
