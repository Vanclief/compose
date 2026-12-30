package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerFieldSelection(t *testing.T) {
	s := newShopServer(t, promotedConfig(t))
	session := connect(t, s, "key:secret")
	text, failed := callTool(t, session, "call_function", map[string]any{
		"name": "items.list_items", "args": map[string]any{"limit": 500}, "fields": []string{"id"},
	})
	require.False(t, failed, text)
	var rows []map[string]int
	require.NoError(t, json.Unmarshal([]byte(text), &rows))
	require.Len(t, rows, 500)
	assert.Equal(t, map[string]int{"id": 500}, rows[499])

	text, failed = callTool(t, session, "orders-summary", map[string]any{"order_id": 7, "fields": []string{"items"}})
	require.False(t, failed, text)
	assert.JSONEq(t, `{"items":2}`, text)

	// The promoted tool consumes fields itself. It never reaches the REST body.
	text, failed, err := s.CallTool(context.Background(), shopHeader(), "orders-add_line", map[string]any{
		"order_id": 7, "sku": "a", "quantity": 2, "fields": []string{"body"},
	})
	require.NoError(t, err)
	require.False(t, failed, text)
	assert.JSONEq(t, `{"body":{"sku":"a","quantity":2}}`, text)
}

func TestServerFieldsArgument(t *testing.T) {
	type input struct {
		Fields string `json:"fields"`
	}
	cfg := shopConfig(t)
	cfg.Composites = append(cfg.Composites,
		NewComposite("orders", "echo", func(_ context.Context, _ Caller, in input) (input, error) { return in, nil }),
		NewComposite("orders", "extra", func(_ context.Context, _ Caller, in map[string]any) (map[string]any, error) { return in, nil }),
	)
	cfg.Tools = []string{"orders.echo", "orders.extra"}
	s := newShopServer(t, cfg)
	session := connect(t, s, "key:secret")
	for _, name := range cfg.Tools {
		args := map[string]any{"fields": "customer"}
		text, failed := callTool(t, session, strings.Replace(name, ".", "-", 1), args)
		require.False(t, failed, text)
		assert.JSONEq(t, `{"fields":"customer"}`, text)
		text, failed = callTool(t, session, "call_function", map[string]any{"name": name, "args": args, "fields": []string{"fields"}})
		require.False(t, failed, text)
		assert.JSONEq(t, `{"fields":"customer"}`, text)
	}
}

func TestInvalidFieldsBeforeDispatch(t *testing.T) {
	called := false
	cfg := shopConfig(t)
	cfg.Composites = append(cfg.Composites, NewComposite("orders", "write", func(_ context.Context, _ Caller, _ orderSummaryInput) (bool, error) {
		called = true
		return true, nil
	}))
	cfg.Tools = []string{"orders.write"}
	s := newShopServer(t, cfg)
	for _, fields := range []any{"id", []string{}, []any{1}, []string{""}, []string{"x..id"}, []string{"x", "x..id"}, []string{"x. "}, []string{strings.Repeat("x", maxNameLength+1)}, strings.Fields(strings.Repeat("id ", maxListItems+1))} {
		args := map[string]any{"order_id": 7}
		text, failed, err := s.CallTool(context.Background(), shopHeader(), "call_function", map[string]any{"name": "orders.write", "args": args, "fields": fields})
		require.NoError(t, err)
		assert.True(t, failed, text)
		args["fields"] = fields
		text, failed, err = s.CallTool(context.Background(), shopHeader(), "orders-write", args)
		require.NoError(t, err)
		assert.True(t, failed, text)
		assert.False(t, called)
	}
}

func TestLargestFieldsOnCut(t *testing.T) {
	cfg := promotedConfig(t)
	cfg.MaxOutputBytes = 64
	s := newShopServer(t, cfg)
	result := `{"total":2,"orders":[{"id":1,"a":2,"name":"xx","photo":"xxxxxxxxxx","bad\nkey":"secret"},{"second":"unrelated"}]}`
	for _, name := range []string{"call_function", "orders-summary"} {
		text, failed := s.runTool(context.Background(), name, func() (string, bool) { return result, false })
		require.False(t, failed)
		assert.Contains(t, text[64:], "orders.photo, orders.name, orders.a")
		assert.NotContains(t, text[64:], "secret")
		assert.NotContains(t, text[64:], "second")
		assert.Contains(t, text[64:], "fields")
		assert.Contains(t, text[64:], "Do not repeat a write.")
	}
}

func TestProjectFields(t *testing.T) {
	raw := json.RawMessage(`{"profiles":[{"id":9007199254740993,"tags":[{"id":3,"url":"long"}]},null,{"id":7,"tags":[]},{}],"next_cursor":"a","has_next_page":true}`)
	fields, err := selectFields([]string{"profiles.id", "profiles.tags.id", "next_cursor"})
	require.NoError(t, err)
	text, err := fields.apply(raw)
	require.NoError(t, err)
	assert.Equal(t, `{"next_cursor":"a","profiles":[{"id":9007199254740993,"tags":[{"id":3}]},null,{"id":7,"tags":[]},{}]}`, text)

	for _, paths := range [][]string{{"profiles.id", "profiles"}, {"profiles", "profiles.id"}} {
		fields, err := selectFields(paths)
		require.NoError(t, err)
		text, err := fields.apply(raw)
		require.NoError(t, err)
		assert.Contains(t, text, `"url":"long"`)
		assert.NotContains(t, text, "next_cursor")
	}

	// An omitted selection returns even the original spacing and number spelling.
	text, err = fieldSelection(nil).apply(json.RawMessage(`[ 1.0, 3e4 ]`))
	require.NoError(t, err)
	assert.Equal(t, `[ 1.0, 3e4 ]`, text)
	assert.Empty(t, rowHint(`{"data":[],"has_next_page":false}`))
	assert.Empty(t, rowHint(`[{"big":"`+strings.Repeat("x", 300000)+`"}]`))
}
