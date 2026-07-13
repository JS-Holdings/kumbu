package store

import "encoding/json"

// MarshalFields serializes a parsed-fields map for a text/JSON column; nil
// (an unstructured line) becomes the empty string, which every backend's
// compiler treats as "has no fields".
func MarshalFields(m map[string]any) string {
	if len(m) == 0 {
		return ""
	}
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(b)
}

// UnmarshalFields is the inverse of MarshalFields.
func UnmarshalFields(s string) map[string]any {
	if s == "" {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}
