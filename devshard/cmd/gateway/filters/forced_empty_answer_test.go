package filters

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

const forcedEndOfSequenceFields = `"stop_token_ids":[1,2,3],"stop":["a","e","i","o","u"]`

// Test flow:
//  1. For each built-in model under its own preset, normalize a request whose logit_bias forces token 2 at the maximum bias of 100 and whose stop_token_ids and stop strings cover likely first tokens.
//  2. Assert the request with logit_bias is rejected, and the same stop_token_ids and stop reach the host exactly as sent when logit_bias is omitted.
func TestARequestThatForcesAnEmptyAnswerRejectsLogitBias(t *testing.T) {
	for _, model := range []string{presetsTestQwenModel, kimiModelID, minimaxModelID, glm53FlashModelID} {
		t.Run(model, func(t *testing.T) {
			profile := BuiltInProfileFor(model)
			prefix := `{"model":"` + model + `","messages":[{"role":"user","content":"x"}],`
			options := Options{
				Profiles:            NewProfileSet(map[string]*Profile{model: profile}),
				StopTokenVocabulary: fixedVocabulary(testVocabularySize),
			}
			biased := prefix + `"logit_bias":{"2":100},` + forcedEndOfSequenceFields + `}`
			if _, err := NormalizeRequest([]byte(biased), options); ErrorStatus(err, http.StatusOK) != http.StatusBadRequest {
				t.Fatalf("NormalizeRequest() error = %v, want 400 for logit_bias", err)
			}
			body := prefix + forcedEndOfSequenceFields + `}`
			result, err := NormalizeRequest([]byte(body), options)
			if err != nil {
				t.Fatalf("NormalizeRequest() error = %v, want the request accepted", err)
			}
			var sent, forwarded map[string]any
			if err := json.Unmarshal([]byte(`{`+forcedEndOfSequenceFields+`}`), &sent); err != nil {
				t.Fatalf("unmarshal sent fields: %v", err)
			}
			if err := json.Unmarshal(result.Body, &forwarded); err != nil {
				t.Fatalf("unmarshal normalized body: %v", err)
			}
			for field, value := range sent {
				if !reflect.DeepEqual(forwarded[field], value) {
					t.Errorf("%s forwarded = %v, want %v as sent", field, forwarded[field], value)
				}
			}
		})
	}
}
