package filters

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

func decodeJSONObject(encoded []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errNotJSONObject
	}
	return object, nil
}

func mergeJSONObject(target, changes map[string]any) error {
	named := make([]string, 0, len(changes))
	for name, change := range changes {
		if slices.ContainsFunc(named, func(other string) bool { return strings.EqualFold(other, name) }) {
			return fmt.Errorf("the patch names %q in two spellings", strings.ToLower(name))
		}
		named = append(named, name)
		key := storedSpelling(target, name)
		nestedChanges, isObject := change.(map[string]any)
		if !isObject {
			target[key] = change
		} else {
			nested, exists := target[key].(map[string]any)
			if !exists {
				nested = map[string]any{}
			}
			if err := mergeJSONObject(nested, nestedChanges); err != nil {
				return err
			}
			target[key] = nested
		}
		if holdsNothing(target[key]) {
			delete(target, key)
		}
	}
	return nil
}

func storedSpelling(target map[string]any, name string) string {
	if _, exact := target[name]; exact {
		return name
	}
	for key := range target {
		if strings.EqualFold(key, name) {
			return key
		}
	}
	return name
}

func holdsNothing(value any) bool {
	object, isObject := value.(map[string]any)
	if !isObject {
		return value == nil
	}
	for _, nested := range object {
		if nested != nil {
			return false
		}
	}
	return true
}
