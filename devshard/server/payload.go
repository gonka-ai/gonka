package server

import "fmt"

func PayloadKey(escrowID string, inferenceID uint64) string {
	return fmt.Sprintf("devshard:%s:%d", escrowID, inferenceID)
}
