// Package mcp exposes a REST API described by an OpenAPI 3.x document as a
// Model Context Protocol server with a fixed set of tools:
//
//   - whoami: who the caller is.
//   - search_functions: what exists, by module or free text, one dense line per function,
//     with the route and arguments when it lists five functions or fewer.
//   - describe_function: how to call one or more functions (typed args, return type).
//   - explain_term: the glossary (schemas and concepts, with the functions that use them).
//   - call_function: invoke any function through the REST handler in-process.
//   - run_script: optional, run a short JavaScript program that chains calls.
//
// Config.Tools promotes chosen catalog functions to tools of their own, for
// clients that should call them without searching and describing first.
// Server.Call invokes a function in-process without the MCP transport, and
// Function.InputSchema describes its flat arguments. A host that embeds
// its own agent can build a tool list from the same catalog.
// A promoted tool is named by Function.ToolName, units.list as
// units-list. Server.Tools lists the registered tools themselves, with the
// descriptions, schemas and hints a client sees, and Server.CallTool runs
// one in-process with the REST headers given and returns the text a client
// would get, so such a host can offer its model exactly the MCP tools.
//
// To keep a list within MaxOutputBytes, pass fields outside args to
// call_function. For example, ["profiles.id", "next_cursor", "has_next_page"]
// keeps the id of every profile and the two page markers. For a bare array
// use ["id"]. Paths start at the response root, cross arrays automatically
// and use dots between keys. Selecting a parent keeps all of its children.
// Omit fields for the original response.
//
// With scripts enabled, a read-only list that takes cursor and returns
// next_cursor and has_next_page can be counted in one run_script call:
//
//	const result = paginate_all(api.finance.list_billing_profiles, {limit: 50}, "profiles", 1000)
//	return {count: result.count, complete: result.complete}
//
// The last argument caps the merged rows (default 1000). The count is
// result.rows.length and complete is false if the cap cut the list short.
// Every page counts against MaxCalls and is subject to the usual limits.
//
// The catalog is derived from the document alone. Modules are the operation
// tags, functions are the operations, terms are the named component schemas.
// Nothing in this package knows about a particular application; projects add
// composites and concepts through Config.
//
// Mounting on an Echo app that already serves its OpenAPI document:
//
//	server, err := mcp.New(mcp.Config{
//		Spec:         openapiJSON,
//		Handler:      e,
//		Instructions: "Acme manages widgets and the people who order them.",
//		WhoAmI:       "accounts.me",
//		Concepts:     map[string]mcp.Concept{"Order": {Text: "A purchase placed by a customer.", Aliases: []string{"pedido"}}},
//		Script:       mcp.ScriptConfig{Enabled: true},
//	})
//	if err != nil {
//		return ez.Wrap(err)
//	}
//	e.Any("/mcp", echo.WrapHandler(server.Handler()))
//
// Clients connect over streamable HTTP with "Authorization: Bearer <token>";
// the default Auth forwards that header to the REST API unchanged, and
// BearerToHeaders maps a "key:secret" token to two headers instead. The
// server is stateless, so it runs behind any load balancer. Hosted clients
// that cannot hold an API key, such as claude.ai and ChatGPT connectors, log
// in through the OAuth server of the oauth subpackage, which supplies Auth
// and guards the endpoint.
//
// Config.OnToolCall receives every finished tool call, of the transport and
// of Server.CallTool, with its arguments, its result and its duration, so an
// app can record how agents use the server and improve what they read.
//
// Server.Snapshot returns the catalog as JSON; commit it and compare it in a
// test to catch unintended changes. Server.Reference renders a page that
// shows every tool, function and term exactly as the agent sees them.
package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/vanclief/ez"

	"github.com/vanclief/compose/components/rest/reference"
)

// Config configures a server. Spec and Handler are required.
type Config struct {
	// Name identifies the server to clients. Defaults to info.title.
	Name string
	// Version is reported to clients. Defaults to info.version.
	Version string
	// Spec is the OpenAPI 3.x document, JSON or YAML.
	Spec []byte
	// Handler serves the REST API. call_function builds an HTTP request and
	// dispatches it to Handler in-process, so auth, validation and errors
	// are exactly those of the REST API.
	Handler http.Handler
	// Instructions is the application paragraph placed before the generated
	// module list in the server instructions.
	Instructions string
	// Auth maps the bearer token of an MCP request to the headers the REST
	// API authenticates with. Defaults to BearerPassthrough().
	Auth AuthFunc
	// WhoAmI names the catalog function that whoami calls with no arguments,
	// for example "users.me"; New refuses a function with a required
	// argument. Empty makes whoami report the server identity only.
	WhoAmI string
	// Composites are hand-written functions added to the catalog.
	Composites []Composite
	// Concepts adds glossary entries for terms that are not schemas, or sets
	// the description and aliases of a schema term. Keys are term names.
	Concepts map[string]Concept
	// Script enables and bounds run_script.
	Script ScriptConfig
	// Tools names catalog functions, operations or composites, that the server
	// also exposes as first-class MCP tools next to the fixed set, for clients
	// that should call them without search_functions and describe_function
	// first. Each name is a full catalog name, "module.function", and becomes a
	// tool named by Function.ToolName, units.list as units-list. New refuses a
	// name the catalog does not have, one whose tool name does not match
	// ^[a-zA-Z0-9_-]{1,64}$, one with an argument name that does not match
	// ^[a-zA-Z0-9_.-]{1,64}$ (the Claude API's rule for property names), one
	// whose input schema has more than 1000 nodes, or a name given twice.
	// A promoted tool also takes optional fields to select response paths,
	// unless its function already takes fields or accepts arbitrary keys.
	// In either case call_function accepts fields separately from args.
	Tools []string
	// MaxOutputBytes caps the text of one tool result. A longer result is cut
	// and ends with an "[incomplete: output cut at N bytes of M ...]" note,
	// which comes after the cap. On a result that succeeded the note tells
	// the agent to narrow the request or, with Script.Enabled, to take one
	// large response of a read-only function through run_script, and never
	// to repeat a write; a failed result gets the note alone. The
	// call_function and run_script descriptions state the limit. Defaults to
	// 24000 (about 6k tokens).
	MaxOutputBytes int
	// OnError, when set, receives failures the agent sees only as generic
	// text: a panic in a tool handler or in a function a script calls, with
	// its stack, and internal failures of the script runtime. Optional.
	OnError func(ctx context.Context, err error)
	// OnToolCall, when set, receives every tool call once it has finished, of
	// the transport and of Server.CallTool alike, so an app can record how
	// agents use the server. It runs before the client gets the result, on
	// the goroutine of the call, so it should return quickly, and calls can
	// run at the same time, so it must be safe for concurrent use. ctx is
	// the context of the call: for the transport it descends from the
	// context of the HTTP request, so it carries what a handler wrapped
	// around Server.Handler put there, such as the caller. A panic in it
	// goes to OnError and the client still gets the result. Optional.
	OnToolCall func(ctx context.Context, call ToolCall)
}

// ToolCall is one finished tool call, as Config.OnToolCall receives it.
type ToolCall struct {
	// Tool is the name of the tool: one of the fixed tools, run_script or
	// the tool of a function of Config.Tools.
	Tool string
	// Function is the full catalog name the call names, whether or not the
	// catalog has it: the name argument of call_function, trimmed, or the
	// function of a promoted tool. Empty for every other tool, and for a
	// call_function whose name is missing or not a string.
	Function string
	// Arguments are the JSON arguments of the call as the client sent them,
	// before the defaults of the input schema are applied, or nil when it
	// sent none. For Server.CallTool they are the encoded args. They are the
	// client's own bytes: they can hold a secret the function takes, such as
	// a password, and the code of a script, so an app that stores them
	// removes what it must not keep.
	Arguments json.RawMessage
	// Text is the text the client gets: the result, or the error line, cut
	// to MaxOutputBytes as the client sees it, or the refusal of arguments
	// the tool cannot validate or decode, which is not cut. The result of a
	// function is the response of the REST API, so an app that only
	// measures the answer stores its length, not the text.
	Text string
	// Failed is the failed flag the client gets (isError): invalid
	// arguments, an error of Config.Auth, an unknown function, a REST error,
	// a script that failed or a panic.
	Failed bool
	// Duration is the time from the arrival of the call at the tool to its
	// result, the REST requests it made included.
	Duration time.Duration
}

// AuthFunc turns the bearer token of an MCP request into REST headers. The
// token is "" when the request has no well-formed "Authorization: Bearer
// <token>" header. An error means the token is not accepted; an empty token
// yields no headers.
type AuthFunc func(ctx context.Context, token string) (http.Header, error)

// Concept is a glossary entry supplied by the project.
type Concept struct {
	// Text is the paragraph explaining the term.
	Text string
	// Aliases are other names the agent may use for the term, in any language.
	Aliases []string
}

// ScriptConfig bounds run_script. The zero value disables it.
//
// Runtime: each script runs in a fresh QuickJS runtime compiled to
// WebAssembly and executed by wazero inside this process. The module is
// compiled once, when New enables scripts, and instantiated anew for every
// run, so nothing survives from one script to the next. The guest sees only
// its own linear memory; it cannot read or write Go memory or the Go stack.
//
// Memory: the embedded quickjs.wasm declares a 64 MiB maximum for its
// linear memory and the glue's allocator refuses past 48 MiB, so a script
// that allocates without end fails with a JavaScript out-of-memory error
// instead of growing the process. try/catch, finally and async functions
// cannot catch that error, so it ends the script, except where QuickJS's
// Promise code, such as a Promise executor, turns it into a rejection,
// which only a handler attached to that promise receives: awaiting or
// rethrowing it ends the script too. A script that handles it that way and
// goes on allocating without freeing gets a few more such errors, then
// null, which try/catch does catch, since QuickJS cannot build an error
// with no memory at all; a null that ends the script is reported as out of
// memory. On unix each run's
// memory is an anonymous mapping outside the Go heap, committed as the
// script touches it and released when the run ends, and a run whose
// memory cannot be mapped is refused with ERESOURCEEXHAUSTED and reported
// to OnError, since a limit on the process makes every run fail that way;
// elsewhere wazero grows it on the Go heap, copying as it grows, which can
// allocate a few hundred MiB for a run that fills its memory. The binary
// is this package's own build of quickjs-ng; quickjs/README.md and
// script.go record the recipe and the checksum.
//
// Stack: a few thousand nested calls fit; a deeper recursion throws a
// RangeError the script can catch. The runtime stack sits at the bottom of
// linear memory, so native code that overflows it traps and the script
// fails with "the script exhausted the runtime stack or memory".
//
// Timeout: the deadline is checked inside the compiled code, so native
// builtins such as JSON.stringify, regular expressions and array scans stop
// at the timeout too, and the runtime is then discarded. The timeout covers
// the whole run, function calls included. Go host code cannot be
// interrupted, so a Caller that ignores its context can hold a script, and
// its slot, past the timeout.
//
// Reach: the guest has no network, no environment, no files, no timers and
// no modules: QuickJS's standard library is not linked, so there is no std,
// os or bjson module, and there is no module loader, so every import()
// fails. Its stdout and stderr are discarded. Credentials never enter the
// guest; its only way out is two host functions, one that calls a catalog
// function and one that records a console.log line.
//
// Go enforces every rule on that way out: the function must exist in the
// catalog and be read-only unless AllowWrites is set, MaxCalls bounds the
// calls, the arguments must be a JSON object under a size cap, a response
// over its cap becomes an Error the script can catch instead of entering the
// guest, a result over its cap fails the script, and console.log output is
// capped in lines and bytes. The source of a script is capped as well. A
// panic in a function call reaches the script as a generic error and
// Config.OnError with its stack. The tool result puts the script's result,
// or its error, first and the console.log lines after it, so the output cap
// of the tool cuts the logs first and reaches the result only when the
// result alone is over the cap.
//
// Numbers: a script's numbers are JavaScript doubles, so it cannot pass
// every integer above 2^53 to a function exactly, while call_function and
// promoted tools pass such an integer with its digits.
//
// Concurrency: MaxConcurrent bounds the scripts running at once across all
// callers, and each caller runs one script at a time. Both refusals are
// ERESOURCEEXHAUSTED: a caller whose script is still running is refused at
// once, and a script that finds every slot busy waits for one first, as long
// as SlotWait. A script that waits holds no memory of the sandbox, and a
// caller has at most one waiting. Callers are told apart by a hash of their
// bearer token, or of the JSON their WhoAmI call returns when the request
// carries none, so a person who holds two tokens is two callers. CallerKey
// gives the caller a key of the app's choosing, for example the user id in
// the WhoAmI response, and then the tokens of one person run one script at a
// time between them. Every request claims its caller before it takes a slot:
// by its bearer token before the WhoAmI call, and after it by the key of
// CallerKey, or by the WhoAmI response when it has neither, so it is refused
// at once while its own script is still running. Every request makes the
// WhoAmI call and the Allow check before it takes a slot, so a caller
// without credentials the API accepts never takes one. These limits are
// kept in the Server, so each process that serves the API counts its own:
// two processes run twice MaxConcurrent scripts, and a caller one script in
// each. A script takes only the memory it uses, up to the linear memory
// maximum, so the scripts of one Server hold at most MaxConcurrent times
// that maximum plus overhead; several Servers in one process each allow
// that many. The ceiling does not bound the REST handler or the rest of the
// process, and decoding a call's arguments in Go can briefly cost tens of
// MiB of heap per MiB of JSON.
//
// Who may run scripts: New requires Config.WhoAmI when run_script is
// enabled, and every run first calls that function with the caller's
// credentials and refuses the script when the call fails. The default Auth,
// BearerPassthrough, forwards any token without checking it, and
// BearerToHeaders accepts any key:secret pair, so the WhoAmI call is what
// keeps anonymous callers out; name a function that fails without valid
// credentials. Set Allow to limit scripts to callers the operator trusts,
// for example by role in the WhoAmI response, and keep run_script disabled
// otherwise.
//
// Limit: this is an in-process sandbox, not a process boundary. It keeps a
// script from crashing the process through recursion, from running a native
// builtin past the timeout and from exhausting the Go heap, but a bug in
// wazero's compiler would be a way out, and a script can keep one CPU core
// busy for the whole timeout. The WhoAmI call still keeps anonymous callers
// out, and Allow is still recommended for callers the operator does not
// fully trust.
type ScriptConfig struct {
	// Enabled registers the run_script tool.
	Enabled bool
	// Allow, when set, decides per caller whether run_script may run: it
	// receives the JSON the WhoAmI function returned for the caller's
	// credentials. Use it to limit scripts to operators, for example by
	// role. Nil allows every caller WhoAmI accepts.
	Allow func(ctx context.Context, whoami json.RawMessage) bool
	// AllowWrites lets scripts call functions that are not read-only.
	AllowWrites bool
	// Timeout stops the script, function calls included. Defaults to 5s.
	Timeout time.Duration
	// MaxCalls bounds the function calls one script may make. Defaults to 200.
	MaxCalls int
	// MaxConcurrent bounds the scripts running at once across all callers;
	// defaults to 4. Each caller runs one script at a time.
	MaxConcurrent int
	// SlotWait is how long a script waits for a free slot when MaxConcurrent
	// scripts are already running; it is refused when none frees in that
	// time. Defaults to 1s. Timeout starts once the script has its slot, so
	// a run_script call can last its WhoAmI call, SlotWait and Timeout
	// together.
	SlotWait time.Duration
	// CallerKey, when set, names the caller a script runs for: it receives
	// the JSON the WhoAmI function returned for the caller's credentials,
	// and the callers it gives the same key run one script at a time between
	// them. Use it to count a person once whatever tokens they hold, for
	// example by the user id of the WhoAmI response. Nil, or an empty key,
	// tells callers apart by their bearer token, or by the WhoAmI response
	// when the request carries none.
	CallerKey func(ctx context.Context, whoami json.RawMessage) string
}

// Caller invokes catalog functions with the credentials of the current MCP
// request. Composites and scripts use it so every call goes through the REST
// handler.
type Caller interface {
	// Call invokes the function by catalog name with a flat argument object
	// and returns the response body. Errors carry the ez code of the REST
	// error.
	Call(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
}

// Composite is a hand-written function that lives in a module next to the
// functions derived from the document. Build one with NewComposite.
type Composite struct {
	// Module is the module name the function is listed under.
	Module string
	// Name is the function name inside the module, snake_case.
	Name string
	// Summary is the one-line description shown by search_functions.
	Summary string
	// Description is the longer text shown by describe_function, and by
	// search_functions when it lists five functions or fewer.
	Description string
	// ReadOnly marks the composite as safe for read-only scripts.
	ReadOnly bool
	// Input and Output are zero values of the argument and result types.
	// Their JSON Schemas are derived by reflection, which follows the Go
	// types: a field whose JSON form differs from its Go type, such as
	// json:",string" or json.RawMessage, is advertised as the Go type.
	Input  any
	Output any
	// Run executes the composite with the decoded arguments.
	Run func(ctx context.Context, call Caller, args json.RawMessage) (any, error)
}

// NewComposite builds a Composite from a typed run function. In and Out are
// structs with json tags; their schemas are derived by reflection.
func NewComposite[In, Out any](module, name string, run func(context.Context, Caller, In) (Out, error)) Composite {
	var in In
	var out Out
	return Composite{
		Module: module,
		Name:   name,
		Input:  in,
		Output: out,
		Run: func(ctx context.Context, call Caller, raw json.RawMessage) (any, error) {
			var args In
			if len(raw) > 0 {
				err := json.Unmarshal(raw, &args)
				if err != nil {
					return nil, ez.New(ez.EINVALID, "mcp: arguments of "+module+"."+name+" do not match: "+err.Error(), err)
				}
			}
			return run(ctx, call, args)
		},
	}
}

// Catalog is the agent-facing view of the document: modules holding
// functions, and terms. Order is deterministic so tool output and snapshots
// are stable.
type Catalog struct {
	Modules []*Module
	Terms   []*Term

	functions map[string]*Function
	modules   map[string]*Module
	terms     map[string]*Term
	// exact maps exact term names, aliases and component refs to their term,
	// so "User" finds its term when "user" holds the lowercase lookup key.
	exact map[string]*Term
}

// Module groups the functions of one tag.
type Module struct {
	// Name is the snake_case tag name.
	Name string
	// Description is the tag description, when the document has one.
	Description string
	// Functions are sorted by name.
	Functions []*Function
}

// Function is one operation or composite as the agent sees it.
type Function struct {
	// Name is the full name, "module.function".
	Name string
	// Module is the module name.
	Module string
	// Summary is the one-line description.
	Summary string
	// Description is the longer text, may be empty.
	Description string
	// Method and Path are the HTTP operation; empty for composites.
	Method string
	Path   string
	// Args is the flat argument list: path, query and header parameters
	// followed by the body properties. When a body property name collides
	// with a parameter the body is exposed as one "body" argument instead.
	// When the body's properties are arguments and its schema allows
	// properties it does not declare, other argument keys are accepted too
	// and sent in the body, except a key that is an argument name or a body
	// property in another letter case, a read-only body property, or body.
	Args []*Arg
	// Returns is the term name of the success response, or empty.
	Returns string
	// ReturnSchema is the resolved success response schema, or nil.
	ReturnSchema *reference.Schema
	// Deprecated mirrors the operation flag.
	Deprecated bool
	// Composite is true for hand-written functions.
	Composite bool
	// ReadOnly is true for GET and HEAD operations and read-only composites.
	ReadOnly bool
	// Destructive is true for DELETE operations and for write operations
	// (any method but GET and HEAD) marked x-destructive. A GET or HEAD
	// stays non-destructive whether or not it carries the mark.
	Destructive bool

	composite *Composite
	// doc is the document of an operation, nil for composites. InputSchema
	// resolves the refs nested in argument schemas through it.
	doc *reference.Document
	// bodyWhole is true when the request body is the single "body" argument
	// rather than one argument per property.
	bodyWhole bool
	// bodyRequired is true when the operation's request body is required and
	// its JSON media type has a schema, so a call without body arguments
	// still sends one, as {}. A required body without a schema leaves it
	// false and is not sent.
	bodyRequired bool
	// otherArgs is true when the body's properties are arguments and its
	// schema allows properties it does not declare: an argument key that is
	// not in Args is then sent in the body. otherSchema is the schema of
	// their values, nil for any value. bodyKeys are the properties the body
	// declares, read-only ones included.
	otherArgs   bool
	otherSchema *reference.Schema
	bodyKeys    []string
	// bodyType is the Content-Type of the request body: exactly
	// application/json for a media type whose type is application/json, with
	// or without parameters, else the x/y+json media type in canonical form,
	// the type in lower case with the document's parameters kept.
	bodyType string
}

// Arg is one argument of a function.
type Arg struct {
	// Name is the argument name as the agent passes it.
	Name string
	// In is where the REST request carries it: path, query, header or body.
	In string
	// Required mirrors the parameter flag or the body required list.
	Required bool
	// Description is the parameter or property description.
	Description string
	// Schema is the schema of the argument with its ref resolved, except a
	// nullable reference to a shared component, kept as {allOf: [{$ref}],
	// nullable: true} so the component stays named. Function.InputSchema
	// gives the resolved JSON Schema of every argument.
	Schema *reference.Schema

	// param is the document parameter of a path, query or header argument,
	// nil for body arguments. Dispatch serializes the value with its style.
	param *reference.Parameter
}

// Term is a glossary entry: a named schema, a project concept, or both.
type Term struct {
	// Name is the display name, unique within the catalog.
	Name string
	// Description is the schema description or the concept text.
	Description string
	// Aliases are other names that resolve to the term.
	Aliases []string
	// Schema is the component schema, or nil for concept-only terms.
	Schema *reference.Schema
	// AcceptedBy lists the functions whose arguments reference the schema.
	AcceptedBy []string
	// ReturnedBy lists the functions whose success response is the schema.
	ReturnedBy []string
}

// Function returns the function with the given full name.
func (c *Catalog) Function(name string) (*Function, bool) {
	f, ok := c.functions[name]
	return f, ok
}

// Module returns the module with the given name.
func (c *Catalog) Module(name string) (*Module, bool) {
	m, ok := c.modules[name]
	return m, ok
}

// Term returns the term by exact name, else by name or alias
// case-insensitively.
func (c *Catalog) Term(name string) (*Term, bool) {
	t, ok := c.exact[strings.TrimSpace(name)]
	if ok {
		return t, true
	}
	t, ok = c.terms[normalizeTerm(name)]
	return t, ok
}

// Functions lists every function in module order, then name order.
func (c *Catalog) Functions() []*Function {
	var out []*Function
	for _, m := range c.Modules {
		out = append(out, m.Functions...)
	}
	return out
}

// referenceInfo is what the reference page needs besides the catalog.
type referenceInfo struct {
	Name         string
	Version      string
	Instructions string
	Tools        []toolInfo
}

// toolInfo is one entry of tools/list as the reference page shows it.
type toolInfo struct {
	Name        string
	Description string
	// InputSchema is the JSON Schema of the tool arguments.
	InputSchema json.RawMessage
}
