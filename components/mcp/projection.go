package mcp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/vanclief/ez"
)

// addFields reserves fields on a promoted tool only when the function
// cannot take it as an argument. call_function keeps it outside args.
func addFields(schema *jsonschema.Schema) bool {
	if schema.AdditionalProperties == nil || schema.AdditionalProperties.Not == nil {
		return false
	}
	for key := range schema.Properties {
		if strings.EqualFold(key, "fields") {
			return false
		}
	}
	if schema.Properties == nil {
		schema.Properties = map[string]*jsonschema.Schema{}
	}
	schema.Properties["fields"] = &jsonschema.Schema{
		Type: "array", Items: &jsonschema.Schema{Type: "string"},
		MinItems: jsonschema.Ptr(1), MaxItems: jsonschema.Ptr(maxListItems),
		Description: "Response paths to keep, e.g. profiles.id and next_cursor. Arrays keep their rows.",
	}
	if schema.PropertyOrder != nil {
		schema.PropertyOrder = append(schema.PropertyOrder, "fields")
	}
	return true
}

// Promoted tools decode their flat arguments directly, without addTool's
// schema validation. Bound the list before copying any of it.
func takeFields(args map[string]any) ([]string, error) {
	value, found := args["fields"]
	if !found {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok || len(list) == 0 || len(list) > maxListItems {
		return nil, ez.New(ez.EINVALID, fmt.Sprintf("mcp: fields must be an array of 1 to %d paths", maxListItems), nil)
	}
	fields := make([]string, len(list))
	for i, item := range list {
		fields[i], ok = item.(string)
		if !ok {
			return nil, ez.New(ez.EINVALID, "mcp: fields must contain only strings", nil)
		}
	}
	delete(args, "fields")
	return fields, nil
}

// A nil selection keeps the whole value. Selecting a parent wins over
// any of its children, whichever path was listed first.
type fieldSelection map[string]fieldSelection

func selectFields(fields []string) (fieldSelection, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	root := fieldSelection{}
	for i, path := range fields {
		if utf8.RuneCountInString(path) > maxNameLength {
			return nil, ez.New(ez.EINVALID, fmt.Sprintf("mcp: fields[%d] exceeds %d characters", i, maxNameLength), nil)
		}
		node := root
		parts := strings.Split(path, ".")
		for j, part := range parts {
			if part == "" || strings.TrimSpace(part) != part {
				return nil, ez.New(ez.EINVALID, fmt.Sprintf("mcp: fields[%d] needs non-empty dot-separated names without surrounding spaces", i), nil)
			}
			if node == nil {
				continue
			}
			if j == len(parts)-1 {
				node[part] = nil
			} else if _, ok := node[part]; !ok {
				node[part] = fieldSelection{}
			}
			node = node[part]
		}
	}
	return root, nil
}

// project walks through arrays without consuming a path component. A
// scalar cannot supply a child field, so keep its place with null.
func (fields fieldSelection) project(value any) any {
	if fields == nil {
		return value
	}
	switch v := value.(type) {
	case []any:
		for i, item := range v {
			v[i] = fields.project(item)
		}
	case map[string]any:
		for key, item := range v {
			child, ok := fields[key]
			if !ok {
				delete(v, key)
				continue
			}
			v[key] = child.project(item)
		}
	default:
		return nil
	}
	return value
}

func (fields fieldSelection) apply(raw json.RawMessage) (string, error) {
	if fields == nil {
		return string(raw), nil
	}
	var result any
	err := unmarshalExact(raw, &result)
	if err != nil {
		return "", ez.New(ez.EINTERNAL, "mcp: cannot select fields from a non-JSON response. Do not repeat a write.", err)
	}
	data, err := json.Marshal(fields.project(result))
	if err != nil {
		return "", ez.New(ez.EINTERNAL, "mcp: cannot encode the selected fields. Do not repeat a write.", err)
	}
	return string(data), nil
}

// rowHint reads just the first row of an array or a list in an envelope.
// Bound the lookahead even if the first row itself is very large.
func rowHint(text string) string {
	prefix := ""
	text = text[:min(len(text), 256<<10)]
	dec := json.NewDecoder(strings.NewReader(text))
	token, err := dec.Token()
	if err != nil {
		return ""
	}
	if token == json.Delim('{') {
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return ""
			}
			rest := strings.TrimLeft(text[dec.InputOffset():], ": \t\r\n")
			if strings.HasPrefix(rest, "[") && strings.HasPrefix(strings.TrimLeft(rest[1:], " \t\r\n"), "{") {
				name, ok := key.(string)
				if !ok || !propertyNamePattern.MatchString(name) || strings.Contains(name, ".") {
					return ""
				}
				prefix = name + "."
				token, err = dec.Token()
				if err != nil {
					return ""
				}
				break
			}
			var skip json.RawMessage
			err = dec.Decode(&skip)
			if err != nil {
				return ""
			}
		}
	}
	if token != json.Delim('[') {
		return ""
	}
	var row map[string]json.RawMessage
	err = dec.Decode(&row)
	if err != nil {
		return ""
	}
	keys := make([]string, 0, len(row))
	for key := range row {
		if len(prefix)+len(key) <= 64 && propertyNamePattern.MatchString(key) && !strings.Contains(key, ".") {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	slices.SortFunc(keys, func(a, b string) int {
		if len(row[a]) != len(row[b]) {
			return len(row[b]) - len(row[a])
		}
		return strings.Compare(a, b)
	})
	keys = keys[:min(3, len(keys))]
	for i, key := range keys {
		keys[i] = prefix + key
	}
	return "Largest first-row fields: " + strings.Join(keys, ", ") + ". Select fields on reads with call_function. "
}
