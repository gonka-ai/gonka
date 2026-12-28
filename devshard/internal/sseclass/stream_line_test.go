package sseclass

import (
	"strings"
	"testing"
)

// Test flow:
//  1. Write each sample line into StreamLine one byte at a time, three bytes at a time, and as one write.
//  2. Fold the streamed line from an empty prior fold.
//  3. Assert that fold equals FoldLine on the whole line.
func TestStreamLineMatchesFoldLine(t *testing.T) {
	lines := []string{
		`data: {"choices":[{"delta":{"role":"assistant"}}]}`,
		`data: {"choices":[{"delta":{"content":"a"}}]}`,
		`data: {"choices":[{"delta":{"content":""}}]}`,
		`data: {"choices":[{"message":{"content":"hi"}}]}`,
		`data: {"choices":[{"delta":{"reasoning":"x"}}]}`,
		`data: [DONE]`,
		`data: [DONE] `,
		`data: not-json`,
		`data: {"error":{"message":"x"}}`,
		`data: {"error":false}`,
		`data: {"error":null}`,
		`data: {"object":"error"}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`data: {"choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}`,
		`data: {"usage":{"completion_tokens":1}}`,
		`data: {"devshard_receipt":{}}`,
		`data: {"devshard_meta":{"k":1},"choices":[{"delta":{"content":"a"}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"id":"x"}]}}]}`,
		`: keep-alive`,
		`data: {"choices":[{"delta":{"role":"assistant","pad":"` + strings.Repeat("x", 64) + `"}}]}`,
		`data: {"Choices":[{"Delta":{"Content":"x"}}]}`,
		`data: {"choices":[{"delta":{"content":"a","content":""}}]}`,
		`data: {"choices":[{"delta":{"content":5}}]}`,
		`data: {"choices":{}}`,
		`data: {"choices":[{"delta":{"\u0063ontent":"x"}}]}`,
		`data: {"devshard\u005freceipt":{},"choices":[{"delta":{"content":"x"}}]}`,
		`data: ` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
		`data: {"a":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `}`,
		`data: {"choices":[{"delta":{"content":"` + strings.Repeat("a", 80) + `","content":""}}]}`,
		`data: {"choices":[{"delta":{"role":"` + strings.Repeat("a", 80) + `\q"}}]}`,
		"data: {\"choices\":[{\"delta\":{\"role\":\"" + strings.Repeat("a", 80) + "\x01\"}}]}",
		`data: `,
		`data:    `,
		`data:`,
		`data:{"choices":[{"delta":{"content":"a"}}]}`,
		`data:[DONE]`,
		`data:{"devshard_receipt":{}}`,
		`data:{"error":{"message":"x"}}`,
		`data:{"choices":[{"delta":{"tool_calls":[]}}]}`,
		`database:{"choices":[{"delta":{"content":"a"}}]}`,
	}
	for _, line := range lines {
		for _, n := range []int{1, 3, len(line)} {
			if n == 0 {
				n = 1
			}
			var s StreamLine
			b := []byte(line)
			for len(b) > 0 {
				take := n
				if take > len(b) {
					take = len(b)
				}
				s.Write(b[:take])
				b = b[take:]
			}
			got := s.Fold(LineFold{})
			want := FoldLine(LineFold{}, []byte(line))
			if got != want {
				t.Errorf("chunk %d %q\n got %+v\nwant %+v", n, trim(line), got, want)
			}
		}
	}
}

// Test flow:
//  1. Fold a content line, then write a long role line and a long comment line into StreamLine three bytes at a time.
//  2. Fold each streamed line onto the content fold.
//  3. Assert that fold equals FoldLine of the same line onto the same prior fold.
func TestStreamLineFoldsIntoTheEvent(t *testing.T) {
	prev := FoldLine(LineFold{}, []byte(`data: {"choices":[{"delta":{"content":"a"}}]}`))
	lines := []string{
		`data: {"choices":[{"delta":{"role":"assistant","pad":"` + strings.Repeat("x", 4000) + `"}}]}`,
		":" + strings.Repeat(" ", 4000),
	}
	for _, line := range lines {
		var s StreamLine
		b := []byte(line)
		for len(b) > 0 {
			take := 3
			if take > len(b) {
				take = len(b)
			}
			s.Write(b[:take])
			b = b[take:]
		}
		got := s.Fold(prev)
		want := FoldLine(prev, []byte(line))
		if got != want {
			t.Fatalf("%q\n got %+v\nwant %+v", trim(line), got, want)
		}
	}
}

// Test flow:
//  1. Write a role line whose padding is one megabyte into StreamLine in 32 KiB pieces.
//  2. Fold the streamed line from an empty prior fold.
//  3. Assert that fold equals FoldLine on the same whole line.
func TestStreamLineLongRoleMatchesFoldLine(t *testing.T) {
	line := []byte(`data: {"choices":[{"delta":{"role":"assistant","pad":"` + strings.Repeat("x", 1<<20) + `"}}]}`)
	var s StreamLine
	for len(line) > 0 {
		take := 32 << 10
		if take > len(line) {
			take = len(line)
		}
		s.Write(line[:take])
		line = line[take:]
	}
	full := []byte(`data: {"choices":[{"delta":{"role":"assistant","pad":"` + strings.Repeat("x", 1<<20) + `"}}]}`)
	got := s.Fold(LineFold{})
	want := FoldLine(LineFold{}, full)
	if got != want {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func BenchmarkReduceRoleLine(b *testing.B) {
	line := []byte(`data: {"choices":[{"delta":{"role":"assistant","pad":"` + strings.Repeat("x", 1<<20) + `"}}]}`)
	b.SetBytes(int64(len(line)))
	var s StreamLine
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Reset()
		s.Write(line)
		_ = s.Fold(LineFold{})
	}
}

func BenchmarkFoldRoleLine(b *testing.B) {
	line := []byte(`data: {"choices":[{"delta":{"role":"assistant","pad":"` + strings.Repeat("x", 1<<20) + `"}}]}`)
	b.SetBytes(int64(len(line)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = FoldLine(LineFold{}, line)
	}
}

func trim(s string) string {
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}
