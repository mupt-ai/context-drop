package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type inputSchema struct {
	Positionals []string              `json:"x-cdrop-positionals"`
	Properties  map[string]inputField `json:"properties"`
	Required    []string              `json:"required"`
}

type inputField struct {
	Type  fieldType       `json:"type"`
	Items json.RawMessage `json:"items"`
}

// Optional Go fields can advertise a scalar and null. Use the scalar for
// flags. More general unions require explicit JSON to avoid guessing.
type fieldType string

func (typ *fieldType) UnmarshalJSON(b []byte) error {
	var single string
	if err := json.Unmarshal(b, &single); err == nil {
		*typ = fieldType(single)
		return nil
	}
	var types []string
	if err := json.Unmarshal(b, &types); err != nil {
		return err
	}
	for _, value := range types {
		if value == "null" {
			continue
		}
		if *typ != "" {
			return errors.New("ambiguous field type")
		}
		*typ = fieldType(value)
	}
	return nil
}

// modInput turns CLI arguments into a mod's input, coercing flag values to the schema's types.
func modInput(schema inputSchema, args []string) (map[string]any, bool, error) {
	input := map[string]any{}
	raw := false
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			positional = append(positional, a)
			continue
		}
		key, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		switch key {
		case "print-json":
			raw = true
			continue
		case "json":
			if !hasVal {
				if i+1 >= len(args) {
					return nil, false, errors.New("--json needs a value")
				}
				i++
				val = args[i]
			}
			if err := json.Unmarshal([]byte(val), &input); err != nil {
				return nil, false, fmt.Errorf("--json: %w", err)
			}
			if input == nil {
				return nil, false, errors.New("--json needs an object")
			}
			continue
		}
		prop, known := schema.Properties[key]
		if !known {
			return nil, false, fmt.Errorf("unknown flag --%s", key)
		}
		if !hasVal {
			if prop.Type == "boolean" {
				input[key] = true
				continue
			}
			if i+1 >= len(args) {
				return nil, false, fmt.Errorf("--%s needs a value", key)
			}
			i++
			val = args[i]
		}
		v, err := prop.coerce(val)
		if err != nil {
			return nil, false, fmt.Errorf("--%s: %w", key, err)
		}
		if prop.Type == "array" {
			prev, _ := input[key].([]any)
			input[key] = append(prev, v.([]any)...)
		} else {
			input[key] = v
		}
	}
	if len(positional) > 0 && len(schema.Positionals) > 0 {
		for i, key := range schema.Positionals {
			if _, ok := input[key]; ok {
				continue
			}
			field, ok := schema.Properties[key]
			if !ok {
				return nil, false, fmt.Errorf("unknown positional field %q", key)
			}
			text := positional[0]
			positional = positional[1:]
			if i == len(schema.Positionals)-1 && len(positional) > 0 {
				text += " " + strings.Join(positional, " ")
				positional = nil
			}
			v, err := field.coerce(text)
			if err != nil {
				return nil, false, err
			}
			input[key] = v
			if len(positional) == 0 {
				break
			}
		}
	}
	if len(positional) > 0 {
		var missing []string
		for _, r := range schema.Required {
			if _, ok := input[r]; !ok {
				missing = append(missing, r)
			}
		}
		if len(missing) != 1 {
			return nil, false, fmt.Errorf("unexpected argument %q; pass input as --FIELD VALUE", positional[0])
		}
		v, err := schema.Properties[missing[0]].coerce(strings.Join(positional, " "))
		if err != nil {
			return nil, false, err
		}
		input[missing[0]] = v
	}
	return input, raw, nil
}

func (field inputField) coerce(val string) (any, error) {
	switch field.Type {
	case "integer":
		return strconv.ParseInt(val, 10, 64)
	case "number":
		return strconv.ParseFloat(val, 64)
	case "boolean":
		return strconv.ParseBool(val)
	case "array":
		var list []any
		if strings.HasPrefix(strings.TrimSpace(val), "[") {
			err := json.Unmarshal([]byte(val), &list)
			return list, err
		}
		// A repeated flag contributes one item. Unknown item schemas keep
		// the original string. Nested arrays use the full JSON form above.
		var item inputField
		if json.Unmarshal(field.Items, &item) != nil || item.Type == "array" {
			return []any{val}, nil
		}
		value, err := item.coerce(val)
		return []any{value}, err
	case "object":
		var obj map[string]any
		err := json.Unmarshal([]byte(val), &obj)
		return obj, err
	}
	return val, nil
}
