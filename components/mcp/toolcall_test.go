package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vanclief/ez"
)

// callerKey keys the value a handler around Server.Handler leaves in the
// context of the HTTP request.
type callerKey struct{}

// recordedCall is one call OnToolCall received, with the value of callerKey
// its context held.
type recordedCall struct {
	ToolCall
	caller any
}

// recordCalls makes cfg record every tool call in the slice it returns.
func recordCalls(cfg *Config) *[]recordedCall {
	calls := &[]recordedCall{}
	cfg.OnToolCall = func(ctx context.Context, call ToolCall) {
		*calls = append(*calls, recordedCall{ToolCall: call, caller: ctx.Value(callerKey{})})
	}
	return calls
}

// TestOnToolCallTransport: OnToolCall receives every call of the transport
// once it has finished, with the arguments as the client sent them, the text
// and flag the client got, and a context that descends from the HTTP
// request's.
func TestOnToolCallTransport(t *testing.T) {
	cfg := promotedConfig(t)
	calls := recordCalls(&cfg)
	s := newShopServer(t, cfg)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, "device 7")))
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   ts.URL,
		HTTPClient: &http.Client{Transport: bearerTransport{token: "key:secret"}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		session.Close()
	})

	searched, failed := callTool(t, session, "search_functions", map[string]any{"query": "order"})
	require.False(t, failed, searched)
	got, failed := callTool(t, session, "call_function", map[string]any{"name": " orders.get_order ", "args": map[string]any{"order_id": 7}})
	require.False(t, failed, got)
	unknown, failed := callTool(t, session, "call_function", map[string]any{"name": "orders.nope", "args": map[string]any{"password": "hunter2"}})
	require.True(t, failed)
	invalid, failed := callTool(t, session, "describe_function", map[string]any{})
	require.True(t, failed)
	added, failed := callTool(t, session, "orders-add_line", map[string]any{"order_id": 7, "sku": "A1", "quantity": 1})
	require.False(t, failed, added)

	require.Len(t, *calls, 5)
	for _, call := range *calls {
		assert.Equal(t, "device 7", call.caller, call.Tool)
		assert.Positive(t, call.Duration, call.Tool)
	}

	search := (*calls)[0]
	assert.Equal(t, "search_functions", search.Tool)
	assert.Empty(t, search.Function)
	assert.JSONEq(t, `{"query": "order"}`, string(search.Arguments))
	assert.Equal(t, searched, search.Text)
	assert.False(t, search.Failed)

	call := (*calls)[1]
	assert.Equal(t, "call_function", call.Tool)
	assert.Equal(t, "orders.get_order", call.Function)
	assert.JSONEq(t, `{"name": " orders.get_order ", "args": {"order_id": 7}}`, string(call.Arguments))
	assert.Equal(t, got, call.Text)
	assert.False(t, call.Failed)

	// A function the catalog does not have is still named, and the
	// arguments are the client's own, whatever they hold.
	missing := (*calls)[2]
	assert.Equal(t, "orders.nope", missing.Function)
	assert.JSONEq(t, `{"name": "orders.nope", "args": {"password": "hunter2"}}`, string(missing.Arguments))
	assert.Equal(t, unknown, missing.Text)
	assert.True(t, missing.Failed)

	// Arguments the input schema refuses never reach the tool and are
	// reported all the same.
	refused := (*calls)[3]
	assert.Equal(t, "describe_function", refused.Tool)
	assert.JSONEq(t, `{}`, string(refused.Arguments))
	assert.Equal(t, invalid, refused.Text)
	assert.True(t, refused.Failed)

	promoted := (*calls)[4]
	assert.Equal(t, "orders-add_line", promoted.Tool)
	assert.Equal(t, "orders.add_line", promoted.Function)
	assert.JSONEq(t, `{"order_id": 7, "sku": "A1", "quantity": 1}`, string(promoted.Arguments))
	assert.Equal(t, added, promoted.Text)
	assert.False(t, promoted.Failed)
}

// TestOnToolCallInProcess: OnToolCall receives the calls of Server.CallTool
// as it receives the transport's, with the context CallTool was given, and
// nothing for a name that is not a tool.
func TestOnToolCallInProcess(t *testing.T) {
	cfg := promotedConfig(t)
	calls := recordCalls(&cfg)
	s := newShopServer(t, cfg)
	ctx := context.WithValue(context.Background(), callerKey{}, "worker")

	me, failed, err := s.CallTool(ctx, shopHeader(), "whoami", nil)
	require.NoError(t, err)
	require.False(t, failed, me)
	invalid, failed, err := s.CallTool(ctx, shopHeader(), "explain_term", map[string]any{"terms": "Order"})
	require.NoError(t, err)
	require.True(t, failed)
	added, failed, err := s.CallTool(ctx, shopHeader(), "orders-add_line", map[string]any{"order_id": 7, "sku": "A1", "quantity": 1})
	require.NoError(t, err)
	require.False(t, failed, added)
	_, _, err = s.CallTool(ctx, shopHeader(), "nope", nil)
	require.Equal(t, ez.ENOTFOUND, ez.ErrorCode(err))

	require.Len(t, *calls, 3)
	for _, call := range *calls {
		assert.Equal(t, "worker", call.caller, call.Tool)
	}

	whoami := (*calls)[0]
	assert.Equal(t, "whoami", whoami.Tool)
	assert.Nil(t, whoami.Arguments)
	assert.Equal(t, me, whoami.Text)
	assert.False(t, whoami.Failed)

	refused := (*calls)[1]
	assert.Equal(t, "explain_term", refused.Tool)
	assert.JSONEq(t, `{"terms": "Order"}`, string(refused.Arguments))
	assert.Equal(t, invalid, refused.Text)
	assert.True(t, refused.Failed)

	promoted := (*calls)[2]
	assert.Equal(t, "orders.add_line", promoted.Function)
	assert.Equal(t, added, promoted.Text)
}

// TestOnToolCallFunctionUnnamed: a call_function the input schema refuses
// because it has no name argument, or one that is not a string, names no
// function, and neither does a key that is name in another case.
func TestOnToolCallFunctionUnnamed(t *testing.T) {
	cfg := shopConfig(t)
	calls := recordCalls(&cfg)
	s := newShopServer(t, cfg)

	unnamed := []map[string]any{
		{},
		{"args": map[string]any{"order_id": 7}},
		{"name": 7},
		{"Name": "orders.get_order"},
		{"NAME": "orders.get_order", "args": map[string]any{"order_id": 7}},
	}
	for _, args := range unnamed {
		_, failed, err := s.CallTool(context.Background(), shopHeader(), "call_function", args)
		require.NoError(t, err)
		require.True(t, failed, "%v", args)
	}

	require.Len(t, *calls, len(unnamed))
	for _, call := range *calls {
		assert.Empty(t, call.Function, string(call.Arguments))
		assert.True(t, call.Failed, string(call.Arguments))
	}
}

// TestOnToolCallPanic: a panic in OnToolCall goes to OnError and the client
// still gets the result of its call.
func TestOnToolCallPanic(t *testing.T) {
	cfg := shopConfig(t)
	cfg.OnToolCall = func(ctx context.Context, call ToolCall) {
		panic("kaboom")
	}
	var reported []error
	cfg.OnError = func(ctx context.Context, err error) {
		reported = append(reported, err)
	}
	s := newShopServer(t, cfg)

	text, failed := callTool(t, connect(t, s, "key:secret"), "search_functions", map[string]any{"query": "order"})
	assert.False(t, failed)
	assert.Equal(t, s.Catalog().renderSearch("", "order"), text)

	text, failed, err := s.CallTool(context.Background(), shopHeader(), "search_functions", map[string]any{"query": "order"})
	require.NoError(t, err)
	assert.False(t, failed)
	assert.Equal(t, s.Catalog().renderSearch("", "order"), text)

	require.Len(t, reported, 2)
	assert.Equal(t, ez.EINTERNAL, ez.ErrorCode(reported[0]))
	assert.Contains(t, ez.ErrorMessage(reported[0]), "Config.OnToolCall panicked on search_functions: kaboom\n")
}
