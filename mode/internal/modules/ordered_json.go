package modules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const maxOrderedJSONDepth = 64

type orderedJSONKind uint8

const (
	jsonNull orderedJSONKind = iota
	jsonBool
	jsonNumber
	jsonString
	jsonArray
	jsonObject
)

type orderedJSONEntry struct {
	Key   string
	Value *orderedJSONValue
}

// orderedJSONValue represents a parsed JSON value whose object entries preserve
// exact source declaration order. Node.js package.json "exports" and "imports"
// conditional maps depend on key declaration order and cannot use Go maps.
type orderedJSONValue struct {
	Kind    orderedJSONKind
	Bool    bool
	Num     string
	Str     string
	Arr     []*orderedJSONValue
	Entries []orderedJSONEntry
}

func (v *orderedJSONValue) get(key string) (*orderedJSONValue, bool) {
	if v == nil || v.Kind != jsonObject {
		return nil, false
	}
	for _, e := range v.Entries {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

func (v *orderedJSONValue) getString(key string) (string, bool) {
	val, ok := v.get(key)
	if !ok || val == nil || val.Kind != jsonString {
		return "", false
	}
	return val.Str, true
}

func parseOrderedJSON(raw []byte) (*orderedJSONValue, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := decodeOrderedValue(dec, 0)
	if err != nil {
		return nil, err
	}
	// Reject trailing garbage after the root JSON value.
	if tok, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("unexpected trailing JSON token %v", tok)
	}
	return val, nil
}

func decodeOrderedValue(dec *json.Decoder, depth int) (*orderedJSONValue, error) {
	if depth > maxOrderedJSONDepth {
		return nil, errors.New("JSON nesting depth limit exceeded")
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	return decodeOrderedFromToken(dec, tok, depth)
}

func decodeOrderedFromToken(dec *json.Decoder, tok json.Token, depth int) (*orderedJSONValue, error) {
	switch t := tok.(type) {
	case nil:
		return &orderedJSONValue{Kind: jsonNull}, nil
	case bool:
		return &orderedJSONValue{Kind: jsonBool, Bool: t}, nil
	case json.Number:
		return &orderedJSONValue{Kind: jsonNumber, Num: t.String()}, nil
	case string:
		return &orderedJSONValue{Kind: jsonString, Str: t}, nil
	case json.Delim:
		switch t {
		case '{':
			obj := &orderedJSONValue{Kind: jsonObject}
			idxByKey := make(map[string]int)
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("expected JSON object key string, got %T", keyTok)
				}
				val, err := decodeOrderedValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				// Match JS JSON.parse semantics on duplicate keys: keep first
				// property order position while last value wins.
				if idx, exists := idxByKey[key]; exists {
					obj.Entries[idx].Value = val
				} else {
					idxByKey[key] = len(obj.Entries)
					obj.Entries = append(obj.Entries, orderedJSONEntry{Key: key, Value: val})
				}
			}
			endTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if endTok != json.Delim('}') {
				return nil, fmt.Errorf("expected '}', got %v", endTok)
			}
			return obj, nil

		case '[':
			arr := &orderedJSONValue{Kind: jsonArray}
			for dec.More() {
				val, err := decodeOrderedValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				arr.Arr = append(arr.Arr, val)
			}
			endTok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			if endTok != json.Delim(']') {
				return nil, fmt.Errorf("expected ']', got %v", endTok)
			}
			return arr, nil

		default:
			return nil, fmt.Errorf("unexpected JSON delimiter %q", t)
		}
	default:
		return nil, fmt.Errorf("unexpected JSON token %T", tok)
	}
}
