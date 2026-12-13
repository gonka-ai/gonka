package sseframe

import "testing"

func TestIndexEventEnd_StrictLFAndCRLF(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{name: "lf blank", in: "data: x\n\n", want: 9},
		{name: "crlf blank", in: "data: x\r\n\r\n", want: 11},
		{name: "two lf events", in: "a\n\nb\n\n", want: 3},
		{name: "no blank", in: "data: x\n", want: -1},
		{name: "mixed crlf then lf rejected", in: "data: x\r\n\n", want: -1},
		{name: "mixed lf then crlf rejected", in: "data: x\n\r\n", want: -1},
		{name: "multi-cr rejected", in: "data: x\n\r\r\n", want: -1},
		{name: "empty", in: "", want: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IndexEventEnd([]byte(tc.in)); got != tc.want {
				t.Fatalf("IndexEventEnd(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestEventTerminated(t *testing.T) {
	if !EventTerminated([]byte("data: x\n\n")) {
		t.Fatal("LF event should be terminated")
	}
	if !EventTerminated([]byte("data: x\r\n\r\n")) {
		t.Fatal("CRLF event should be terminated")
	}
	if EventTerminated([]byte("data: x\r\n\n")) {
		t.Fatal("mixed EOL must not count as terminated")
	}
	if EventTerminated([]byte("data: x\n")) {
		t.Fatal("unterminated line must not count as terminated")
	}
}
