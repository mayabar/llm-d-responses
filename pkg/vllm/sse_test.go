package vllm

import (
	"bufio"
	"bytes"
	"strings"
	"testing"
)

func TestSplitSSE_LFTerminator(t *testing.T) {
	in := "event: a\ndata: 1\n\nevent: b\ndata: 2\n\n"
	sc := bufio.NewScanner(strings.NewReader(in))
	sc.Split(splitSSE)

	var got []string
	for sc.Scan() {
		got = append(got, sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scanner err: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2: %q", len(got), got)
	}
	if got[0] != "event: a\ndata: 1\n\n" {
		t.Fatalf("event 1 = %q", got[0])
	}
	if got[1] != "event: b\ndata: 2\n\n" {
		t.Fatalf("event 2 = %q", got[1])
	}
}

func TestSplitSSE_CRLFTerminator(t *testing.T) {
	in := "event: a\r\ndata: 1\r\n\r\nevent: b\r\ndata: 2\r\n\r\n"
	sc := bufio.NewScanner(strings.NewReader(in))
	sc.Split(splitSSE)

	var got []string
	for sc.Scan() {
		got = append(got, sc.Text())
	}
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}
	if !strings.HasSuffix(got[0], "\r\n\r\n") {
		t.Fatalf("event 1 should keep CRLF terminator: %q", got[0])
	}
}

func TestSplitSSE_TrailingPartialReturnedAtEOF(t *testing.T) {
	in := "event: a\ndata: 1\n" // no terminating blank line
	sc := bufio.NewScanner(strings.NewReader(in))
	sc.Split(splitSSE)

	var got []string
	for sc.Scan() {
		got = append(got, sc.Text())
	}
	if len(got) != 1 || got[0] != in {
		t.Fatalf("partial-at-EOF handling wrong: %q", got)
	}
}

func TestSplitSSE_EmptyInput(t *testing.T) {
	sc := bufio.NewScanner(bytes.NewReader(nil))
	sc.Split(splitSSE)
	if sc.Scan() {
		t.Fatalf("scanner unexpectedly produced a token from empty input: %q", sc.Text())
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scanner err: %v", err)
	}
}

func TestParseSSE_NameAndData(t *testing.T) {
	name, data := parseSSE([]byte("event: response.completed\ndata: {\"x\":1}\n\n"))
	if name != "response.completed" {
		t.Fatalf("name = %q", name)
	}
	if string(data) != ` {"x":1}` {
		// parseSSE preserves the leading space after `data:`; only the trailing
		// newline is stripped.
		t.Fatalf("data = %q", string(data))
	}
}

func TestParseSSE_MultilineDataConcatWithNewline(t *testing.T) {
	name, data := parseSSE([]byte("event: e\ndata: line1\ndata: line2\n\n"))
	if name != "e" {
		t.Fatalf("name = %q", name)
	}
	if string(data) != " line1\n line2" {
		t.Fatalf("data = %q", string(data))
	}
}

func TestParseSSE_IgnoresUnknownFields(t *testing.T) {
	name, data := parseSSE([]byte("id: 7\nretry: 1000\nevent: e\ndata: hi\n\n"))
	if name != "e" {
		t.Fatalf("name = %q", name)
	}
	if string(data) != " hi" {
		t.Fatalf("data = %q", string(data))
	}
}

func TestExtractResponseField_FromEnvelope(t *testing.T) {
	got := extractResponseField([]byte(`{"type":"response.completed","response":{"id":"r1"}}`))
	if string(got) != `{"id":"r1"}` {
		t.Fatalf("extracted = %q", string(got))
	}
}

func TestExtractResponseField_BareObjectFallback(t *testing.T) {
	in := []byte(`{"id":"r1","status":"completed"}`)
	got := extractResponseField(in)
	if string(got) != string(in) {
		t.Fatalf("expected fallback to bare object; got %q", string(got))
	}
}

func TestExtractResponseField_EmptyOrWhitespace(t *testing.T) {
	if got := extractResponseField([]byte("   ")); got != nil {
		t.Fatalf("whitespace should yield nil; got %q", got)
	}
	if got := extractResponseField(nil); got != nil {
		t.Fatalf("nil should yield nil; got %q", got)
	}
}
