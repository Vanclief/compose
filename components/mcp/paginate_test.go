package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pageCaller struct {
	pages map[string]string
	args  []map[string]any
}

func (c *pageCaller) Call(_ context.Context, _ string, args map[string]any) (json.RawMessage, error) {
	c.args = append(c.args, args)
	cursor, _ := args["cursor"].(string)
	return json.RawMessage(c.pages[cursor]), nil
}

func TestScriptPaginateAll(t *testing.T) {
	pages := map[string]string{
		"":  `{"units":[1,2],"has_next_page":true,"next_cursor":"a"}`,
		"a": `{"units":[],"has_next_page":true,"next_cursor":"b"}`,
		"b": `{"units":[3,4],"has_next_page":false}`,
	}
	for _, tc := range []struct {
		cap   string
		want  string
		calls int
	}{
		{"", `{"rows":[1,2,3,4],"count":4,"complete":true}`, 3},
		{", 2", `{"rows":[1,2],"count":2,"complete":false}`, 1},
		{", 3", `{"rows":[1,2,3],"count":3,"complete":false}`, 3},
		{", 4", `{"rows":[1,2,3,4],"count":4,"complete":true}`, 3},
	} {
		caller := &pageCaller{pages: pages}
		code := `const args = {filter:"open"}
const page = paginate_all(api.units.list_units, args, "units"` + tc.cap + `)
if ("cursor" in args) throw Error("mutated arguments")
return page`
		out, err := runScript(context.Background(), scriptTestCatalog(), caller, ScriptConfig{}, code)
		require.NoError(t, err)
		assert.JSONEq(t, tc.want, out)
		require.Len(t, caller.args, tc.calls)
		for _, args := range caller.args {
			assert.Equal(t, "open", args["filter"])
		}
	}
}

func TestScriptPaginateLimits(t *testing.T) {
	const call = `return paginate_all(api.units.list_units, {}, "units")`
	const more = `{"units":[],"has_next_page":true,"next_cursor":"a"}`
	for _, tc := range []struct {
		code, page, message string
		limit, calls        int
	}{
		{call, `{}`, "units", 0, 1},
		{call, `{"units":{},"has_next_page":false}`, "units", 0, 1},
		{call, `{"units":[]}`, "has_next_page", 0, 1},
		{call, `{"units":[],"has_next_page":true}`, "next_cursor", 0, 1},
		{call, more, "next_cursor", 0, 2},
		{call, more, "exceeded 1 function calls", 1, 1},
		{`return paginate_all(api.units.list_units, {cursor:"a"}, "units")`, more, "next_cursor", 0, 1},
		{`return paginate_all(api.units.list_units, {}, "units", 0)`, more, "maxRows", 0, 0},
		{`return paginate_all(api.packages.register_package, {}, "units")`, more, "read-only", 0, 0},
	} {
		caller := &pageCaller{pages: map[string]string{"": tc.page, "a": tc.page}}
		_, err := runScript(context.Background(), scriptTestCatalog(), caller, ScriptConfig{MaxCalls: tc.limit, AllowWrites: true}, tc.code)
		require.ErrorContains(t, err, tc.message)
		assert.Len(t, caller.args, tc.calls)
	}
}
