package util

import (
	"encoding/json"
	"maps"
)

func MapToStruct(s any, v any) error {
	if s == nil {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func DeepClone[T any](v *T) *T {
	if v == nil {
		return nil
	}

	var t T
	b, err := json.Marshal(v)
	if err != nil {
		return &t
	}
	json.Unmarshal(b, &t)
	return &t
}

// MergeMap returns a new map with everything in add and what else is in old. Go ends the program
// when a map changes while somebody reads it, so one that others may be reading is replaced instead.
// Added in this fork.
func MergeMap(old, add map[string]string) map[string]string {
	merged := make(map[string]string, len(old)+len(add))
	maps.Copy(merged, old)
	maps.Copy(merged, add)
	return merged
}

// Ptr returns a pointer to the given value.
func Ptr[T any](v T) *T {
	return &v
}

// BoolPtr returns a pointer to a bool value.
func BoolPtr(v bool) *bool {
	return &v
}
