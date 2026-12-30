package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vanclief/ez"
)

// shopEcho is what the fixture app echoes back for the main routes.
type shopEcho struct {
	ID          int                 `json:"id"`
	Method      string              `json:"method"`
	Key         string              `json:"key"`
	Secret      string              `json:"secret"`
	Path        map[string]string   `json:"path"`
	Query       map[string][]string `json:"query"`
	Body        any                 `json:"body"`
	ContentType string              `json:"content_type"`
	Accept      string              `json:"accept"`
	RequestID   string              `json:"request_id"`
}

// shopError writes the compose error envelope.
func shopError(c *echo.Context, status int, code, message string) error {
	return c.JSON(status, map[string]any{"error": map[string]string{"code": code, "message": message, "request_id": "req-1"}})
}

// echoShopRequest answers with everything the request carried.
func echoShopRequest(c *echo.Context, status int) error {
	r := c.Request()
	out := shopEcho{
		Method:      r.Method,
		Key:         r.Header.Get("API-KEY"),
		Secret:      r.Header.Get("API-SECRET"),
		Path:        map[string]string{},
		Query:       r.URL.Query(),
		ContentType: r.Header.Get("Content-Type"),
		Accept:      r.Header.Get("Accept"),
		RequestID:   r.Header.Get("X-Request-Id"),
	}
	for _, param := range c.PathValues() {
		out.Path[param.Name] = param.Value
	}
	id, err := strconv.Atoi(c.Param("order_id"))
	if err != nil {
		return shopError(c, http.StatusBadRequest, ez.EINVALID, "order_id must be an integer")
	}
	out.ID = id

	data, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(data) > 0 {
		err = json.Unmarshal(data, &out.Body)
		if err != nil {
			return shopError(c, http.StatusBadRequest, ez.EINVALID, "body is not JSON")
		}
	}
	return c.JSON(status, out)
}

// shopApp serves the routes of testdata/server.json.
func shopApp() http.Handler {
	e := echo.New()
	e.GET("/me", func(c *echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"key": c.Request().Header.Get("API-KEY")})
	})
	e.GET("/orders/:order_id", func(c *echo.Context) error {
		if c.Param("order_id") == "999" {
			return shopError(c, http.StatusNotFound, ez.ENOTFOUND, "order 999 not found")
		}
		return echoShopRequest(c, http.StatusOK)
	})
	e.DELETE("/orders/:order_id", func(c *echo.Context) error {
		return c.String(http.StatusConflict, "order already shipped\n")
	})
	e.POST("/orders/:order_id/lines", func(c *echo.Context) error {
		var body map[string]any
		err := json.NewDecoder(c.Request().Body).Decode(&body)
		if err != nil {
			return shopError(c, http.StatusBadRequest, ez.EINVALID, "body is not JSON")
		}
		if body["sku"] == nil {
			return shopError(c, http.StatusBadRequest, ez.EINVALID, "sku is required")
		}
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		c.Request().Body = io.NopCloser(strings.NewReader(string(data)))
		return echoShopRequest(c, http.StatusCreated)
	})
	e.PUT("/orders/:order_id/tags", func(c *echo.Context) error {
		return echoShopRequest(c, http.StatusOK)
	})
	e.GET("/items", func(c *echo.Context) error {
		limit, err := strconv.Atoi(c.QueryParam("limit"))
		if err != nil {
			limit = 10
		}
		items := make([]map[string]any, 0, limit)
		for i := range limit {
			items = append(items, map[string]any{"id": i + 1, "name": "item " + strings.Repeat("x", 80)})
		}
		return c.JSON(http.StatusOK, items)
	})
	return e
}

type orderSummaryInput struct {
	OrderID int `json:"order_id" jsonschema:"Order to summarize"`
}

type OrderSummary struct {
	OrderID int    `json:"order_id"`
	Key     string `json:"key"`
	Items   int    `json:"items"`
}

// orderSummary is a composite that calls two functions through the Caller.
func orderSummary() Composite {
	c := NewComposite("orders", "summary", func(ctx context.Context, call Caller, in orderSummaryInput) (OrderSummary, error) {
		raw, err := call.Call(ctx, "orders.get_order", map[string]any{"order_id": in.OrderID})
		if err != nil {
			return OrderSummary{}, ez.Wrap(err)
		}
		var order shopEcho
		err = json.Unmarshal(raw, &order)
		if err != nil {
			return OrderSummary{}, ez.Wrap(err)
		}
		raw, err = call.Call(ctx, "items.list_items", map[string]any{"limit": 2})
		if err != nil {
			return OrderSummary{}, ez.Wrap(err)
		}
		var items []json.RawMessage
		err = json.Unmarshal(raw, &items)
		if err != nil {
			return OrderSummary{}, ez.Wrap(err)
		}
		return OrderSummary{OrderID: order.ID, Key: order.Key, Items: len(items)}, nil
	})
	c.Summary = "Summarize an order"
	c.Description = "Reads the order and counts two catalog items."
	c.ReadOnly = true
	return c
}

func shopConfig(t *testing.T) Config {
	t.Helper()
	spec, err := os.ReadFile("testdata/server.json")
	require.NoError(t, err)
	return Config{
		Spec:         spec,
		Handler:      shopApp(),
		Instructions: "Shop is a test store.",
		Auth:         BearerToHeaders("API-KEY", "API-SECRET"),
		WhoAmI:       "accounts.me",
		Composites:   []Composite{orderSummary()},
		Concepts: map[string]Concept{
			"Order": {Text: "A purchase placed by a customer.", Aliases: []string{"pedido"}},
		},
	}
}

func newShopServer(t *testing.T, cfg Config) *Server {
	t.Helper()
	s, err := New(cfg)
	require.NoError(t, err)
	return s
}

// bearerTransport adds the bearer token to every request.
type bearerTransport struct {
	token string
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// connect serves s over HTTP and returns a client session that sends token.
func connect(t *testing.T, s *Server, token string) *mcp.ClientSession {
	t.Helper()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)

	hc := &http.Client{Transport: bearerTransport{token: token}}
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: ts.URL, HTTPClient: hc}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		session.Close()
	})
	return session
}

// callTool calls a tool and returns its text and error flag.
func callTool(t *testing.T, session *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok, "content is %T", res.Content[0])
	return text.Text, res.IsError
}

func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	res, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestServerNewErrors(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Spec = nil
	_, err := New(cfg)
	assert.Equal(t, ez.EINVALID, ez.ErrorCode(err))

	cfg = shopConfig(t)
	cfg.Handler = nil
	_, err = New(cfg)
	assert.Equal(t, ez.EINVALID, ez.ErrorCode(err))

	cfg = shopConfig(t)
	cfg.WhoAmI = "accounts.nobody"
	_, err = New(cfg)
	assert.Equal(t, ez.EINVALID, ez.ErrorCode(err))
	assert.Contains(t, ez.ErrorMessage(err), "accounts.nobody")

	// whoami calls the function with no arguments, so one that requires an
	// argument would fail on every call.
	cfg = shopConfig(t)
	cfg.WhoAmI = "orders.get_order"
	_, err = New(cfg)
	assert.Equal(t, ez.EINVALID, ez.ErrorCode(err))
	assert.Contains(t, ez.ErrorMessage(err), "order_id is required")
}

func TestServerTools(t *testing.T) {
	// The SDK lists tools sorted by name.
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "key:secret")
	assert.Equal(t, []string{"call_function", "describe_function", "explain_term", "search_functions", "whoami"}, toolNames(t, session))

	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	scripted := connect(t, newShopServer(t, cfg), "key:secret")
	assert.Equal(t, []string{"call_function", "describe_function", "explain_term", "run_script", "search_functions", "whoami"}, toolNames(t, scripted))
}

func TestServerInstructions(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "key:secret")

	instructions := session.InitializeResult().Instructions
	assert.Equal(t, s.Instructions(), instructions)
	assert.True(t, strings.HasPrefix(instructions, "Shop is a test store.\n\nModules (pass one to search_functions):\n"))
	assert.Contains(t, instructions, "- accounts: Who is calling.\n- items: 1 function\n- orders: Customer orders and their lines.\n")
	assert.NotContains(t, instructions, "run_script")

	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	assert.Contains(t, newShopServer(t, cfg).Instructions(), "run_script chains several read-only calls")
}

func TestServerWhoAmI(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	text, failed := callTool(t, connect(t, s, "key:secret"), "whoami", nil)
	assert.False(t, failed)
	assert.JSONEq(t, `{"key":"key"}`, text)

	cfg := shopConfig(t)
	cfg.WhoAmI = ""
	plain := newShopServer(t, cfg)
	text, failed = callTool(t, connect(t, plain, "key:secret"), "whoami", map[string]any{})
	assert.False(t, failed)
	assert.Equal(t, "server Shop 2.3.0\nbearer token: present", text)

	text, failed = callTool(t, connect(t, plain, ""), "whoami", nil)
	assert.False(t, failed)
	assert.Equal(t, "server Shop 2.3.0\nbearer token: none", text)
}

func TestServerMalformedBearer(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "nocolon")

	text, failed := callTool(t, session, "whoami", nil)
	assert.True(t, failed)
	assert.Equal(t, "error invalid: bearer token must be key:secret", text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "accounts.me"})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: bearer token must be key:secret", text)
}

func TestServerCatalogTools(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "key:secret")
	c := s.Catalog()

	text, failed := callTool(t, session, "search_functions", nil)
	assert.False(t, failed)
	assert.Equal(t, c.renderSearch("", ""), text)

	text, _ = callTool(t, session, "search_functions", map[string]any{"module": "orders", "query": "line"})
	assert.Equal(t, c.renderSearch("orders", "line"), text)
	assert.Contains(t, text, "orders.add_line")

	text, _ = callTool(t, session, "describe_function", map[string]any{"names": []string{"orders.add_line", "orders.summary"}})
	assert.Equal(t, c.renderDescribe([]string{"orders.add_line", "orders.summary"}), text)

	text, _ = callTool(t, session, "explain_term", map[string]any{"terms": []string{"pedido"}})
	assert.Equal(t, c.renderExplain([]string{"Order"}), text)
	assert.True(t, strings.HasPrefix(text, "Order  (aliases: pedido)\n  A purchase placed by a customer."))

	// The schema requires at least one name.
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "describe_function", Arguments: map[string]any{"names": []string{}}})
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

// repeatName is a list of n copies of name.
func repeatName(name string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = name
	}
	return names
}

func TestServerCatalogToolLimits(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	c := s.Catalog()
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		text, failed, err := s.CallTool(context.Background(), shopHeader(), name, args)
		require.NoError(t, err)
		return text, failed
	}

	// A repeated name, trimmed, is answered once.
	text, failed := call("describe_function", map[string]any{"names": repeatName(" orders.add_line ", maxListItems)})
	assert.False(t, failed)
	assert.Equal(t, c.renderDescribe([]string{"orders.add_line"}), text)
	text, failed = call("explain_term", map[string]any{"terms": repeatName("Order", maxListItems)})
	assert.False(t, failed)
	assert.Equal(t, c.renderExplain([]string{"Order"}), text)

	// A longer list is refused by the input schema before any name is looked
	// up, repeated or distinct.
	text, failed = call("describe_function", map[string]any{"names": repeatName("orders.add_line", 100000)})
	assert.True(t, failed)
	assert.Contains(t, text, "maxItems: array length 100000 is greater than 50")
	assert.Less(t, len(text), 500)
	unknown := make([]string, 100000)
	for i := range unknown {
		unknown[i] = "nope.f" + strconv.Itoa(i)
	}
	text, failed = call("describe_function", map[string]any{"names": unknown})
	assert.True(t, failed)
	assert.Contains(t, text, "maxItems: array length 100000 is greater than 50")
	assert.Less(t, len(text), 500)
	text, failed = call("explain_term", map[string]any{"terms": unknown})
	assert.True(t, failed)
	assert.Contains(t, text, "maxItems: array length 100000 is greater than 50")
	assert.Less(t, len(text), 500)

	// At the limit every distinct unknown name gets its answer.
	text, failed = call("describe_function", map[string]any{"names": unknown[:maxListItems]})
	assert.False(t, failed)
	assert.Contains(t, text, `unknown function "nope.f49"`)

	// A name longer than maxNameLength is refused without being quoted back.
	huge := strings.Repeat("a", 4<<20)
	text, failed = call("describe_function", map[string]any{"names": []string{"orders.add_line", huge}})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: names[1] has 4194304 characters, more than 256", text)
	text, failed = call("explain_term", map[string]any{"terms": []string{huge}})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: terms[0] has 4194304 characters, more than 256", text)
	text, failed = call("describe_function", map[string]any{"names": []string{" " + strings.Repeat("é", maxNameLength) + " "}})
	assert.False(t, failed)
	assert.True(t, strings.HasPrefix(text, "unknown function"), text)

	// A query over maxQueryLength characters or maxQueryWords words is
	// refused before it is matched against any function.
	text, failed = call("search_functions", map[string]any{"query": strings.Repeat("e ", 2<<20)})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: query has 4194303 characters, more than 256; search for a few words", text)
	text, failed = call("search_functions", map[string]any{"module": strings.Repeat("m", 4<<20), "query": "e"})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: module has 4194304 characters, more than 256", text)
	text, failed = call("search_functions", map[string]any{"query": strings.Repeat("e_", maxQueryWords) + "e"})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: query has 33 words, more than 32; search for a few words", text)
	query := strings.Repeat("e ", maxQueryWords)
	text, failed = call("search_functions", map[string]any{"query": query})
	assert.False(t, failed)
	assert.Equal(t, c.renderSearch("", query), text)

	// The transport refuses the same calls.
	session := connect(t, s, "key:secret")
	text, failed = callTool(t, session, "describe_function", map[string]any{"names": repeatName("orders.add_line", maxListItems+1)})
	assert.True(t, failed)
	assert.Contains(t, text, "maxItems: array length 51 is greater than 50")
	text, failed = callTool(t, session, "search_functions", map[string]any{"query": strings.Repeat("e ", maxQueryWords+1)})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: query has 33 words, more than 32; search for a few words", text)
}

// callEcho calls a function that the fixture echoes and decodes the echo.
func callEcho(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) shopEcho {
	t.Helper()
	text, failed := callTool(t, session, "call_function", map[string]any{"name": name, "args": args})
	require.False(t, failed, text)
	var out shopEcho
	require.NoError(t, json.Unmarshal([]byte(text), &out), text)
	return out
}

func TestServerCallFunction(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "key:secret")

	got := callEcho(t, session, "orders.get_order", map[string]any{"order_id": 7, "expand": []string{"lines", "customer"}, "verbose": true})
	assert.Equal(t, "GET", got.Method)
	assert.Equal(t, "key", got.Key)
	assert.Equal(t, "secret", got.Secret)
	assert.Equal(t, map[string]string{"order_id": "7"}, got.Path)
	assert.Equal(t, map[string][]string{"expand": {"lines", "customer"}, "verbose": {"true"}}, got.Query)
	assert.Nil(t, got.Body)
	assert.Equal(t, "", got.ContentType)
	assert.Equal(t, "application/json", got.Accept)

	got = callEcho(t, session, "orders.add_line", map[string]any{"order_id": 7, "sku": "A1", "quantity": 2})
	assert.Equal(t, "POST", got.Method)
	assert.Equal(t, map[string]string{"order_id": "7"}, got.Path)
	assert.Empty(t, got.Query)
	assert.Equal(t, map[string]any{"sku": "A1", "quantity": float64(2)}, got.Body)
	assert.Equal(t, "application/json", got.ContentType)
	assert.Equal(t, "secret", got.Secret)

	got = callEcho(t, session, "orders.set_tags", map[string]any{"order_id": 7, "body": []string{"gift", "rush"}, "X-Request-Id": "r-42"})
	assert.Equal(t, "PUT", got.Method)
	assert.Equal(t, []any{"gift", "rush"}, got.Body)
	assert.Equal(t, "r-42", got.RequestID)

	// An optional body called without body arguments sends no body.
	got = callEcho(t, session, "orders.set_tags", map[string]any{"order_id": 8})
	assert.Nil(t, got.Body)
	assert.Equal(t, "", got.ContentType)
}

func TestServerCallFunctionErrors(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "key:secret")
	describeAddLine := s.Catalog().renderDescribe([]string{"orders.add_line"})
	describeGetOrder := s.Catalog().renderDescribe([]string{"orders.get_order"})

	text, failed := callTool(t, session, "call_function", map[string]any{"name": "orders.add_line", "args": map[string]any{"order_id": 7, "quantity": 1}})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: sku is required\n\n"+describeAddLine, text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.get_order", "args": map[string]any{"order_id": 999}})
	assert.True(t, failed)
	assert.Equal(t, "error not_found: order 999 not found", text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.nope"})
	assert.True(t, failed)
	assert.Equal(t, "error not_found: unknown function orders.nope; use search_functions", text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.get_order", "args": map[string]any{"order_id": 7, "color": "red", "id": 1}})
	assert.True(t, failed)
	assert.Equal(t, "error invalid: unknown arguments color, id for orders.get_order; valid: order_id, expand, verbose\n\n"+describeGetOrder, text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "accounts.me", "args": map[string]any{"verbose": true}})
	assert.True(t, failed)
	assert.True(t, strings.HasPrefix(text, "error invalid: accounts.me takes no arguments, got verbose\n\n"), text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.get_order", "args": map[string]any{}})
	assert.True(t, failed)
	assert.True(t, strings.HasPrefix(text, "error invalid: orders.get_order requires the path argument order_id\n\n"), text)

	// A response that is not the error envelope is classified by status.
	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.cancel_order", "args": map[string]any{"order_id": 7}})
	assert.True(t, failed)
	assert.Equal(t, "error conflict: order already shipped", text)
}

func TestServerTruncatesOutput(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "key:secret")

	text, failed := callTool(t, session, "call_function", map[string]any{"name": "items.list_items", "args": map[string]any{"limit": 500}})
	assert.False(t, failed)
	require.Contains(t, text, "\n\n[incomplete: output cut at 24000 bytes of ")
	assert.True(t, strings.HasSuffix(text, ". Narrow the request: a module, a query or fewer names or terms for a catalog tool, filters or a smaller page size for a read-only function. Do not repeat a write.]"), text[24000:])
	assert.NotContains(t, text[24000:], "run_script")
	assert.Contains(t, text[24000:], "Largest first-row fields: name, id.")
	assert.Less(t, len(text), 24300)

	// A failed result is cut without the hint: its error line comes first
	// and there is no response to get the rest of.
	text, failed = s.runTool(context.Background(), "test", func() (string, bool) {
		return strings.Repeat("x", 30000), true
	})
	assert.True(t, failed)
	assert.True(t, strings.HasSuffix(text, "\n\n[incomplete: output cut at 24000 bytes of 30000]"), text[24000:])

	// With scripts the note also points at run_script for one large value.
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	server := newShopServer(t, cfg)
	scripted := connect(t, server, "key:secret")
	text, failed = callTool(t, scripted, "call_function", map[string]any{"name": "items.list_items", "args": map[string]any{"limit": 500}})
	assert.False(t, failed)
	require.Contains(t, text, "\n\n[incomplete: output cut at 24000 bytes of ")
	assert.True(t, strings.HasSuffix(text, " For one large response of a read-only function, use run_script (where allowed): the script receives the whole response (up to 4 MiB, memory permitting) and returns only the field or slice you need. Do not repeat a write.]"), text[24000:])
	assert.Contains(t, text[24000:], "for a read-only function. For one large response")
	assert.Less(t, len(text), 24000+len(server.cutHint)+160)
}

func TestServerComposite(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	session := connect(t, s, "other:pass")

	text, failed := callTool(t, session, "call_function", map[string]any{"name": "orders.summary", "args": map[string]any{"order_id": 7}})
	assert.False(t, failed, text)
	assert.JSONEq(t, `{"order_id":7,"key":"other","items":2}`, text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.summary", "args": map[string]any{"order_id": 999}})
	assert.True(t, failed)
	assert.Equal(t, "error not_found: order 999 not found", text)
}

func TestServerRunScript(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	s := newShopServer(t, cfg)
	session := connect(t, s, "key:secret")

	code := `const o = api.orders.get_order({order_id: 7})
const items = api.items.list_items({limit: 3})
console.log("items", items.length)
return {id: o.id, key: o.key, items: items.length}`
	text, failed := callTool(t, session, "run_script", map[string]any{"code": code})
	assert.False(t, failed, text)
	assert.Equal(t, `{"id":7,"key":"key","items":3}`+"\n"+`log: items 3`, text)

	code = `console.log("before")
api.orders.cancel_order({order_id: 7})`
	text, failed = callTool(t, session, "run_script", map[string]any{"code": code})
	assert.True(t, failed)
	assert.True(t, strings.HasPrefix(text, "error: script error: "), text)
	assert.Contains(t, text, "\nlog: before")
	assert.Contains(t, text, "not read-only")
}

func TestServerRunScriptHostileValue(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	session := connect(t, newShopServer(t, cfg), "key:secret")

	text, failed := callTool(t, session, "run_script", map[string]any{"code": `return {get x() { throw new Error("boom") }}`})
	assert.True(t, failed)
	assert.Equal(t, "error: script error: Error: boom (line 1)", text)

	text, failed = callTool(t, session, "run_script", map[string]any{"code": `throw {toString() { throw 1 }}`})
	assert.True(t, failed)
	assert.Equal(t, "error: script error: [object Object]", text)

	text, failed = callTool(t, session, "run_script", map[string]any{"code": `return 1`})
	assert.False(t, failed)
	assert.Equal(t, "1", text)
}

func TestServerRunScriptRequiresWhoAmI(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.WhoAmI = ""
	_, err := New(cfg)
	assert.Equal(t, ez.EINVALID, ez.ErrorCode(err))
	assert.Contains(t, err.Error(), "Config.Script.Enabled requires Config.WhoAmI")
}

// TestServerRunScriptChecksWhoAmI: BearerToHeaders accepts any key:secret
// token, so with WhoAmI set run_script runs only for credentials the REST
// handler accepts.
func TestServerRunScriptAllow(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	var seen json.RawMessage
	cfg.Script.Allow = func(ctx context.Context, whoami json.RawMessage) bool {
		seen = whoami
		return strings.Contains(string(whoami), `"role": "admin"`)
	}
	s := newShopServer(t, cfg)

	text, failed := callTool(t, connect(t, s, "key:secret"), "run_script", map[string]any{"code": "return 1"})
	assert.True(t, failed)
	assert.Equal(t, "error not_authorized: run_script is not enabled for this account", text)
	assert.Contains(t, string(seen), "key")
}

func TestServerRunScriptChecksWhoAmI(t *testing.T) {
	shop := shopApp()
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("API-KEY") == "revoked" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error": {"code": "not_authenticated", "message": "invalid API key", "request_id": "req-1"}}`)
			return
		}
		shop.ServeHTTP(w, r)
	})
	s := newShopServer(t, cfg)
	code := `console.log("ran")
return 1`

	text, failed := callTool(t, connect(t, s, "revoked:x"), "run_script", map[string]any{"code": code})
	assert.True(t, failed)
	assert.Equal(t, "error not_authenticated: run_script requires credentials the API accepts", text)

	text, failed = callTool(t, connect(t, s, "key:secret"), "run_script", map[string]any{"code": code})
	assert.False(t, failed, text)
	assert.Equal(t, "1\nlog: ran", text)
}

func TestServerRecoversToolPanic(t *testing.T) {
	boom := NewComposite("orders", "boom", func(ctx context.Context, call Caller, in orderSummaryInput) (OrderSummary, error) {
		panic("kaboom")
	})
	boom.Summary = "Always panics"
	cfg := shopConfig(t)
	cfg.Composites = append(cfg.Composites, boom)
	session := connect(t, newShopServer(t, cfg), "key:secret")

	text, failed := callTool(t, session, "call_function", map[string]any{"name": "orders.boom", "args": map[string]any{"order_id": 7}})
	assert.True(t, failed)
	assert.Equal(t, "error internal: call_function panicked: kaboom", text)

	text, failed = callTool(t, session, "call_function", map[string]any{"name": "orders.summary", "args": map[string]any{"order_id": 7}})
	assert.False(t, failed, text)
}

// TestServerRunScriptReportsFailures: a panic in a function a script calls
// and an internal failure of the runtime reach Config.OnError; the agent
// sees generic text.
func TestServerRunScriptReportsFailures(t *testing.T) {
	boom := NewComposite("orders", "boom", func(ctx context.Context, call Caller, in orderSummaryInput) (OrderSummary, error) {
		panic("kaboom")
	})
	boom.Summary = "Always panics"
	boom.ReadOnly = true
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Composites = append(cfg.Composites, boom)
	var mu sync.Mutex
	var reported []error
	cfg.OnError = func(ctx context.Context, err error) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, err)
	}
	s := newShopServer(t, cfg)
	session := connect(t, s, "key:secret")

	text, failed := callTool(t, session, "run_script", map[string]any{"code": `return api.orders.boom({order_id: 7})`})
	assert.True(t, failed)
	assert.Equal(t, "error: script error: Error: orders.boom: the call failed (line 1)", text)
	mu.Lock()
	require.Len(t, reported, 1)
	assert.Contains(t, reported[0].Error(), "orders.boom panicked: kaboom")
	assert.Contains(t, reported[0].Error(), "goroutine ")
	mu.Unlock()

	broken, err := newScriptEngine()
	require.NoError(t, err)
	require.NoError(t, broken.runtime.Close(context.Background()))
	s.engine = broken
	text, failed = callTool(t, session, "run_script", map[string]any{"code": `return 1`})
	assert.True(t, failed)
	assert.Equal(t, "error: cannot start the script runtime", text)
	mu.Lock()
	require.Len(t, reported, 2)
	assert.Equal(t, ez.EINTERNAL, ez.ErrorCode(reported[1]))
	mu.Unlock()
}

// TestServerSharesScriptEngine: every Server of the process runs scripts on
// the one engine, so creating Servers does not accumulate compiled modules.
func TestServerSharesScriptEngine(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	first := newShopServer(t, cfg)
	second := newShopServer(t, cfg)
	assert.Same(t, first.engine, second.engine)
}

func TestServerSnapshot(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	s := newShopServer(t, cfg)

	first, err := s.Snapshot()
	require.NoError(t, err)
	second, err := s.Snapshot()
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second))
	golden(t, "snapshot", string(first))

	info := s.referenceInfo()
	assert.Equal(t, "Shop", info.Name)
	assert.Equal(t, "2.3.0", info.Version)
	require.Len(t, info.Tools, 6)
	assert.Equal(t, "call_function", info.Tools[4].Name)
	assert.Contains(t, string(info.Tools[4].InputSchema), `"required":["name"]`)
}

func TestBearerToHeaders(t *testing.T) {
	auth := BearerToHeaders("X-Key", "X-Secret")

	header, err := auth(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, header)

	header, err = auth(context.Background(), "abc:def:ghi")
	require.NoError(t, err)
	assert.Equal(t, "abc", header.Get("X-Key"))
	assert.Equal(t, "def:ghi", header.Get("X-Secret"))

	_, err = auth(context.Background(), "abc")
	assert.Equal(t, ez.EINVALID, ez.ErrorCode(err))
}

func TestBearerPassthrough(t *testing.T) {
	auth := BearerPassthrough()

	header, err := auth(context.Background(), "")
	require.NoError(t, err)
	assert.Empty(t, header)

	header, err = auth(context.Background(), "abc:def")
	require.NoError(t, err)
	assert.Equal(t, http.Header{"Authorization": {"Bearer abc:def"}}, header)
}

// TestServerDefaultAuthPassthrough: without Config.Auth the bearer token of
// the MCP request reaches the REST handler unchanged, and a malformed
// Authorization header reaches it as no credentials at all.
func TestServerDefaultAuthPassthrough(t *testing.T) {
	s, err := New(Config{Spec: []byte(dispatchSpec), Handler: dispatchApp()})
	require.NoError(t, err)

	tokens := map[string]string{
		"abc":       "Bearer abc",
		"key:sec.1": "Bearer key:sec.1",
		// An extra blank after the scheme is allowed by RFC 7235 and by the
		// SDK's bearer gate, so it passes through normalised.
		" abc":    "Bearer abc",
		"abc def": "",
	}
	for token, want := range tokens {
		t.Run(token, func(t *testing.T) {
			text, failed := callTool(t, connect(t, s, token), "call_function", map[string]any{"name": "items.get", "args": map[string]any{"id": 1}})
			require.False(t, failed, text)
			var got dispatchEcho
			require.NoError(t, json.Unmarshal([]byte(text), &got), text)
			assert.Equal(t, want, got.Headers["Authorization"])
		})
	}
}

func TestServerReference(t *testing.T) {
	s := newShopServer(t, shopConfig(t))
	html, err := s.Reference()
	require.NoError(t, err)
	page := string(html)
	assert.Contains(t, page, "MCP reference")
	assert.Contains(t, page, `id="tool-call_function"`)
	for _, f := range s.Catalog().Functions() {
		assert.Contains(t, page, f.Name)
	}
}

// TestServerRunScriptSlotAfterWhoAmI: a run takes its slot only after the
// WhoAmI call, so while every slot is busy a bogus token is refused for its
// credentials and never waits for a slot, and a valid caller is refused by
// the slot after its one WhoAmI call.
func TestServerRunScriptSlotAfterWhoAmI(t *testing.T) {
	shop := shopApp()
	var mu sync.Mutex
	whoami := map[string]int{}
	entered := make(chan struct{})
	unblock := make(chan struct{})
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Script.MaxConcurrent = 1
	cfg.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("API-KEY")
		if r.URL.Path == "/me" {
			mu.Lock()
			whoami[key]++
			mu.Unlock()
			if key == "bogus" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error": {"code": "not_authenticated", "message": "invalid API key", "request_id": "req-1"}}`)
				return
			}
		}
		if r.URL.Path == "/items" {
			close(entered)
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}
		shop.ServeHTTP(w, r)
	})
	count := func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return whoami[key]
	}
	s := newShopServer(t, cfg)

	done := runScriptAsync(t, connect(t, s, "a:x"), `return api.items.list_items({limit: 1}).length`)
	<-entered

	text, failed := callTool(t, connect(t, s, "bogus:x"), "run_script", map[string]any{"code": "return 2"})
	assert.True(t, failed)
	assert.Equal(t, "error not_authenticated: run_script requires credentials the API accepts", text)
	assert.Equal(t, 1, count("bogus"))

	text, failed = callTool(t, connect(t, s, "b:x"), "run_script", map[string]any{"code": "return 3"})
	assert.True(t, failed)
	assert.Equal(t, "error "+ez.ERESOURCEEXHAUSTED+": too many scripts are running; try again shortly", text)
	assert.Equal(t, 1, count("b"))

	close(unblock)
	res := <-done
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	assert.False(t, res.IsError)
	assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)
	assert.Equal(t, 1, count("a"))
}

// whoAmIBlocker serves the shop with a /me that blocks for the API key "a"
// until unblock is called, and counts the /me calls of each key.
type whoAmIBlocker struct {
	entered chan struct{}
	unblock func()
	mu      sync.Mutex
	calls   map[string]int
}

func newWhoAmIBlocker(t *testing.T, cfg *Config) *whoAmIBlocker {
	t.Helper()
	shop := shopApp()
	release := make(chan struct{})
	var once sync.Once
	b := &whoAmIBlocker{entered: make(chan struct{}, 4), calls: map[string]int{}}
	b.unblock = func() {
		once.Do(func() {
			close(release)
		})
	}
	t.Cleanup(b.unblock)
	cfg.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("API-KEY")
		if r.URL.Path == "/me" {
			b.mu.Lock()
			b.calls[key]++
			b.mu.Unlock()
			if key == "a" {
				b.entered <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
		}
		shop.ServeHTTP(w, r)
	})
	return b
}

func (b *whoAmIBlocker) count(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[key]
}

// runScriptAsync calls run_script in the background and sends its result.
func runScriptAsync(t *testing.T, session *mcp.ClientSession, code string) chan *mcp.CallToolResult {
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "run_script", Arguments: map[string]any{"code": code}})
		assert.NoError(t, err)
		done <- res
	}()
	return done
}

// TestServerRunScriptClaimBeforeSlot: a caller with a bearer token is
// claimed first, so while its script is still in the WhoAmI call its second
// parallel script is refused at once, takes no slot and makes no WhoAmI
// call. With a single slot, another caller still runs, so the script in the
// WhoAmI call holds no slot.
func TestServerRunScriptClaimBeforeSlot(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Script.MaxConcurrent = 1
	blocker := newWhoAmIBlocker(t, &cfg)
	s := newShopServer(t, cfg)

	first := runScriptAsync(t, connect(t, s, "a:x"), "return 1")
	<-blocker.entered

	second := runScriptAsync(t, connect(t, s, "a:x"), "return 2")
	select {
	case res := <-second:
		require.NotNil(t, res)
		require.Len(t, res.Content, 1)
		assert.True(t, res.IsError)
		assert.Equal(t, "error "+ez.ERESOURCEEXHAUSTED+": a script is already running for this account; wait for it to finish", res.Content[0].(*mcp.TextContent).Text)
	case <-blocker.entered:
		blocker.unblock()
		t.Fatal("the second script of a reached the WhoAmI call")
	}
	assert.Equal(t, 1, blocker.count("a"))

	text, failed := callTool(t, connect(t, s, "b:x"), "run_script", map[string]any{"code": "return 3"})
	assert.False(t, failed)
	assert.Equal(t, "3", text)

	blocker.unblock()
	res := <-first
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	assert.False(t, res.IsError)
	assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)
}

// TestServerRunScriptClaimWithoutTokenBeforeSlot: a caller without a bearer
// token is claimed by its WhoAmI response before it takes a slot, so with a
// single slot busy with its own script its second script is refused at once
// as already running instead of waiting for the slot.
func TestServerRunScriptClaimWithoutTokenBeforeSlot(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Script.MaxConcurrent = 1
	entered, unblock := blockItems(&cfg)
	s := newShopServer(t, cfg)

	first := runScriptAsync(t, connect(t, s, ""), `return api.items.list_items({limit: 1}).length`)
	<-entered

	start := time.Now()
	text, failed := callTool(t, connect(t, s, ""), "run_script", map[string]any{"code": "return 2"})
	assert.True(t, failed)
	assert.Equal(t, "error "+ez.ERESOURCEEXHAUSTED+": a script is already running for this account; wait for it to finish", text)
	assert.Less(t, time.Since(start), defaultScriptSlotWait)

	close(unblock)
	res := <-first
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	assert.False(t, res.IsError)
	assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)
}

// blockItems makes cfg serve the shop with a /items that sends on entered and
// then blocks until unblock is closed.
func blockItems(cfg *Config) (entered chan struct{}, unblock chan struct{}) {
	shop := shopApp()
	entered = make(chan struct{}, 2)
	unblock = make(chan struct{})
	cfg.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/items" {
			entered <- struct{}{}
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}
		shop.ServeHTTP(w, r)
	})
	return entered, unblock
}

// TestServerRunScriptSlotWait: a Server waits for a free slot as long as
// ScriptConfig.SlotWait, so with a short one a script that finds the only
// slot busy is refused before the default wait ends.
func TestServerRunScriptSlotWait(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Script.MaxConcurrent = 1
	cfg.Script.SlotWait = 50 * time.Millisecond
	entered, unblock := blockItems(&cfg)
	s := newShopServer(t, cfg)

	first := runScriptAsync(t, connect(t, s, "a:x"), `return api.items.list_items({limit: 1}).length`)
	<-entered

	session := connect(t, s, "b:x")
	start := time.Now()
	text, failed := callTool(t, session, "run_script", map[string]any{"code": "return 2"})
	assert.True(t, failed)
	assert.Equal(t, "error "+ez.ERESOURCEEXHAUSTED+": too many scripts are running; try again shortly", text)
	assert.Less(t, time.Since(start), defaultScriptSlotWait)

	close(unblock)
	res := <-first
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	assert.False(t, res.IsError)
	assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)
}

// TestServerRunScriptTokensShareWhoAmI: without CallerKey a caller with a
// bearer token is told apart by the token alone, so two tokens whose WhoAmI
// responses are equal run their scripts at once.
func TestServerRunScriptTokensShareWhoAmI(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Script.MaxConcurrent = 2
	entered, unblock := blockItems(&cfg)
	s := newShopServer(t, cfg)

	first := runScriptAsync(t, connect(t, s, "a:x"), `return api.items.list_items({limit: 1}).length`)
	<-entered

	text, failed := callTool(t, connect(t, s, "a:y"), "run_script", map[string]any{"code": "return 2"})
	assert.False(t, failed)
	assert.Equal(t, "2", text)

	close(unblock)
	res := <-first
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	assert.False(t, res.IsError)
	assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)
}

// TestServerRunScriptCallerKey: with CallerKey the callers it gives the same
// key run one script at a time between them, so a second token of the person
// whose script is running is refused at once, after its WhoAmI call. A caller
// it gives no key is told apart by its token and runs.
func TestServerRunScriptCallerKey(t *testing.T) {
	cfg := shopConfig(t)
	cfg.Script.Enabled = true
	cfg.Script.MaxConcurrent = 2
	cfg.Script.CallerKey = func(ctx context.Context, whoami json.RawMessage) string {
		var me struct {
			Key string `json:"key"`
		}
		err := json.Unmarshal(whoami, &me)
		if err != nil {
			return ""
		}
		if me.Key == "phone" || me.Key == "laptop" {
			return "person-1"
		}
		return ""
	}
	entered, unblock := blockItems(&cfg)
	s := newShopServer(t, cfg)

	first := runScriptAsync(t, connect(t, s, "phone:x"), `return api.items.list_items({limit: 1}).length`)
	<-entered

	start := time.Now()
	text, failed := callTool(t, connect(t, s, "laptop:x"), "run_script", map[string]any{"code": "return 2"})
	assert.True(t, failed)
	assert.Equal(t, "error "+ez.ERESOURCEEXHAUSTED+": a script is already running for this account; wait for it to finish", text)
	assert.Less(t, time.Since(start), defaultScriptSlotWait)

	text, failed = callTool(t, connect(t, s, "other:x"), "run_script", map[string]any{"code": "return 3"})
	assert.False(t, failed)
	assert.Equal(t, "3", text)

	close(unblock)
	res := <-first
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	assert.False(t, res.IsError)
	assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)

	// Once the person's script ends, their other token runs.
	text, failed = callTool(t, connect(t, s, "laptop:x"), "run_script", map[string]any{"code": "return 4"})
	assert.False(t, failed)
	assert.Equal(t, "4", text)
}

// TestServerRunScriptCallerKeyWithoutToken: a caller without a bearer token
// is claimed by the key CallerKey gives it, so it is refused at once while a
// script of a token with the same key runs. When CallerKey gives it no key it
// is still claimed by its WhoAmI response, so its own second script is
// refused at once.
func TestServerRunScriptCallerKeyWithoutToken(t *testing.T) {
	cases := []struct {
		name       string
		key        string
		firstToken string
	}{
		{name: "key shared with a token", key: "person-1", firstToken: "phone:x"},
		{name: "no key", key: "", firstToken: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := shopConfig(t)
			cfg.Script.Enabled = true
			cfg.Script.MaxConcurrent = 2
			cfg.Script.CallerKey = func(ctx context.Context, whoami json.RawMessage) string {
				return tc.key
			}
			entered, unblock := blockItems(&cfg)
			s := newShopServer(t, cfg)

			first := runScriptAsync(t, connect(t, s, tc.firstToken), `return api.items.list_items({limit: 1}).length`)
			<-entered

			start := time.Now()
			text, failed := callTool(t, connect(t, s, ""), "run_script", map[string]any{"code": "return 2"})
			assert.True(t, failed)
			assert.Equal(t, "error "+ez.ERESOURCEEXHAUSTED+": a script is already running for this account; wait for it to finish", text)
			assert.Less(t, time.Since(start), defaultScriptSlotWait)

			close(unblock)
			res := <-first
			require.NotNil(t, res)
			require.Len(t, res.Content, 1)
			assert.False(t, res.IsError)
			assert.Equal(t, "1", res.Content[0].(*mcp.TextContent).Text)
		})
	}
}

// TestServerScriptKey: callers are keyed by a hash of the bearer token, of
// the WhoAmI response or of the key CallerKey returned, in separate key
// spaces.
func TestServerScriptKey(t *testing.T) {
	token := scriptKey("token", []byte("key:secret"))
	assert.True(t, strings.HasPrefix(token, "token:"), token)
	assert.NotContains(t, token, "secret")

	me := scriptKey("whoami", []byte(`{"id":1}`))
	assert.True(t, strings.HasPrefix(me, "whoami:"), me)
	assert.NotContains(t, me, "id")
	assert.NotEqual(t, me, scriptKey("whoami", []byte(`{"id":2}`)))

	// A token equal to a WhoAmI response or to a caller key does not share
	// its key.
	assert.NotEqual(t, scriptKey("token", []byte(`{"id":1}`)), me)
	assert.NotEqual(t, scriptKey("token", []byte("7")), scriptKey("caller", []byte("7")))
}
