package streamevidence

import (
	"encoding/json"

	"common/completionapi"
)

// See devshard/docs/gateway-protocol-library.md, "The claim payload".
func Payload(lines []string) ([]byte, error) {
	return json.Marshal(completionapi.SerializedStreamedResponse{Events: lines})
}

func ProvesErrorMiss(payload []byte) bool {
	_, isError := completionapi.IsTerminalErrorResponse(payload)
	return isError
}
