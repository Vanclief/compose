package openapi

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/vanclief/ez"

	"github.com/vanclief/compose/components/rest/api/internal/huma"
)

// Param is a path, query or header parameter of a request type.
type Param struct {
	Name       string       // wire name, header names lowercased
	In         string       // "path" | "query" | "header"
	Required   bool         // always true for path params, which refuse required:"false"
	Schema     *huma.Schema // inline schema (may be a $ref for enum types); Description lives in Doc
	Index      []int        // reflect field index path into the request struct
	Doc        string       // doc tag, or the field's comment (WithDescriptions)
	Deprecated bool
	Unsplit    bool // split:"false": each value of a query array is one item, never split at commas
}

var paramLocations = []string{"path", "query", "header"}

// buildParams walks the visible fields of t (including embedded structs) and
// returns one Param per path/query/header tagged field.
func buildParams(reg *registry, t reflect.Type) ([]Param, error) {
	var params []Param
	var problems []string
	seen := map[string]bool{}

	for _, f := range reflect.VisibleFields(t) {
		if !f.IsExported() || f.Anonymous {
			continue
		}

		var in, name string
		for _, loc := range paramLocations {
			value, ok := f.Tag.Lookup(loc)
			if !ok {
				continue
			}
			if in != "" {
				problems = append(problems, fmt.Sprintf("%s.%s: has both %s and %s tags", t, f.Name, in, loc))
			}
			in = loc
			name = value
		}
		if in == "" {
			continue
		}

		where := fmt.Sprintf("%s.%s", t, f.Name)
		if name == "" {
			problems = append(problems, fmt.Sprintf("%s: empty %s tag", where, in))
			continue
		}
		if jsonName(f) != "-" {
			problems = append(problems, fmt.Sprintf("%s: %s parameter fields must carry json:\"-\"", where, in))
		}
		if IsOptional(f.Type) {
			problems = append(problems, fmt.Sprintf("%s: %s parameter %q is %s, but types.Optional is a body field; use a pointer for an optional parameter", where, in, name, f.Type))
			continue
		}
		if !scalarParamType(f.Type) {
			problems = append(problems, fmt.Sprintf("%s: struct %s parameters are not supported", where, in))
			continue
		}
		required, err := huma.ParseBoolTag(f, "required", in == "path")
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %s", where, ez.ErrorMessage(err)))
			continue
		}
		if !required && in == "path" {
			problems = append(problems, fmt.Sprintf("%s: a path parameter is always required; drop required:\"false\"", where))
		}

		if in == "header" {
			name = strings.ToLower(name)
		}
		key := in + ":" + name
		if seen[key] {
			problems = append(problems, fmt.Sprintf("%s: duplicate %s parameter %q", where, in, name))
			continue
		}
		seen[key] = true

		parent := declaringType(t, f.Index)
		schema := huma.SchemaFromField(reg, parent, f, "")
		deprecated := schema.Deprecated
		schema.Nullable = false
		schema.Description = ""
		schema.Deprecated = false

		// The tag has a use only on a query array, which a client can send
		// as repeated keys: a header is a comma-separated list by its RFC,
		// and a path parameter comes as one value, so its commas are all
		// that separate its items.
		split, err := huma.ParseBoolTag(f, "split", true)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %s", where, ez.ErrorMessage(err)))
			continue
		}
		_, tagged := f.Tag.Lookup("split")
		if tagged && (in != "query" || schema.Type != huma.TypeArray) {
			problems = append(problems, fmt.Sprintf("%s: the split tag applies only to an array query parameter, where split:\"false\" keeps a value with a comma as one item; drop the tag", where))
			continue
		}

		params = append(params, Param{
			Name:       name,
			In:         in,
			Required:   required,
			Schema:     schema,
			Index:      f.Index,
			Doc:        huma.FieldDoc(reg, parent, f),
			Deprecated: deprecated,
			Unsplit:    !split,
		})
	}

	if len(problems) > 0 {
		return nil, ez.New(ez.EINVALID, "openapi: "+strings.Join(problems, "; "), nil)
	}

	return params, nil
}

// scalarParamType rejects structs (and slices of structs) that cannot be
// parsed from text.
func scalarParamType(t reflect.Type) bool {
	t = deref(t)
	if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		if isOpaque(t) {
			return true
		}
		t = deref(t.Elem())
	}
	return t.Kind() != reflect.Struct || isOpaque(t)
}

func copyParams(params []Param) []Param {
	out := make([]Param, len(params))
	for i, p := range params {
		p.Schema = copySchema(p.Schema)
		p.Index = append([]int(nil), p.Index...)
		out[i] = p
	}
	return out
}

// jsonName returns the JSON property name of f: "-" when the field is
// skipped, and also for the tag json:"-,", which names a key "-" (checkKeys
// refuses a request type that binds one).
func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" {
		return f.Name
	}
	return name
}
