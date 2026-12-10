package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

func parseSecurityContext(value string, out any) error {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "{") {
		return fmt.Errorf("security context must be a JSON object")
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("decoding security context: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("security context must contain exactly one JSON object")
	}
	return nil
}
