package streamevidence

import (
	"encoding/json"

	"common/completionapi"
)

func Payload(lines []string) ([]byte, error) {
	return json.Marshal(completionapi.SerializedStreamedResponse{Events: lines})
}

func ProvesErrorMiss(payload []byte) bool {
	_, isError := completionapi.IsTerminalErrorResponse(payload)
	return isError
}
