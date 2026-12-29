package main

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

// All inbound v1 objects are flat, except for the integer version list.
// encoding/json alone accepts duplicate fields, case aliases and nulls.
func strict(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return errProtocol
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return errProtocol
	}
	obj := reflect.ValueOf(dst).Elem()
	fields := make(map[string]int, obj.NumField())
	for i := 0; i < obj.NumField(); i++ {
		name, _, _ := strings.Cut(obj.Type().Field(i).Tag.Get("json"), ",")
		if name != "" {
			fields[name] = i
		}
	}
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		index, known := fields[name]
		if err != nil || !ok || !known {
			return errProtocol
		}
		delete(fields, name)
		var value json.RawMessage
		if decoder.Decode(&value) != nil || string(value) == "null" || json.Unmarshal(value, obj.Field(index).Addr().Interface()) != nil {
			return errProtocol
		}
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		return errProtocol
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errProtocol
	}
	return nil
}
