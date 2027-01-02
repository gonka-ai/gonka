package testutil

import "strings"

const contentLineBytes = 255

func LongErrorStream(retainedBytes int) []byte {
	const opening, closing = `data: {"choices":[{"delta":{"content":"`, `"}}]}`
	content := opening + strings.Repeat("x", contentLineBytes-len(opening)-len(closing)) + closing
	var stream strings.Builder
	for held := 0; held <= retainedBytes; held += len(content) + 1 {
		stream.WriteString(content + "\n\n")
	}
	stream.WriteString(`data: {"error":{"code":500,"message":"out of memory","type":"InternalServerError"}}` + "\n\n")
	stream.WriteString("data: [DONE]\n\n")
	return []byte(stream.String())
}
