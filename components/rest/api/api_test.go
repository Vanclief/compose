package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
	"github.com/vanclief/ez"

	"github.com/vanclief/compose/components/rest"
	"github.com/vanclief/compose/components/rest/api"
	"github.com/vanclief/compose/components/rest/api/internal/fixture"
	"github.com/vanclief/compose/components/rest/apitest"
	"github.com/vanclief/compose/components/rest/handler"
	"github.com/vanclief/compose/components/rest/requests"
	"github.com/vanclief/compose/drivers/databases/relational/postgres/pagination"
	"github.com/vanclief/compose/types"
)

const sentinel = "ZZZ_SENTINEL"

var projectID = uuid.MustParse("0192f3a1-0000-7000-8000-000000000001")

type server struct {
	e   *echo.Echo
	reg *api.Registry
	app *fixture.App
}

// newEcho returns an Echo instance that answers errors with
// rest.ErrorHandler and gives every request an id, as rest.Configure does:
// on the response, where the error envelope takes it from, and where
// requests.New reads it. It runs no other middleware, so nothing reads the
// body before the registry does.
func newEcho() *echo.Echo {
	e := echo.New()
	e.HTTPErrorHandler = rest.ErrorHandler()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			id := uuid.New().String()
			requests.SetRequestID(c.Request().Header, id)
			c.Response().Header().Set(echo.HeaderXRequestID, id)
			return next(c)
		}
	})
	return e
}

func newServer(t *testing.T) *server {
	t.Helper()

	e := newEcho()
	app := &fixture.App{}
	reg := api.New(e,
		api.Info("Sample API", "1.0.0"),
		api.Description("fixture API"),
		api.APIKeyHeader("API-KEY"),
		api.Server("https://api.example.com"),
		api.Authenticate(app.Authenticate),
	)

	rg := reg.Group("/runs", api.Timeout(60*time.Second))
	api.GET(rg, "", "list", app.List, api.Doc("List runs", "Cursor paginated."))
	api.GET(rg, "/:id", "get", app.Get)
	api.POST(rg, "", "create", app.Create)
	api.PATCH(rg, "/:id", "update", app.Update)
	api.PUT(rg, "/:id", "replace", app.Update, api.Hidden())
	api.POST(rg, "/archive", "archive", app.Archive, api.Hidden(), api.MaxBodyBytes(1024))
	api.GET(rg, "/:id/report", "report", app.Report, api.ContentType("application/pdf"))
	api.GET(rg, "/export", "export", app.Export, api.Produces("text/csv", app.ExportCSV))
	api.POST(rg, "/:id/artifacts", "upload", app.Upload, api.MaxBodyBytes(4096))
	api.PATCH(rg, "/:id/edit", "edit", app.Edit)

	hg := reg.Group("/health")
	api.GET(hg, "", "check", app.Health, api.Public(), api.Deprecated())

	reg.Ready()

	return &server{e: e, reg: reg, app: app}
}

func (s *server) do(method, target, body string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	}
	for i := 0; i+1 < len(header); i += 2 {
		if header[i+1] == "" {
			req.Header.Del(header[i])
			continue
		}
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	s.e.ServeHTTP(rec, req)
	return rec
}

// requireError asserts status and envelope, that the message contains want,
// and that it never echoes the sentinel.
func requireError(t *testing.T, rec *httptest.ResponseRecorder, status int, want string) handler.ErrorResponse {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())

	var resp handler.ErrorResponse
	err := json.Unmarshal(rec.Body.Bytes(), &resp)
	require.NoError(t, err)
	require.NotEmpty(t, resp.Error.RequestID)
	require.Contains(t, resp.Error.Message, want)
	require.NotContains(t, rec.Body.String(), sentinel)
	if status == http.StatusBadRequest {
		require.Equal(t, ez.EINVALID, resp.Error.Code)
	}
	return resp
}

func TestListQuery(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodGet, "/runs?limit=10&status=running&project_id="+projectID.String(), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.ListRequest)
	require.Equal(t, 10, got.Limit)
	require.Equal(t, fixture.RunningStatus, got.Status)
	require.Equal(t, projectID, got.ProjectID)

	// Unknown (case-mismatched) query keys are ignored, never bound; the
	// handler sees the default limit Validate applied.
	rec = s.do(http.MethodGet, "/runs?LIMIT=5000&Status=bogus", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = s.app.Last().(*fixture.ListRequest)
	require.Equal(t, pagination.DEFAULT_LIMIT, got.Limit)
	require.Equal(t, fixture.RunStatus(""), got.Status)

	rec = s.do(http.MethodGet, "/runs?limit=5000", "")
	requireError(t, rec, http.StatusBadRequest, "query limit must be <= 1000")

	rec = s.do(http.MethodGet, "/runs?limit=abc", "")
	requireError(t, rec, http.StatusBadRequest, "query limit must be integer")

	rec = s.do(http.MethodGet, "/runs?status=bogus", "")
	requireError(t, rec, http.StatusBadRequest, "query status must be one of")

	rec = s.do(http.MethodGet, "/runs?status="+sentinel, "")
	requireError(t, rec, http.StatusBadRequest, "must be one of")

	rec = s.do(http.MethodGet, "/runs?cursor=&limit=", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = s.app.Last().(*fixture.ListRequest)
	require.Equal(t, "", got.Cursor)
	require.Equal(t, pagination.DEFAULT_LIMIT, got.Limit)

	rec = s.do(http.MethodGet, "/runs?cursor=abc", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "abc", s.app.Last().(*fixture.ListRequest).Cursor)
}

func TestGetPath(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodGet, "/runs/not-a-uuid", "")
	requireError(t, rec, http.StatusBadRequest, "path id must be a valid uuid")

	rec = s.do(http.MethodGet, "/runs/"+fixture.KnownID.String(), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, fixture.KnownID, s.app.Last().(*fixture.GetRequest).RunID)

	rec = s.do(http.MethodGet, "/runs/"+fixture.MissingID.String(), "")
	resp := requireError(t, rec, http.StatusNotFound, "run not found")
	require.Equal(t, ez.ENOTFOUND, resp.Error.Code)
}

func TestUpdateBody(t *testing.T) {
	s := newServer(t)
	target := "/runs/" + fixture.KnownID.String()

	rec := s.do(http.MethodPatch, target, `{"max_total_runs":-1}`)
	requireError(t, rec, http.StatusBadRequest, "max_total_runs must be >= 0")

	rec = s.do(http.MethodPatch, target, `{"Status":"failed"}`)
	requireError(t, rec, http.StatusBadRequest, `did you mean "status"`)

	rec = s.do(http.MethodPatch, target, `{"STATUS":"`+sentinel+`"}`)
	requireError(t, rec, http.StatusBadRequest, `did you mean "status"`)

	rec = s.do(http.MethodPatch, target, `{"status":"pending"}`)
	requireError(t, rec, http.StatusBadRequest, "status must be one of")

	// Shape passes, the cross-field Validate still runs, before the handler.
	before := s.app.Last()
	rec = s.do(http.MethodPatch, target, `{"status":"failed"}`)
	requireError(t, rec, http.StatusBadRequest, "failure_reason is required when status is failed")
	require.Equal(t, before, s.app.Last(), "handler invoked despite Validate failing")

	rec = s.do(http.MethodPatch, target, `{"status":"failed","failure_reason":"x","max_total_runs":0}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.UpdateRequest)
	require.Equal(t, fixture.KnownID, got.RunID)
	require.NotNil(t, got.Status)
	require.Equal(t, fixture.FailedStatus, *got.Status)
	require.NotNil(t, got.FailureReason)
	require.Equal(t, "x", *got.FailureReason)
	require.NotNil(t, got.MaxTotalRuns)
	require.Equal(t, 0, *got.MaxTotalRuns)

	rec = s.do(http.MethodPatch, target, `{"failure_reason":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Nil(t, s.app.Last().(*fixture.UpdateRequest).FailureReason)

	rec = s.do(http.MethodPatch, target, `{"unknown_key":1}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = s.do(http.MethodPatch, target, `{"status":"failed"} garbage`)
	requireError(t, rec, http.StatusBadRequest, "body is not valid JSON")

	rec = s.do(http.MethodPatch, target, `{"failure_reason":"x"}`, echo.HeaderContentType, "text/plain")
	requireError(t, rec, http.StatusBadRequest, "content type must be application/json")

	rec = s.do(http.MethodPatch, target, `{"failure_reason":"x"}`, echo.HeaderContentType, "application/merge-patch+json")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = s.do(http.MethodPatch, target, `{"failure_reason":"x"}`, echo.HeaderContentType, "")
	requireError(t, rec, http.StatusBadRequest, "content type must be application/json")

	rec = s.do(http.MethodPatch, target, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Hidden operations are served and validated.
	rec = s.do(http.MethodPut, target, `{"max_total_runs":-1}`)
	requireError(t, rec, http.StatusBadRequest, "max_total_runs must be >= 0")

	rec = s.do(http.MethodPost, "/runs/archive", `{}`)
	requireError(t, rec, http.StatusBadRequest, "reason is required")

	rec = s.do(http.MethodPost, "/runs/archive", `{"reason":"done"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// nameRequest takes a free-text name.
type nameRequest struct {
	requests.NoRules
	Name string `json:"name"`
}

// TestBodyWithoutContentType: a non-empty body without a Content-Type is
// refused as a wrong one is, so a NUL byte rest.RejectNUL does not scan for
// cannot reach the handler; an empty body is absent whatever the header.
func TestBodyWithoutContentType(t *testing.T) {
	s := newServer(t)
	target := "/runs/" + fixture.KnownID.String()

	before := s.app.Last()
	rec := s.do(http.MethodPatch, target, `{"failure_reason":"x"}`, echo.HeaderContentType, "")
	requireError(t, rec, http.StatusBadRequest, "content type must be application/json")
	require.Equal(t, before, s.app.Last(), "handler invoked for a body without a Content-Type")

	rec = s.do(http.MethodPatch, target, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.UpdateRequest)
	require.Nil(t, got.FailureReason)

	e := newEcho()
	e.Use(rest.RejectNUL())
	calls := 0
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/names"), "", "create", func(ctx context.Context, req *nameRequest) (nodeResponse, error) {
		calls++
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	names := &server{e: e, reg: reg}

	rec = names.do(http.MethodPost, "/names", `{"name":"a\u0000b"}`)
	requireError(t, rec, http.StatusBadRequest, "Request body contains a NUL byte")

	rec = names.do(http.MethodPost, "/names", `{"name":"a\u0000b"}`, echo.HeaderContentType, "")
	requireError(t, rec, http.StatusBadRequest, "content type must be application/json")
	require.Zero(t, calls)

	rec = names.do(http.MethodPost, "/names", `{"name":"ab"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, calls)
}

func TestOptionalBody(t *testing.T) {
	s := newServer(t)
	target := "/runs/" + fixture.KnownID.String() + "/edit"

	rec := s.do(http.MethodPatch, target, `{"name":"x","status":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.EditRequest)
	require.Equal(t, fixture.KnownID, got.RunID)
	require.True(t, got.Name.Set)
	require.False(t, got.Name.Null)
	require.Equal(t, "x", got.Name.Value)
	require.True(t, got.Status.Set)
	require.True(t, got.Status.Null)
	require.False(t, got.Config.Set)
	require.Equal(t, "x", decode(t, rec.Body.Bytes())["name"])

	rec = s.do(http.MethodPatch, target, `{"status":"failed","config":{"retries":2}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = s.app.Last().(*fixture.EditRequest)
	require.False(t, got.Name.Set)
	status, ok := got.Status.Get()
	require.True(t, ok)
	require.Equal(t, fixture.FailedStatus, status)
	config, ok := got.Config.Get()
	require.True(t, ok)
	require.Equal(t, 2, config.Retries)

	rec = s.do(http.MethodPatch, target, `{"name":5}`)
	requireError(t, rec, http.StatusBadRequest, "name must be string or null")

	rec = s.do(http.MethodPatch, target, `{"name":""}`)
	requireError(t, rec, http.StatusBadRequest, "name must be at least 1 character")

	rec = s.do(http.MethodPatch, target, `{"status":"`+sentinel+`"}`)
	requireError(t, rec, http.StatusBadRequest, "status must be one of")

	// The case-collision check sees through the nullable wrapper.
	rec = s.do(http.MethodPatch, target, `{"Name":"x"}`)
	requireError(t, rec, http.StatusBadRequest, `Name is not a known field, did you mean "name"`)

	rec = s.do(http.MethodPatch, target, `{"config":{"Retries":1}}`)
	requireError(t, rec, http.StatusBadRequest, `config.Retries is not a known field, did you mean "retries"`)

	rec = s.do(http.MethodPatch, target, `{"config":{"retries":-1}}`)
	requireError(t, rec, http.StatusBadRequest, "config.retries must be >= 0")
}

func TestCreate(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodPost, "/runs", `{}`)
	requireError(t, rec, http.StatusBadRequest, "name is required")

	// Nested keys are matched case-insensitively by encoding/json too, so the
	// collision check must recurse through objects, nullable refs and arrays.
	rec = s.do(http.MethodPost, "/runs", `{"name":"x","config":{"Retries":1}}`)
	requireError(t, rec, http.StatusBadRequest, `config.Retries is not a known field, did you mean "retries"`)

	rec = s.do(http.MethodPost, "/runs", `{"name":"x","steps":[{"retries":1},{"RETRIES":"`+sentinel+`"}]}`)
	requireError(t, rec, http.StatusBadRequest, `steps.1.RETRIES is not a known field, did you mean "retries"`)

	rec = s.do(http.MethodPost, "/runs", `{"name":"x","config":{"retries":-1}}`)
	requireError(t, rec, http.StatusBadRequest, "config.retries must be >= 0")

	rec = s.do(http.MethodPost, "/runs", `{"name":"x","config":null,"steps":[{"retries":2}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = s.do(http.MethodPost, "/runs", "")
	requireError(t, rec, http.StatusBadRequest, "body is required")

	rec = s.do(http.MethodPost, "/runs", `{"name":""}`)
	requireError(t, rec, http.StatusBadRequest, "name must be at least 1 character")

	rec = s.do(http.MethodPost, "/runs", `{"name":1}`)
	requireError(t, rec, http.StatusBadRequest, "name must be string")

	rec = s.do(http.MethodPost, "/runs", `{"name":"nightly"}`, "X-Trace", "abc")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.CreateRequest)
	require.Equal(t, "nightly", got.Name)
	require.Equal(t, "abc", got.Trace)
}

// TestRepeatedKeys: a body in which an object repeats a key is refused before
// validation, which sees only the last value, while encoding/json would
// decode the first into what the second leaves behind.
func TestRepeatedKeys(t *testing.T) {
	s := newServer(t)

	for _, body := range []string{
		`{"name":"x","config":{"retries":-5},"config":{}}`,
		`{"name":"x","labels":{"a":{"retries":-7}},"labels":{}}`,
		`{"name":"x","config":{"Retries":-9},"config":{}}`,
		`{"name":"x","steps":[{"retries":-3}],"steps":[{}]}`,
		`{"name":"x","steps":[{"retries":1,"retries":2}]}`,
		`{"name":"` + sentinel + `","` + sentinel + `":1,"` + sentinel + `":2}`,
	} {
		rec := s.do(http.MethodPost, "/runs", body)
		resp := requireError(t, rec, http.StatusBadRequest, "body repeats an object key")
		require.Equal(t, "body repeats an object key", resp.Error.Message, body)
	}
	require.Nil(t, s.app.Last())

	// The same key in different objects, array items included.
	rec := s.do(http.MethodPost, "/runs", `{"name":"x","config":{"retries":1},"labels":{"retries":{"retries":2}},"steps":[{"retries":3},{"retries":4}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.CreateRequest)
	require.Equal(t, 1, got.Config.Retries)
	require.Equal(t, []fixture.Config{{Retries: 3}, {Retries: 4}}, got.Steps)

	// In a free-form field too.
	e := newEcho()
	calls := 0
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/free"), "", "create", func(ctx context.Context, body *freeForm) (nodeResponse, error) {
		calls++
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	free := &server{e: e, reg: reg}

	for _, body := range []string{`{"data":{"a":1,"a":2}}`, `{"data":[{"x":{"b":1,"b":1}}]}`} {
		rec = free.do(http.MethodPost, "/free", body)
		requireError(t, rec, http.StatusBadRequest, "body repeats an object key")
	}
	require.Zero(t, calls)

	rec = free.do(http.MethodPost, "/free", `{"data":{"a":{"x":1},"b":{"x":2}}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, calls)
}

func TestPublic(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodGet, "/health", "")
	require.Equal(t, http.StatusOK, rec.Code)
	require.JSONEq(t, `{"ok":true}`, rec.Body.String())
}

func TestNotReady(t *testing.T) {
	e := newEcho()
	app := &fixture.App{}
	reg := api.New(e, api.Authenticate(app.Authenticate))
	g := reg.Group("/health")
	api.GET(g, "", "check", app.Health)

	s := &server{e: e, reg: reg}
	rec := s.do(http.MethodGet, "/health", "")
	resp := requireError(t, rec, http.StatusInternalServerError, "")
	require.Equal(t, ez.EINTERNAL, resp.Error.Code)

	reg.Ready()
	rec = s.do(http.MethodGet, "/health", "")
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestConcurrentRequests(t *testing.T) {
	s := newServer(t)

	done := make(chan struct{})
	for i := 0; i < 16; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 25; j++ {
				rec := s.do(http.MethodGet, "/runs?limit=10&status=running", "")
				if rec.Code != http.StatusOK {
					t.Errorf("status %d: %s", rec.Code, rec.Body.String())
					return
				}
				rec = s.do(http.MethodGet, "/runs?limit=5000", "")
				if rec.Code != http.StatusBadRequest {
					t.Errorf("status %d: %s", rec.Code, rec.Body.String())
					return
				}
			}
		}()
	}
	for i := 0; i < 16; i++ {
		<-done
	}
}

func TestTimeParams(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodGet, "/runs?at=2026-10-11T10:00:00Z", "", "X-Since", "Sun, 11 Oct 2026 10:00:00 GMT")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.ListRequest)
	want := time.Date(2026, 10, 11, 10, 0, 0, 0, time.UTC)
	require.True(t, got.At.Equal(want), got.At)
	require.NotNil(t, got.Since)
	require.True(t, got.Since.Equal(want), got.Since)

	// santhosh's date-time accepts these, time.Time rejects them: a client
	// error, not a 500.
	for _, at := range []string{"2026-10-11t10:00:00z", "2026-12-31T23:59:60Z"} {
		rec = s.do(http.MethodGet, "/runs?at="+at, "")
		resp := requireError(t, rec, http.StatusBadRequest, "query at is invalid")
		require.NotContains(t, resp.Error.Message, at)
	}

	// date-time-http is not asserted by santhosh; parsing decides.
	rec = s.do(http.MethodGet, "/runs", "", "X-Since", "2026-10-11T10:00:00Z")
	requireError(t, rec, http.StatusBadRequest, "header x-since is invalid")

	rec = s.do(http.MethodGet, "/runs?at="+sentinel+"&limit=1", "", "X-Since", sentinel)
	requireError(t, rec, http.StatusBadRequest, "query at must be a valid date-time")
}

type bigIntRequest struct {
	requests.NoRules
	U *uint64  `json:"-" query:"u"`
	I *int64   `json:"-" query:"i"`
	N *big.Int `json:"-" query:"n"`
}

// TestBigIntParams: a uint64 parameter takes values at or above 2^63, and a
// signed one answers them with a 400. A big.Int takes values past both
// ranges, which a sized integer answers with a 400.
func TestBigIntParams(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *bigIntRequest
	api.GET(reg.Group("/big"), "", "get", func(ctx context.Context, req *bigIntRequest) (fixture.HealthResponse, error) {
		got = req
		return fixture.HealthResponse{}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/big?u=18446744073709551615", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, got.U)
	require.Equal(t, uint64(18446744073709551615), *got.U)

	rec = s.do(http.MethodGet, "/big?i=9223372036854775808", "")
	requireError(t, rec, http.StatusBadRequest, "query i is invalid")

	// An unsigned parameter takes one leading plus sign, as a signed one does.
	rec = s.do(http.MethodGet, "/big?u=%2B5", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, got.U)
	require.Equal(t, uint64(5), *got.U)
	for _, u := range []string{"-5", "%2B%2B5"} {
		rec = s.do(http.MethodGet, "/big?u="+u, "")
		requireError(t, rec, http.StatusBadRequest, "query u")
	}

	const huge = "123456789012345678901234567890"
	for _, n := range []string{huge, "-" + huge} {
		rec = s.do(http.MethodGet, "/big?n="+n, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, got.N)
		require.Equal(t, n, got.N.String())
	}
	// A leading zero is read in base 10, as it was validated: big.Int's own
	// text decoder would take 010 as octal.
	rec = s.do(http.MethodGet, "/big?n=010", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "10", got.N.String())

	rec = s.do(http.MethodGet, "/big?i="+huge, "")
	requireError(t, rec, http.StatusBadRequest, "query i is invalid")

	// A multipart integer above int64, or past both ranges, decodes into an
	// int field as a 400.
	for _, attempt := range []string{"9223372036854775808", huge} {
		body, contentType := form(t,
			part{name: "category", value: "log"},
			part{name: "attempt", value: attempt},
			part{name: "manifest", value: "steps: 3", filename: "manifest.yaml"},
		)
		rec = newServer(t).do(http.MethodPost, "/runs/"+fixture.KnownID.String()+"/artifacts", body, echo.HeaderContentType, contentType)
		requireError(t, rec, http.StatusBadRequest, "form values could not be decoded")
	}
}

// textParam accepts "ok" and refuses anything else with the error its text
// names: "wrapped" an ez.Wrap of a plain error, as the repo convention
// writes it, "internal" an ez EINTERNAL, anything else a plain error.
type textParam string

func (p *textParam) UnmarshalText(text []byte) error {
	switch string(text) {
	case "ok":
		*p = textParam(text)
		return nil
	case "wrapped":
		return ez.Wrap(errors.New("unknown value"))
	case "internal":
		return ez.New(ez.EINTERNAL, "lookup table missing", nil)
	}
	return errors.New("unknown value")
}

type textParamRequest struct {
	requests.NoRules
	P textParam `json:"-" query:"p"`
}

// TestTextParamErrors: a TextUnmarshaler's error refuses client input, so it
// is a 400 whatever its ez code.
func TestTextParamErrors(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	api.GET[textParamRequest, fixture.HealthResponse](reg.Group("/text"), "", "get", stub)
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/text?p=ok", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	for _, value := range []string{"bad", "wrapped", "internal"} {
		rec = s.do(http.MethodGet, "/text?p="+value, "")
		resp := requireError(t, rec, http.StatusBadRequest, "query p is invalid")
		require.Equal(t, "query p is invalid", resp.Error.Message, value)
	}
}

type localeRequest struct {
	requests.NoRules
	Locale  types.Locale   `json:"-" query:"locale"`
	Pointer *types.Locale  `json:"-" query:"pointer"`
	List    []types.Locale `json:"-" query:"list"`
}

// TestLocaleParams: a types.Locale parameter is normalised as in a JSON
// body, an unsupported value becoming the default locale.
func TestLocaleParams(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *localeRequest
	api.GET(reg.Group("/locale"), "", "get", func(ctx context.Context, req *localeRequest) (fixture.HealthResponse, error) {
		got = req
		return fixture.HealthResponse{}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/locale?locale=es&pointer=es&list=es,"+sentinel, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, types.Locale("es-MX"), got.Locale)
	require.NotNil(t, got.Pointer)
	require.Equal(t, types.Locale("es-MX"), *got.Pointer)
	require.Equal(t, []types.Locale{"es-MX", "en-US"}, got.List)

	rec = s.do(http.MethodGet, "/locale?locale="+sentinel+"&pointer="+sentinel, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, types.Locale("en-US"), got.Locale)
	require.NotNil(t, got.Pointer)
	require.Equal(t, types.Locale("en-US"), *got.Pointer)

	rec = s.do(http.MethodGet, "/locale", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, types.Locale(""), got.Locale)
	require.Nil(t, got.Pointer)
	require.Nil(t, got.List)
}

func TestMaxBody(t *testing.T) {
	s := newServer(t)
	huge := `{"reason":"` + strings.Repeat("a", 2<<20) + `"}`

	rec := s.do(http.MethodPost, "/runs/archive", huge)
	requireError(t, rec, http.StatusBadRequest, "body exceeds 1024 bytes")

	rec = s.do(http.MethodPost, "/runs", huge)
	requireError(t, rec, http.StatusBadRequest, "body exceeds 1048576 bytes")

	// MaxBodyBytes on New is the default, overridden per group or operation.
	e := newEcho()
	app := &fixture.App{}
	reg := api.New(e, api.MaxBodyBytes(64), api.Authenticate(app.Authenticate))
	api.POST(reg.Group("/small"), "", "archive", app.Archive)
	api.POST(reg.Group("/big", api.MaxBodyBytes(1024)), "", "archive", app.Archive)
	api.POST(reg.Group("/route"), "", "archive", app.Archive, api.MaxBodyBytes(1024))
	reg.Ready()
	small := &server{e: e, reg: reg}

	body := `{"reason":"` + strings.Repeat("a", 100) + `"}`
	rec = small.do(http.MethodPost, "/small", body)
	requireError(t, rec, http.StatusBadRequest, "body exceeds 64 bytes")

	rec = small.do(http.MethodPost, "/big", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = small.do(http.MethodPost, "/route", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestMapKeysNotEchoed(t *testing.T) {
	s := newServer(t)
	key := `evil\nkey<script>` + strings.Repeat("A", 200)

	rec := s.do(http.MethodPost, "/runs", `{"name":"x","labels":{"`+key+`":{"retries":-1}}}`)
	resp := requireError(t, rec, http.StatusBadRequest, "labels.*.retries must be >= 0")
	requireNoKey(t, resp.Error.Message)

	rec = s.do(http.MethodPost, "/runs", `{"name":"x","labels":{"`+key+`":{"Retries":1}}}`)
	resp = requireError(t, rec, http.StatusBadRequest, `labels.*.Retries is not a known field, did you mean "retries"`)
	requireNoKey(t, resp.Error.Message)

	rec = s.do(http.MethodPost, "/runs", `{"name":"x","labels":{"ok":{"retries":1}}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, s.app.Last().(*fixture.CreateRequest).Labels["ok"].Retries)
}

// TestNullMap: a map field accepts null, as a slice field does, and the
// handler receives a nil map.
func TestNullMap(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodPost, "/runs", `{"name":"x","labels":null,"steps":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := s.app.Last().(*fixture.CreateRequest)
	require.Nil(t, got.Labels)
	require.Nil(t, got.Steps)
}

func requireNoKey(t *testing.T, msg string) {
	t.Helper()
	require.NotContains(t, msg, "<script>")
	require.NotContains(t, msg, "\n")
	require.NotContains(t, msg, "AAAA")
}

func TestMergedErrors(t *testing.T) {
	s := newServer(t)

	rec := s.do(http.MethodPost, "/runs", `{"name":"","config":{"Retries":1},"steps":[{"retries":-1}]}`)
	resp := requireError(t, rec, http.StatusBadRequest, `config.Retries is not a known field, did you mean "retries"`)
	require.Contains(t, resp.Error.Message, "name must be at least 1 character")
	require.Contains(t, resp.Error.Message, "steps.0.retries must be >= 0")
}

func TestBlob(t *testing.T) {
	s := newServer(t)
	target := "/runs/" + fixture.KnownID.String() + "/report"

	// A Blob operation writes the app's bytes whatever the Accept header says.
	for _, accept := range []string{"", "application/json", "application/pdf"} {
		rec := s.do(http.MethodGet, target, "", echo.HeaderAccept, accept)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "application/pdf", rec.Header().Get(echo.HeaderContentType))
		require.Equal(t, `attachment; filename="run report.pdf"`, rec.Header().Get(echo.HeaderContentDisposition))
		require.Equal(t, "%PDF-1.7 "+fixture.KnownID.String(), rec.Body.String())
		require.Equal(t, "application/pdf", s.app.LastAccept())
	}

	// Errors keep the JSON envelope.
	rec := s.do(http.MethodGet, "/runs/"+fixture.MissingID.String()+"/report", "", echo.HeaderAccept, "application/pdf")
	requireError(t, rec, http.StatusNotFound, "run not found")
	require.Equal(t, echo.MIMEApplicationJSON, rec.Header().Get(echo.HeaderContentType))

	rec = s.do(http.MethodGet, "/runs/not-a-uuid/report", "")
	requireError(t, rec, http.StatusBadRequest, "path id must be a valid uuid")
}

func TestNegotiation(t *testing.T) {
	s := newServer(t)

	tests := []struct {
		accept string
		want   string
	}{
		{"", echo.MIMEApplicationJSON},
		{"*/*", echo.MIMEApplicationJSON},
		{"image/png", echo.MIMEApplicationJSON},
		{"text/csv", "text/csv"},
		{"TEXT/CSV; charset=utf-8", "text/csv"},
		// Accept order decides; q-values are ignored.
		{"text/csv;q=0.1, application/json", "text/csv"},
		{"application/json, text/csv", echo.MIMEApplicationJSON},
		{"application/xml, text/*", "text/csv"},
		{"image/png, */*", echo.MIMEApplicationJSON},
	}
	for _, tt := range tests {
		rec := s.do(http.MethodGet, "/runs/export?status=running", "", echo.HeaderAccept, tt.accept)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, tt.want, s.app.LastAccept(), tt.accept)
		require.Equal(t, tt.want, rec.Header().Get(echo.HeaderContentType), tt.accept)
		require.Equal(t, fixture.RunningStatus, s.app.Last().(*fixture.ExportRequest).Status)
		if tt.want == "text/csv" {
			require.Equal(t, fixture.ExportCSV, rec.Body.String())
			require.Equal(t, `attachment; filename=runs.csv`, rec.Header().Get(echo.HeaderContentDisposition))
			continue
		}
		require.Empty(t, rec.Header().Get(echo.HeaderContentDisposition))
		var resp fixture.ListResponse
		err := json.Unmarshal(rec.Body.Bytes(), &resp)
		require.NoError(t, err)
		require.Len(t, resp.Runs, 1)
	}

	// Validation errors are JSON even when CSV was negotiated.
	rec := s.do(http.MethodGet, "/runs/export?status=bogus", "", echo.HeaderAccept, "text/csv")
	requireError(t, rec, http.StatusBadRequest, "query status must be one of")

	// Operations without Produces negotiate application/json.
	rec = s.do(http.MethodGet, "/runs", "", echo.HeaderAccept, "text/csv")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, echo.MIMEApplicationJSON, s.app.LastAccept())
}

// part is a multipart form value, or a file when filename is set.
type part struct {
	name     string
	value    string
	filename string
}

// form encodes parts as multipart/form-data and returns the body and its
// Content-Type.
func form(t *testing.T, parts ...part) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, p := range parts {
		if p.filename == "" {
			err := w.WriteField(p.name, p.value)
			require.NoError(t, err)
			continue
		}
		fw, err := w.CreateFormFile(p.name, p.filename)
		require.NoError(t, err)
		_, err = fw.Write([]byte(p.value))
		require.NoError(t, err)
	}
	err := w.Close()
	require.NoError(t, err)
	return buf.String(), w.FormDataContentType()
}

func TestMultipart(t *testing.T) {
	s := newServer(t)
	target := "/runs/" + fixture.KnownID.String() + "/artifacts"
	upload := func(parts ...part) *httptest.ResponseRecorder {
		body, contentType := form(t, parts...)
		return s.do(http.MethodPost, target, body, echo.HeaderContentType, contentType)
	}
	manifest := part{name: "manifest", value: "steps: 3", filename: "manifest.yaml"}

	rec := upload(
		part{name: "category", value: "log"},
		part{name: "attempt", value: "2"},
		part{name: "tags", value: "a"},
		part{name: "tags", value: "b"},
		manifest,
		part{name: "files", value: "1", filename: "one.log"},
		part{name: "files", value: "2", filename: "two.log"},
	)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"manifest":"steps: 3","files":["one.log","two.log"]}`, rec.Body.String())
	got := s.app.Last().(*fixture.UploadRequest)
	require.Equal(t, fixture.KnownID, got.RunID)
	require.Equal(t, "log", got.Category)
	require.NotNil(t, got.Attempt)
	require.Equal(t, 2, *got.Attempt)
	require.Equal(t, []string{"a", "b"}, got.Tags)
	require.Equal(t, "manifest.yaml", got.Manifest.Filename)
	require.Len(t, got.Files, 2)

	// Optional values and files may be absent; empty values are absent.
	rec = upload(part{name: "category", value: "report"}, part{name: "attempt", value: ""}, manifest)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got = s.app.Last().(*fixture.UploadRequest)
	require.Nil(t, got.Attempt)
	require.Nil(t, got.Files)

	// An integer is read as query and path parameters read it: leading
	// zeros and a plus sign are accepted.
	for value, want := range map[string]int{"007": 7, "+5": 5} {
		rec = upload(part{name: "category", value: "log"}, part{name: "attempt", value: value}, manifest)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		got = s.app.Last().(*fixture.UploadRequest)
		require.NotNil(t, got.Attempt)
		require.Equal(t, want, *got.Attempt)
	}

	// Required values and files are reported together; case-mismatched keys
	// are ignored, never bound.
	rec = upload(part{name: "Category", value: "log"})
	resp := requireError(t, rec, http.StatusBadRequest, "category is required")
	require.Contains(t, resp.Error.Message, "manifest is required")

	rec = upload(part{name: "category", value: sentinel}, part{name: "attempt", value: "abc"}, manifest)
	resp = requireError(t, rec, http.StatusBadRequest, "attempt must be integer")
	require.Contains(t, resp.Error.Message, "category must be one of")

	rec = upload(part{name: "category", value: "log"}, part{name: "attempt", value: "0"}, manifest)
	requireError(t, rec, http.StatusBadRequest, "attempt must be >= 1")

	rec = upload(part{name: "category", value: "log"}, manifest, manifest)
	requireError(t, rec, http.StatusBadRequest, "manifest must be a single file")

	rec = upload(part{name: "category", value: "log"}, part{name: "manifest", value: strings.Repeat("a", 8192), filename: "big.yaml"})
	requireError(t, rec, http.StatusBadRequest, "body exceeds 4096 bytes")

	rec = s.do(http.MethodPost, target, `{"category":"log"}`)
	requireError(t, rec, http.StatusBadRequest, "content type must be multipart/form-data")

	rec = s.do(http.MethodPost, target, "--x\r\nbroken", echo.HeaderContentType, "multipart/form-data; boundary=x")
	requireError(t, rec, http.StatusBadRequest, "body is not a valid multipart form")

	body, contentType := form(t, part{name: "category", value: "log"}, manifest)
	rec = s.do(http.MethodPost, "/runs/not-a-uuid/artifacts", body, echo.HeaderContentType, contentType)
	requireError(t, rec, http.StatusBadRequest, "path id must be a valid uuid")
}

// optionalUploadRequest is a multipart request whose values and file are all
// optional.
type optionalUploadRequest struct {
	requests.NoRules
	Note *string               `json:"note"`
	File *multipart.FileHeader `json:"-" form:"file"`
}

// TestMultipartAllOptional: the document requires a multipart body even
// when every part is optional, as the server does.
func TestMultipartAllOptional(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	api.POST[optionalUploadRequest, nodeResponse](reg.Group("/notes"), "", "upload", stub)
	reg.Ready()
	s := &server{e: e, reg: reg}

	raw, err := reg.Spec(api.V31)
	require.NoError(t, err)
	require.Equal(t, true, dig(t, decode(t, raw), "paths", "/notes", "post", "requestBody", "required"))

	rec := s.do(http.MethodPost, "/notes", "")
	requireError(t, rec, http.StatusBadRequest, "content type must be multipart/form-data")

	body, contentType := form(t)
	rec = s.do(http.MethodPost, "/notes", body, echo.HeaderContentType, contentType)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// formNumbersRequest takes numbers as multipart form values.
type formNumbersRequest struct {
	requests.NoRules
	N    *big.Int              `json:"n"`
	I    *int64                `json:"i"`
	F    json.Number           `json:"f"`
	File *multipart.FileHeader `json:"-" form:"file"`
}

// TestMultipartExactNumbers: a form value is decoded as the exact number
// the client sent, or refused: an integer of more than 64 characters is
// refused as no integer.
func TestMultipartExactNumbers(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *formNumbersRequest
	api.POST(reg.Group("/numbers"), "", "upload", func(ctx context.Context, req *formNumbersRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}
	send := func(name, value string) *httptest.ResponseRecorder {
		body, contentType := form(t, part{name: name, value: value})
		return s.do(http.MethodPost, "/numbers", body, echo.HeaderContentType, contentType)
	}

	for _, n := range []string{"+" + strings.Repeat("9", 65), "0" + strings.Repeat("9", 65), "+1" + strings.Repeat("0", 70), strings.Repeat("9", 65)} {
		rec := send("n", n)
		requireError(t, rec, http.StatusBadRequest, "n must be integer or null")
		rec = send("i", n)
		requireError(t, rec, http.StatusBadRequest, "i must be integer or null")
	}

	for n, want := range map[string]string{
		"+5":                          "5",
		"007":                         "7",
		"+" + strings.Repeat("9", 63): strings.Repeat("9", 63),
		"0" + strings.Repeat("9", 63): strings.Repeat("9", 63),
		strings.Repeat("9", 64):       strings.Repeat("9", 64),
	} {
		rec := send("n", n)
		require.Equal(t, http.StatusOK, rec.Code, n+": "+rec.Body.String())
		require.Equal(t, want, got.N.String())
	}

	// A number keeps the client's literal, however the validator saw it.
	for _, f := range []string{"1e2", "1.0000000000000000000000000000000000000000000000000000000000000000001e2", "-0.5"} {
		rec := send("f", f)
		require.Equal(t, http.StatusOK, rec.Code, f+": "+rec.Body.String())
		require.Equal(t, json.Number(f), got.F)
	}
	for _, f := range []string{"+1.5", "007.5", "1e999999"} {
		rec := send("f", f)
		requireError(t, rec, http.StatusBadRequest, "f must be number")
	}
}

// requiredTagsRequest reads required:"true", required:"false" and no tag on
// query, header and file fields.
type requiredTagsRequest struct {
	requests.NoRules
	Must     string                `json:"-" query:"must" required:"true"`
	May      string                `json:"-" query:"may" required:"false"`
	Free     string                `json:"-" query:"free"`
	Token    string                `json:"-" header:"X-Token" required:"true"`
	Trace    string                `json:"-" header:"X-Trace" required:"false"`
	Span     string                `json:"-" header:"X-Span"`
	Manifest *multipart.FileHeader `json:"-" form:"manifest" required:"true"`
	Notes    *multipart.FileHeader `json:"-" form:"notes" required:"false"`
	Extra    *multipart.FileHeader `json:"-" form:"extra"`
}

type queryRequiredValues struct {
	requests.NoRules
	Title string `json:"-" query:"title" required:"True"`
	Yes   string `json:"-" query:"yes" required:"yes"`
	Empty string `json:"-" query:"empty" required:""`
}

type headerRequiredValues struct {
	requests.NoRules
	Title string `json:"-" header:"X-Title" required:"True"`
	Yes   string `json:"-" header:"X-Yes" required:"yes"`
	Empty string `json:"-" header:"X-Empty" required:""`
}

type fileRequiredValues struct {
	requests.NoRules
	Title *multipart.FileHeader `json:"-" form:"title" required:"True"`
	Yes   *multipart.FileHeader `json:"-" form:"yes" required:"yes"`
	Empty *multipart.FileHeader `json:"-" form:"empty" required:""`
}

// TestRequiredTagValues: a required tag on a parameter or a file field must
// be exactly true or false, as on a body field; true makes the parameter or
// the file required, false and no tag leave it optional.
func TestRequiredTagValues(t *testing.T) {
	reg := api.New(newEcho(), api.Public())
	msg := panicMessage(t, func() {
		api.GET[queryRequiredValues, nodeResponse](reg.Group("/query"), "", "list", stub)
	})
	require.Equal(t, `api: GET /query (query.list): openapi: api_test.queryRequiredValues.Title: the required tag must be "true" or "false", not "True"; api_test.queryRequiredValues.Yes: the required tag must be "true" or "false", not "yes"; api_test.queryRequiredValues.Empty: the required tag must be "true" or "false", not ""`, msg)

	msg = panicMessage(t, func() {
		api.GET[headerRequiredValues, nodeResponse](reg.Group("/header"), "", "list", stub)
	})
	require.Equal(t, `api: GET /header (header.list): openapi: api_test.headerRequiredValues.Title: the required tag must be "true" or "false", not "True"; api_test.headerRequiredValues.Yes: the required tag must be "true" or "false", not "yes"; api_test.headerRequiredValues.Empty: the required tag must be "true" or "false", not ""`, msg)

	msg = panicMessage(t, func() {
		api.POST[fileRequiredValues, nodeResponse](reg.Group("/files"), "", "upload", stub)
	})
	require.Equal(t, `api: POST /files (files.upload): form:"title" field Title: the required tag must be "true" or "false", not "True"; form:"yes" field Yes: the required tag must be "true" or "false", not "yes"; form:"empty" field Empty: the required tag must be "true" or "false", not ""`, msg)

	e := newEcho()
	reg = api.New(e, api.Public())
	api.POST[requiredTagsRequest, nodeResponse](reg.Group("/tags"), "", "create", stub)
	reg.Ready()
	s := &server{e: e, reg: reg}

	raw, err := reg.Spec(api.V31)
	require.NoError(t, err)
	op := dig(t, decode(t, raw), "paths", "/tags", "post")
	required := map[string]bool{}
	for _, p := range dig(t, op, "parameters").([]any) {
		param := p.(map[string]any)
		required[param["name"].(string)] = param["required"] == true
	}
	require.Equal(t, map[string]bool{"must": true, "may": false, "free": false, "x-token": true, "x-trace": false, "x-span": false}, required)
	require.Equal(t, []any{"manifest"}, dig(t, op, "requestBody", "content", "multipart/form-data", "schema", "required"))

	manifest := part{name: "manifest", value: "steps: 3", filename: "manifest.yaml"}
	upload := func(target string, header []string, parts ...part) *httptest.ResponseRecorder {
		body, contentType := form(t, parts...)
		return s.do(http.MethodPost, target, body, append(header, echo.HeaderContentType, contentType)...)
	}
	token := []string{"X-Token", "t"}

	rec := upload("/tags?must=m", token, manifest)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = upload("/tags", token, manifest)
	requireError(t, rec, http.StatusBadRequest, "query must is required")
	rec = upload("/tags?must=m", nil, manifest)
	requireError(t, rec, http.StatusBadRequest, "header x-token is required")
	rec = upload("/tags?must=m", token)
	requireError(t, rec, http.StatusBadRequest, "manifest is required")
}

// fileBoolValues puts boolean tags that are not exactly true or false on
// file fields.
type fileBoolValues struct {
	requests.NoRules
	Nullable   *multipart.FileHeader   `json:"-" form:"nullable" nullable:"yes"`
	Empty      *multipart.FileHeader   `json:"-" form:"empty" nullable:""`
	Hidden     *multipart.FileHeader   `json:"-" form:"hidden" hidden:"True"`
	Bare       *multipart.FileHeader   `json:"-" form:"bare" hidden:""`
	Deprecated *multipart.FileHeader   `json:"-" form:"deprecated" deprecated:""`
	Old        *multipart.FileHeader   `json:"-" form:"old" deprecated:"1"`
	Unique     []*multipart.FileHeader `json:"-" form:"unique" uniqueItems:"1"`
}

// textBoolValue puts a deprecated tag that is not exactly true or false on
// a form value of a multipart request.
type textBoolValue struct {
	requests.NoRules
	File  *multipart.FileHeader `json:"-" form:"file"`
	Title string                `json:"title" deprecated:"1"`
}

// nullableFile tags a file field nullable.
type nullableFile struct {
	requests.NoRules
	File *multipart.FileHeader `json:"-" form:"file" nullable:"true"`
}

// optionalFile is nullableFile without the tag.
type optionalFile struct {
	requests.NoRules
	File *multipart.FileHeader `json:"-" form:"file"`
}

// TestFileFieldBoolTags: every boolean tag on a file field must be exactly
// true or false, as on a form value; nullable:"true" on a single file is
// refused with advice that registers when followed.
func TestFileFieldBoolTags(t *testing.T) {
	reg := api.New(newEcho(), api.Public())
	msg := panicMessage(t, func() {
		api.POST[fileBoolValues, nodeResponse](reg.Group("/files"), "", "upload", stub)
	})
	require.Equal(t, `api: POST /files (files.upload): `+
		`form:"nullable" field Nullable: the nullable tag must be "true" or "false", not "yes"; `+
		`form:"empty" field Empty: the nullable tag must be "true" or "false", not ""; `+
		`form:"hidden" field Hidden: the hidden tag must be "true" or "false", not "True"; `+
		`form:"bare" field Bare: the hidden tag must be "true" or "false", not ""; `+
		`form:"deprecated" field Deprecated: the deprecated tag must be "true" or "false", not ""; `+
		`form:"old" field Old: the deprecated tag must be "true" or "false", not "1"; `+
		`form:"unique" field Unique: the uniqueItems tag must be "true" or "false", not "1"`, msg)

	msg = panicMessage(t, func() {
		api.POST[textBoolValue, nodeResponse](reg.Group("/texts"), "", "upload", stub)
	})
	require.Equal(t, `api: POST /texts (texts.upload): openapi: field 'Title': the deprecated tag must be "true" or "false", not "1"`, msg)

	msg = panicMessage(t, func() {
		api.POST[nullableFile, nodeResponse](reg.Group("/nullable"), "", "upload", stub)
	})
	require.Equal(t, `api: POST /nullable (nullable.upload): openapi: api_test.nullableFile.File: the nullable tag does not apply to a file field, which is optional unless it is required:"true"; drop the tag`, msg)

	reg = api.New(newEcho(), api.Public())
	api.POST[optionalFile, nodeResponse](reg.Group("/optional"), "", "upload", stub)
	reg.Ready()
}

// numberFormRequest is a multipart request with number form values.
type numberFormRequest struct {
	requests.NoRules
	Amount  json.Number           `json:"amount"`
	Amounts []json.Number         `json:"amounts"`
	Count   int                   `json:"count"`
	File    *multipart.FileHeader `json:"-" form:"file"`
}

// TestMultipartNumbers: a number form value reaches the handler as the
// client wrote it, as a query parameter and a JSON body field do, even where
// the validator checked other text; an integer that is no JSON number
// arrives in canonical text.
func TestMultipartNumbers(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *numberFormRequest
	api.POST(reg.Group("/numbers"), "", "create", func(ctx context.Context, req *numberFormRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	digits65 := "1" + strings.Repeat("2", 64)
	for _, amount := range []string{digits65, "1e2", "1.50", "-0"} {
		body, contentType := form(t, part{name: "amount", value: amount}, part{name: "amounts", value: "1e2,2.50"}, part{name: "count", value: "007"})
		rec := s.do(http.MethodPost, "/numbers", body, echo.HeaderContentType, contentType)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, json.Number(amount), got.Amount)
		require.Equal(t, []json.Number{"1e2", "2.50"}, got.Amounts)
		require.Equal(t, 7, got.Count)
	}
}

// FormMeta is embedded in formEmbedRequest through a json tag with no name.
type FormMeta struct {
	Note    string `json:"note"`
	Attempt *int   `json:"attempt"`
}

type formEmbedRequest struct {
	requests.NoRules
	FormMeta `json:",omitempty"`
	File     *multipart.FileHeader `json:"-" form:"file"`
}

// TestMultipartEmbeddedNamelessTag: an embedded struct whose json tag has no
// name has its fields promoted, as encoding/json does, so each is a form
// value of its own.
func TestMultipartEmbeddedNamelessTag(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *formEmbedRequest
	api.POST(reg.Group("/notes"), "", "upload", func(ctx context.Context, req *formEmbedRequest) (fixture.HealthResponse, error) {
		got = req
		return fixture.HealthResponse{}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	body, contentType := form(t, part{name: "note", value: "hello"}, part{name: "attempt", value: "3"})
	rec := s.do(http.MethodPost, "/notes", body, echo.HeaderContentType, contentType)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "hello", got.Note)
	require.NotNil(t, got.Attempt)
	require.Equal(t, 3, *got.Attempt)

	body, contentType = form(t, part{name: "attempt", value: "x"})
	rec = s.do(http.MethodPost, "/notes", body, echo.HeaderContentType, contentType)
	requireError(t, rec, http.StatusBadRequest, "attempt must be integer")
}

type tagsHeaderRequest struct {
	requests.NoRules
	Tags []string `json:"-" header:"x-tags" enum:"a,b"`
}

// TestHeaderList: an array header is a comma-separated list on one or more
// lines, with optional spaces around its items.
func TestHeaderList(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *tagsHeaderRequest
	api.GET(reg.Group("/tags"), "", "list", func(ctx context.Context, req *tagsHeaderRequest) (fixture.HealthResponse, error) {
		got = req
		return fixture.HealthResponse{}, nil
	})
	reg.Ready()
	send := func(lines ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/tags", nil)
		for _, line := range lines {
			req.Header.Add("X-Tags", line)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	for _, lines := range [][]string{{"a, b"}, {"a,b"}, {"a", "b"}, {" a ,\tb "}} {
		got = nil
		rec := send(lines...)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{"a", "b"}, got.Tags, lines)
	}

	rec := send("a, c")
	requireError(t, rec, http.StatusBadRequest, "header x-tags.1 must be one of")
}

type unsplitRequest struct {
	requests.NoRules
	Names  []string  `json:"-" query:"name" split:"false" example:"[\"Perez, Ana\"]"`
	Kinds  []string  `json:"-" query:"kind" split:"false" enum:"a,b"`
	Counts []int     `json:"-" query:"count" split:"false"`
	Tags   []string  `json:"-" query:"tag"`
	Lone   *[]string `json:"-" query:"lone" split:"false"`
	Split  []string  `json:"-" query:"split" split:"true"`
}

// TestQueryArraySplitFalse: an array query parameter tagged split:"false"
// takes each value as one item, commas and all, so an item that holds a
// comma can be sent alone. The schema checks the whole item, the item count
// follows, and an array without the tag is still split.
func TestQueryArraySplitFalse(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *unsplitRequest
	api.GET(reg.Group("/people"), "", "list", func(ctx context.Context, req *unsplitRequest) (fixture.HealthResponse, error) {
		got = req
		return fixture.HealthResponse{}, nil
	})
	reg.Ready()
	send := func(query string) *httptest.ResponseRecorder {
		got = nil
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/people?"+query, nil))
		return rec
	}

	// A lone value is one item; without the tag its commas separate two.
	rec := send("name=Perez,%20Ana&tag=a,b&lone=x,y")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"Perez, Ana"}, got.Names)
	require.Equal(t, []string{"a", "b"}, got.Tags)
	require.Equal(t, []string{"x,y"}, *got.Lone)

	// An example tag is a comma-separated list for a list of strings, so
	// the example of an item that holds a comma is written as JSON.
	raw, err := reg.Spec(api.V31)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"Perez, Ana"`)

	// split:"true" is the default said aloud.
	rec = send("split=a,b")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"a", "b"}, got.Split)

	// Repeated values are one item each, and empty ones are dropped, as
	// without the tag.
	rec = send("name=Ana&name=&name=Perez,%20Ana")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"Ana", "Perez, Ana"}, got.Names)

	// The schema checks the item as sent: the list a client joined with
	// commas is one item no enum value equals, and no integer.
	rec = send("kind=a,b")
	requireError(t, rec, http.StatusBadRequest, "query kind.0 must be one of")
	rec = send("count=1,2")
	requireError(t, rec, http.StatusBadRequest, "query count.0 must be integer")
	rec = send("count=1&count=2")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []int{1, 2}, got.Counts)

	// One value is one item toward MaxParameterValues, whatever its commas.
	rec = send("lone=" + ones(api.MaxParameterValues+1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, *got.Lone, 1)
	rec = send("tag=" + ones(api.MaxParameterValues+1))
	requireError(t, rec, http.StatusBadRequest, "parameters hold more than")

	// Each repeated value counts, with the items of the other parameters:
	// half the limit of each is let through, and one value more is not.
	half := api.MaxParameterValues / 2
	names := strings.Repeat("name=x&", half)
	rec = send(names + "tag=" + ones(half))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, got.Names, half)
	require.Len(t, got.Tags, half)
	rec = send(names + "name=x&tag=" + ones(half))
	requireError(t, rec, http.StatusBadRequest, "parameters hold more than")
}

func TestNegotiationVary(t *testing.T) {
	s := newServer(t)

	// An operation with Produces varies by Accept, errors included.
	rec := s.do(http.MethodGet, "/runs/export?status=running", "", echo.HeaderAccept, "text/csv")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{echo.HeaderAccept}, rec.Header().Values(echo.HeaderVary))

	rec = s.do(http.MethodGet, "/runs/export?status=running", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{echo.HeaderAccept}, rec.Header().Values(echo.HeaderVary))

	rec = s.do(http.MethodGet, "/runs/export?status=bogus", "", echo.HeaderAccept, "text/csv")
	requireError(t, rec, http.StatusBadRequest, "query status must be one of")
	require.Equal(t, []string{echo.HeaderAccept}, rec.Header().Values(echo.HeaderVary))

	// Operations with one media type do not.
	rec = s.do(http.MethodGet, "/runs", "", echo.HeaderAccept, "text/csv")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, rec.Header().Values(echo.HeaderVary))

	rec = s.do(http.MethodGet, "/runs/"+fixture.KnownID.String()+"/report", "", echo.HeaderAccept, "application/pdf")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, rec.Header().Values(echo.HeaderVary))
}

// Node is a recursive request body.
type Node struct {
	Retries  int    `json:"retries" maximum:"3"`
	Children []Node `json:"children,omitempty"`
}

func (n *Node) Validate() error {
	return nil
}

// nodeResponse is the response of the recursive body operation.
type nodeResponse struct {
	OK bool `json:"ok"`
}

// nodeServer registers POST /nodes, taking a Node, and counts its calls.
func nodeServer() (*server, *int) {
	e := newEcho()
	calls := 0
	create := func(ctx context.Context, body *Node) (nodeResponse, error) {
		calls++
		return nodeResponse{OK: true}, nil
	}
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/nodes"), "", "create", create)
	reg.Ready()
	return &server{e: e, reg: reg}, &calls
}

// nested returns a Node body whose arrays and objects nest depth levels (an
// odd depth): depth/2 levels of {"children":[ around innermost.
func nested(depth int, innermost string) string {
	levels := depth / 2
	return strings.Repeat(`{"children":[`, levels) + innermost + strings.Repeat(`]}`, levels)
}

// A case-mismatched key is reported at the deepest nesting the body limit
// allows: its value is the 64th level.
func TestCollisionsAtMaxDepth(t *testing.T) {
	s, calls := nodeServer()

	rec := s.do(http.MethodPost, "/nodes", nested(63, `{"Children":[]}`))
	path := strings.Repeat("children.0.", 31) + "Children"
	requireError(t, rec, http.StatusBadRequest, path+` is not a known field, did you mean "children"`)
	require.Zero(t, *calls)
}

// freeForm is a request body with a field of any JSON value.
type freeForm struct {
	requests.NoRules
	Data any `json:"data"`
}

// A JSON body may nest 64 levels, on a recursive type and in a free-form
// field alike; at 65 it is refused before validation and the handler does
// not run.
func TestBodyDepthLimit(t *testing.T) {
	s, calls := nodeServer()

	rec := s.do(http.MethodPost, "/nodes", nested(63, `{"children":[]}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, *calls)

	// Past the limit the invalid value inside is never reached.
	rec = s.do(http.MethodPost, "/nodes", nested(63, `{"children":[{"retries":999}]}`))
	requireError(t, rec, http.StatusBadRequest, "body is nested deeper than 64 levels")
	require.Equal(t, 1, *calls)

	e := newEcho()
	freeCalls := 0
	create := func(ctx context.Context, body *freeForm) (nodeResponse, error) {
		freeCalls++
		return nodeResponse{OK: true}, nil
	}
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/free"), "", "create", create)
	reg.Ready()
	free := &server{e: e, reg: reg}

	// The body object is the first level, the arrays the rest.
	arrays := func(n int) string {
		return `{"data":` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}`
	}
	rec = free.do(http.MethodPost, "/free", arrays(63))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, freeCalls)

	rec = free.do(http.MethodPost, "/free", arrays(64))
	requireError(t, rec, http.StatusBadRequest, "body is nested deeper than 64 levels")
	require.Equal(t, 1, freeCalls)
}

// The registry's own errors carry a frame for every function they pass
// through, for the error reporter: a body nested too deep one per level.
func TestErrorTraces(t *testing.T) {
	var reported error
	e := newEcho()
	e.HTTPErrorHandler = rest.ErrorHandler(rest.WithErrorReporter(func(c *echo.Context, err error) {
		reported = err
	}))
	reg := api.New(e, api.Public())
	api.POST[freeForm, nodeResponse](reg.Group("/free"), "", "create", stub)
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/free", `{"data":`+strings.Repeat("[", 64)+strings.Repeat("]", 64)+`}`)
	requireError(t, rec, http.StatusBadRequest, "body is nested deeper than 64 levels")
	trace := ez.ErrorStacktrace(reported)
	require.Contains(t, trace, "api.operation.readBody ")
	require.Equal(t, 65, strings.Count(trace, "api.canonicalBody "), trace)

	registrationTrace := func(fn func()) string {
		var err error
		func() {
			defer func() {
				err, _ = recover().(error)
			}()
			fn()
		}()
		require.Error(t, err)
		return ez.ErrorStacktrace(err)
	}
	g := api.New(newEcho(), api.Public()).Group("/runs")
	trace = registrationTrace(func() {
		api.GET[fixture.HealthRequest, fixture.HealthResponse](g, "/:id", "get", stub)
	})
	require.Contains(t, trace, "api.Registry.check ")
	require.Contains(t, trace, "api.checkPathParams ")

	csv := func(ctx context.Context, req *fixture.HealthRequest) (api.Blob, error) {
		return api.Blob{}, nil
	}
	trace = registrationTrace(func() {
		api.GET[fixture.HealthRequest, fixture.HealthResponse](g, "/export", "export", stub, api.Produces("text/CSV", csv))
	})
	require.Contains(t, trace, "api.checkProduces ")
	require.Contains(t, trace, "api.checkMediaType ")

	trace = registrationTrace(func() {
		api.GET[fixture.HealthRequest, api.Blob](g, "/report", "report", stub, api.ContentType("application/json"))
	})
	require.Contains(t, trace, "api.checkProduces ")
	require.Contains(t, trace, "api.checkMediaType ")
}

// doWithin runs the request and fails the test when it has not answered
// after d.
func doWithin(t *testing.T, d time.Duration, s *server, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- s.do(method, target, body)
	}()
	select {
	case rec := <-done:
		return rec
	case <-time.After(d):
		t.Fatalf("%s %.40s still running after %s", method, target, d)
		return nil
	}
}

// floatsRequest takes non-negative numbers in the query.
type floatsRequest struct {
	requests.NoRules
	V []float64 `json:"-" query:"v" minimum:"0"`
}

// The validator parses every number it checks against a bound or an
// integer type with big.Rat, at milliseconds each for an exponent like
// 1e-999999; it sees canonical text, so 2,000 of them answer at once.
func TestHugeExponents(t *testing.T) {
	s, calls := nodeServer()
	children := func(n string) string {
		items := strings.TrimSuffix(strings.Repeat(`{"retries":`+n+`},`, 2000), ",")
		return `{"children":[` + items + `]}`
	}

	// A number closer to 0 than every float64 is 1e-325 to the validator,
	// which is no integer.
	rec := doWithin(t, 5*time.Second, s, http.MethodPost, "/nodes", children("1e-999999"))
	requireError(t, rec, http.StatusBadRequest, "children.0.retries must be integer")

	// A number no float64 holds is past every bound to the validator.
	rec = doWithin(t, 5*time.Second, s, http.MethodPost, "/nodes", children("1e999999"))
	requireError(t, rec, http.StatusBadRequest, "retries must be <= 3")
	require.Zero(t, *calls)

	e := newEcho()
	var got *floatsRequest
	reg := api.New(e, api.Public())
	api.GET(reg.Group("/floats"), "", "list", func(ctx context.Context, req *floatsRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	floats := &server{e: e, reg: reg}

	values := strings.TrimSuffix(strings.Repeat("1e-999999,", 2000), ",")
	rec = doWithin(t, 5*time.Second, floats, http.MethodGet, "/floats?v="+values, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, got.V, 2000)
	require.Zero(t, got.V[0])
}

// exactRequest holds integers a float64 cannot hold exactly.
type exactRequest struct {
	requests.NoRules
	I int64  `json:"i"`
	U uint64 `json:"u"`
}

// Canonical number text never routes an integer through float64.
func TestExactIntegers(t *testing.T) {
	e := newEcho()
	var got *exactRequest
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/exact"), "", "create", func(ctx context.Context, body *exactRequest) (nodeResponse, error) {
		got = body
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/exact", `{"i":9007199254740993,"u":12345678901234567890}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, int64(9007199254740993), got.I)
	require.Equal(t, uint64(12345678901234567890), got.U)
}

// pageRequest embeds the pagination parameters through a pointer.
type pageRequest struct {
	*pagination.CursorRequest
	Name string `json:"-" query:"name"`
	Page *int   `json:"-" query:"page"`
}

// An embedded pointer carrying parameters is allocated even when none of
// them is sent, so the Validate promoted from it runs; a pointer parameter
// that is not sent stays nil.
func TestEmbeddedPointerParams(t *testing.T) {
	e := newEcho()
	var got *pageRequest
	reg := api.New(e, api.Public())
	api.GET(reg.Group("/pages"), "", "list", func(ctx context.Context, req *pageRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/pages?name=x", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, got.CursorRequest)
	// Zero but for the default limit Validate applied.
	require.Equal(t, pagination.CursorRequest{Limit: pagination.DEFAULT_LIMIT}, *got.CursorRequest)
	require.Equal(t, "x", got.Name)
	require.Nil(t, got.Page)

	rec = s.do(http.MethodGet, "/pages?limit=5&page=2", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 5, got.Limit)
	require.NotNil(t, got.Page)
	require.Equal(t, 2, *got.Page)
}

// plainPageRequest is a list the client can neither sort nor count.
type plainPageRequest struct {
	pagination.PageRequest
}

// A list on PageRequest ignores sort and include_count, which its request
// type does not declare, as it ignores any query key it does not declare.
func TestPageRequestIgnoresSortAndIncludeCount(t *testing.T) {
	e := newEcho()
	var got *plainPageRequest
	reg := api.New(e, api.Public())
	api.GET(reg.Group("/plain"), "", "list", func(ctx context.Context, req *plainPageRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/plain?limit=5&sort=-name&include_count=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, pagination.PageRequest{Limit: 5}, got.PageRequest)
}

// PromotedBase gives the requests that embed it by pointer their Validate,
// which reads its receiver.
type PromotedBase struct {
	Note string `json:"note"`
}

func (b *PromotedBase) Validate() error {
	if b.Note == "bad" {
		return ez.New(ez.EINVALID, "note is bad", nil)
	}
	return nil
}

type promotedRequest struct {
	*PromotedBase
	Name string `json:"name"`
}

// PromotedWrapper reaches PromotedBase through embedding.
type PromotedWrapper struct {
	*PromotedBase
}

type promotedByValueRequest struct {
	PromotedWrapper
	Name string `json:"name"`
}

type promotedByPointerRequest struct {
	*PromotedWrapper
	Name string `json:"name"`
}

// An embedded pointer struct is allocated before the body is decoded, at any
// embedding depth, so the Validate promoted from it runs on a body that sends
// none of its keys.
func TestEmbeddedPointerBody(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *promotedRequest
	api.POST(reg.Group("/notes"), "", "create", func(ctx context.Context, req *promotedRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	var byValue *promotedByValueRequest
	api.POST(reg.Group("/values"), "", "create", func(ctx context.Context, req *promotedByValueRequest) (nodeResponse, error) {
		byValue = req
		return nodeResponse{OK: true}, nil
	})
	var byPointer *promotedByPointerRequest
	api.POST(reg.Group("/pointers"), "", "create", func(ctx context.Context, req *promotedByPointerRequest) (nodeResponse, error) {
		byPointer = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/notes", `{"name":"a"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, got.PromotedBase)
	require.Equal(t, "a", got.Name)

	rec = s.do(http.MethodPost, "/notes", `{"name":"a","note":"bad"}`)
	requireError(t, rec, http.StatusBadRequest, "note is bad")

	rec = s.do(http.MethodPost, "/values", `{"name":"a"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, byValue.PromotedBase)

	rec = s.do(http.MethodPost, "/pointers", `{"name":"a"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, byPointer.PromotedWrapper)
	require.NotNil(t, byPointer.PromotedBase)

	rec = s.do(http.MethodPost, "/pointers", `{"note":"bad"}`)
	requireError(t, rec, http.StatusBadRequest, "note is bad")
}

func TestMultipartRemovesSpilledFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	spilled := func() []string {
		matches, err := filepath.Glob(filepath.Join(tmp, "multipart-*"))
		require.NoError(t, err)
		return matches
	}

	e := newEcho()
	// Middleware that replaces the request, as sentryecho does, so net/http
	// does not clean up the form parsed on the copy.
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			c.SetRequest(c.Request().WithContext(context.WithValue(c.Request().Context(), tenantKey{}, "t")))
			return next(c)
		}
	})
	var seen []string
	var size int64
	upload := func(ctx context.Context, body *fixture.UploadRequest) (nodeResponse, error) {
		seen = spilled()
		size = body.Manifest.Size
		return nodeResponse{OK: true}, nil
	}
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/runs"), "/:id/artifacts", "upload", upload, api.MaxBodyBytes(64<<20))
	reg.Ready()
	srv := httptest.NewServer(e)
	defer srv.Close()

	const fileSize = 33 << 20
	body, contentType := form(t, part{name: "category", value: "log"}, part{name: "manifest", value: strings.Repeat("a", fileSize), filename: "big.yaml"})
	res, err := http.Post(srv.URL+"/runs/"+fixture.KnownID.String()+"/artifacts", contentType, strings.NewReader(body))
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	err = res.Body.Close()
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, int64(fileSize), size)
	require.NotEmpty(t, seen, "the file did not spill to disk")
	require.Empty(t, spilled())
}

// rawRequest carries free-form JSON the handler reads itself.
type rawRequest struct {
	requests.NoRules
	Data json.RawMessage `json:"data"`
}

// A number no float64 holds still reaches a json.RawMessage field as the
// client wrote it, and is refused where a Go number would have to hold it.
func TestOutOfRangeNumbers(t *testing.T) {
	e := newEcho()
	var got string
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/raw"), "", "create", func(ctx context.Context, req *rawRequest) (nodeResponse, error) {
		got = string(req.Data)
		return nodeResponse{OK: true}, nil
	})
	api.POST(reg.Group("/any"), "", "create", func(ctx context.Context, req *freeForm) (nodeResponse, error) {
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/raw", `{"data":{"x":[1e999999,-1e400]}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, `{"x":[1e999999,-1e400]}`, got)

	rec = s.do(http.MethodPost, "/any", `{"data":1e999999}`)
	requireError(t, rec, http.StatusBadRequest, "body could not be decoded")
}

// amountRequest carries a json.Number, as a webhook amount does.
type amountRequest struct {
	requests.NoRules
	Amount json.Number `json:"amount" required:"true"`
}

type amountResponse struct {
	Amount json.Number `json:"amount"`
}

// TestJSONNumber: a json.Number is a JSON number both ways: the handler gets
// the client's digits exactly, the response passes the contract, and a
// string is refused.
func TestJSONNumber(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got json.Number
	api.POST(reg.Group("/amounts"), "", "create", func(ctx context.Context, req *amountRequest) (amountResponse, error) {
		got = req.Amount
		return amountResponse{Amount: req.Amount}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/amounts", `{"amount":12345678901234567890.10}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, json.Number("12345678901234567890.10"), got)

	contract := apitest.New(t, reg)
	req := httptest.NewRequest(http.MethodPost, "/amounts", strings.NewReader(`{"amount":12.50}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec = contract.Do(t, e, "amounts.create", req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"amount":12.50}`, rec.Body.String())

	rec = s.do(http.MethodPost, "/amounts", `{"amount":"`+sentinel+`"}`)
	requireError(t, rec, http.StatusBadRequest, "amount must be number")
}

// boundedRequest bounds a json.Number in the body and in the query, and a
// float64 in the body.
type boundedRequest struct {
	requests.NoRules
	Amount json.Number `json:"amount" multipleOf:"0.01" maximum:"100"`
	Ratio  float64     `json:"ratio" maximum:"1"`
	Query  json.Number `json:"-" query:"amount" multipleOf:"0.01" maximum:"100"`
}

// TestExactNumberBounds: the validator checks a number of up to 64
// significant digits on its exact value, whatever its length or exponent,
// so a bound and multipleOf hold for the value a json.Number field
// receives.
func TestExactNumberBounds(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *boundedRequest
	api.POST(reg.Group("/bounded"), "", "create", func(ctx context.Context, req *boundedRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	exact64 := "0.01" + strings.Repeat("0", 59) + "1"
	exact65 := "0.01" + strings.Repeat("0", 60) + "1"
	require.Len(t, exact64, 64)
	require.Len(t, exact65, 65)

	for _, amount := range []string{"0.01", "99.99", "1e2", "0.0100000000000000000000000000000000000000000000000000000000000000000000"} {
		rec := s.do(http.MethodPost, "/bounded", `{"amount":`+amount+`}`)
		require.Equal(t, http.StatusOK, rec.Code, amount+": "+rec.Body.String())
		require.Equal(t, json.Number(amount), got.Amount)

		rec = s.do(http.MethodPost, "/bounded?amount="+amount, "")
		require.Equal(t, http.StatusOK, rec.Code, amount+": "+rec.Body.String())
		require.Equal(t, json.Number(amount), got.Query)
	}

	for _, amount := range []string{"0.010000000000000001", exact64, exact65, "1.0000000000000000001e-2"} {
		rec := s.do(http.MethodPost, "/bounded", `{"amount":`+amount+`}`)
		requireError(t, rec, http.StatusBadRequest, "amount must be a multiple of 0.01")

		rec = s.do(http.MethodPost, "/bounded?amount="+amount, "")
		requireError(t, rec, http.StatusBadRequest, "amount must be a multiple of 0.01")
	}

	rec := s.do(http.MethodPost, "/bounded", `{"amount":100.01}`)
	requireError(t, rec, http.StatusBadRequest, "amount must be <= 100")
	rec = s.do(http.MethodPost, "/bounded?amount=100.01", "")
	requireError(t, rec, http.StatusBadRequest, "amount must be <= 100")

	rec = s.do(http.MethodPost, "/bounded", `{"ratio":1.0000000000000000001}`)
	requireError(t, rec, http.StatusBadRequest, "ratio must be <= 1")
	rec = s.do(http.MethodPost, "/bounded", `{"ratio":1}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// hugeBoundRequest bounds numbers that keep their exact value at 10^64 and
// at 1, and takes a big.Int in the query.
type hugeBoundRequest struct {
	requests.NoRules
	Num   json.Number `json:"num" maximum:"1e64"`
	Big   *big.Int    `json:"big" maximum:"1e64"`
	One   json.Number `json:"one" maximum:"1"`
	Least json.Number `json:"least" minimum:"0"`
	Query *big.Int    `json:"-" query:"n" maximum:"1e64"`
	Free  *big.Int    `json:"-" query:"free"`
}

// TestHugeNumberBounds: a bound holds for a number of any length and any
// exponent, which the validator once checked on its nearest float64, so
// 10^64+1 passed maximum 1e64.
func TestHugeNumberBounds(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *hugeBoundRequest
	api.POST(reg.Group("/huge"), "", "create", func(ctx context.Context, req *hugeBoundRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	tenTo64 := "1" + strings.Repeat("0", 64)
	over := []string{
		"1" + strings.Repeat("0", 63) + "1",
		tenTo64 + "1e-1",
		"1" + strings.Repeat("0", 15) + "1" + strings.Repeat("0", 48),
		"1" + strings.Repeat("0", 100) + "1",
		"1.0000000000000000000000000000000000000000000000000000000000000000000000001e64",
		"1e65",
	}
	for _, n := range over {
		rec := s.do(http.MethodPost, "/huge", `{"num":`+n+`}`)
		requireError(t, rec, http.StatusBadRequest, "num must be <= ")
		if !strings.Contains(n, "e") {
			rec = s.do(http.MethodPost, "/huge", `{"big":`+n+`}`)
			requireError(t, rec, http.StatusBadRequest, "big must be <= ")
		}
	}

	under := []string{
		tenTo64,
		"9" + strings.Repeat("9", 70) + "e-7",
		strings.Repeat("9", 64),
		"1" + strings.Repeat("0", 62) + "1",
		"0.99999999999999999999999999999999999999999999999999999999999999999999999999e64",
	}
	for _, n := range under {
		rec := s.do(http.MethodPost, "/huge", `{"num":`+n+`}`)
		require.Equal(t, http.StatusOK, rec.Code, n+": "+rec.Body.String())
		require.Equal(t, json.Number(n), got.Num)
		if !strings.ContainsAny(n, "e.") {
			rec = s.do(http.MethodPost, "/huge", `{"big":`+n+`}`)
			require.Equal(t, http.StatusOK, rec.Code, n+": "+rec.Body.String())
			require.Equal(t, n, got.Big.String())
		}
	}

	// An integer parameter takes at most 64 characters: past those it is
	// refused before big.Int parses it, which takes time in the square of
	// its length, so a million digits cost what a million letters do.
	rec := s.do(http.MethodPost, "/huge?n=-"+strings.Repeat("9", 63), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "-"+strings.Repeat("9", 63), got.Query.String())
	for _, n := range []string{strings.Repeat("9", 65), tenTo64, "%2B" + strings.Repeat("9", 64), "0" + strings.Repeat("9", 64)} {
		rec = s.do(http.MethodPost, "/huge?n="+n, "")
		requireError(t, rec, http.StatusBadRequest, "query n must be integer")
	}
	timed := func(n string) time.Duration {
		start := time.Now()
		rec := s.do(http.MethodPost, "/huge?free="+n, "")
		requireError(t, rec, http.StatusBadRequest, "query free must be integer")
		return time.Since(start)
	}
	letters := timed(strings.Repeat("x", 1_000_000))
	digits := timed(strings.Repeat("7", 1_000_000))
	require.Less(t, digits, 10*letters+100*time.Millisecond, "digits %v, letters %v", digits, letters)

	// An exponent rounds no number onto a bound or off it.
	for _, n := range []string{"1.0000000000000000001e0", "1" + strings.Repeat("0", 70) + "1e-71"} {
		rec = s.do(http.MethodPost, "/huge", `{"one":`+n+`}`)
		requireError(t, rec, http.StatusBadRequest, "one must be <= 1")
	}
	rec = s.do(http.MethodPost, "/huge", `{"one":0.99999999999999999999e0}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Nor does closeness to 0: a negative number is below 0 however small.
	rec = s.do(http.MethodPost, "/huge", `{"least":-1e-999999}`)
	requireError(t, rec, http.StatusBadRequest, "least must be >= 0")
	rec = s.do(http.MethodPost, "/huge", `{"least":1e-999999}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// A big.Int is an integer as written: a fraction is no integer however
	// many digits come before it.
	rec = s.do(http.MethodPost, "/huge", `{"big":`+strings.Repeat("1", 70)+`.5}`)
	requireError(t, rec, http.StatusBadRequest, "big must be integer")
}

type addressRequest struct {
	requests.NoRules
	IP        net.IP                 `json:"ip" required:"true"`
	MaybeIP   net.IP                 `json:"maybe_ip"`
	Addr      netip.Addr             `json:"addr" required:"true"`
	MaybeAddr netip.Addr             `json:"maybe_addr"`
	Prefix    netip.Prefix           `json:"prefix"`
	AddrPort  netip.AddrPort         `json:"addr_port"`
	Pointer   *net.IP                `json:"pointer"`
	List      []net.IP               `json:"list"`
	Optional  types.Optional[net.IP] `json:"optional"`
	ByName    map[string]net.IP      `json:"by_name"`
	Allowed   netip.Prefix           `json:"allowed" enum:",10.0.0.0/8"`
	Query     net.IP                 `json:"-" query:"ip"`
	QueryList []net.IP               `json:"-" query:"ips"`
	Header    netip.Addr             `json:"-" header:"X-Addr"`
}

// TestNetIP: an address field, required or not, takes both families and
// refuses "" and a bad address, which its text decoder would turn into no
// address or refuse after the validator; a prefix and an address with a
// port refuse "", even where an enum tag lists it. A net.IP refuses ""
// through a pointer, a slice, a types.Optional and a map value, and as an
// item of a comma-separated query list. An empty parameter is absent, so an
// optional one reaches the handler as the zero value.
func TestNetIP(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *addressRequest
	api.POST(reg.Group("/addresses"), "", "create", func(ctx context.Context, req *addressRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	raw, err := reg.Spec(api.V31)
	require.NoError(t, err)
	props := dig(t, decode(t, raw), "components", "schemas", "api_test.addressRequest", "properties")
	ip := map[string]any{"type": "string", "format": "ip"}
	nonEmpty := map[string]any{"type": "string", "minLength": 1.0}
	require.Equal(t, ip, dig(t, props, "ip"))
	require.Equal(t, ip, dig(t, props, "maybe_ip"))
	require.Equal(t, ip, dig(t, props, "addr"))
	require.Equal(t, ip, dig(t, props, "maybe_addr"))
	require.Equal(t, nonEmpty, dig(t, props, "prefix"))
	require.Equal(t, nonEmpty, dig(t, props, "addr_port"))
	require.Equal(t, map[string]any{"type": []any{"string", "null"}, "format": "ip"}, dig(t, props, "pointer"))
	require.Equal(t, map[string]any{"type": []any{"array", "null"}, "items": ip}, dig(t, props, "list"))
	require.Equal(t, map[string]any{"type": []any{"string", "null"}, "format": "ip"}, dig(t, props, "optional"))
	require.Equal(t, map[string]any{"type": []any{"object", "null"}, "additionalProperties": ip}, dig(t, props, "by_name"))
	params := dig(t, decode(t, raw), "paths", "/addresses", "post", "parameters").([]any)
	require.Len(t, params, 3)
	require.Equal(t, ip, dig(t, params[0], "schema"))
	require.Equal(t, map[string]any{"type": "array", "items": ip}, dig(t, params[1], "schema"))
	require.Equal(t, ip, dig(t, params[2], "schema"))

	body := func(extra string) string {
		return `{"ip":"192.0.2.1","addr":"192.0.2.1"` + extra + `}`
	}

	for _, value := range []string{"192.0.2.1", "2001:db8::1"} {
		rec := s.do(http.MethodPost, "/addresses", `{"ip":"`+value+`","maybe_ip":"`+value+`","addr":"`+value+`","maybe_addr":"`+value+`"}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		want := netip.MustParseAddr(value)
		require.True(t, net.ParseIP(value).Equal(got.IP), value)
		require.True(t, net.ParseIP(value).Equal(got.MaybeIP), value)
		require.Equal(t, want, got.Addr)
		require.Equal(t, want, got.MaybeAddr)
	}

	for _, value := range []string{"", sentinel} {
		rec := s.do(http.MethodPost, "/addresses", `{"ip":"`+value+`","addr":"192.0.2.1"}`)
		requireError(t, rec, http.StatusBadRequest, "ip must be a valid ip")
		rec = s.do(http.MethodPost, "/addresses", `{"ip":"192.0.2.1","addr":"`+value+`"}`)
		requireError(t, rec, http.StatusBadRequest, "addr must be a valid ip")
		rec = s.do(http.MethodPost, "/addresses", body(`,"maybe_ip":"`+value+`"`))
		requireError(t, rec, http.StatusBadRequest, "maybe_ip must be a valid ip")
		rec = s.do(http.MethodPost, "/addresses", body(`,"maybe_addr":"`+value+`"`))
		requireError(t, rec, http.StatusBadRequest, "maybe_addr must be a valid ip")
	}

	rec := s.do(http.MethodPost, "/addresses", body(`,"prefix":""`))
	requireError(t, rec, http.StatusBadRequest, "prefix must be at least 1 character")
	rec = s.do(http.MethodPost, "/addresses", body(`,"addr_port":""`))
	requireError(t, rec, http.StatusBadRequest, "addr_port must be at least 1 character")
	rec = s.do(http.MethodPost, "/addresses", body(`,"prefix":"2001:db8::/32","addr_port":"[2001:db8::1]:443"`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, netip.MustParsePrefix("2001:db8::/32"), got.Prefix)
	require.Equal(t, netip.MustParseAddrPort("[2001:db8::1]:443"), got.AddrPort)

	rec = s.do(http.MethodPost, "/addresses", body(`,"pointer":""`))
	requireError(t, rec, http.StatusBadRequest, "pointer must be a valid ip")
	rec = s.do(http.MethodPost, "/addresses", body(`,"list":["192.0.2.1",""]`))
	requireError(t, rec, http.StatusBadRequest, "list.1 must be a valid ip")
	rec = s.do(http.MethodPost, "/addresses", body(`,"optional":""`))
	requireError(t, rec, http.StatusBadRequest, "optional must be a valid ip")
	rec = s.do(http.MethodPost, "/addresses", body(`,"by_name":{"home":""}`))
	requireError(t, rec, http.StatusBadRequest, "by_name.* must be a valid ip")
	rec = s.do(http.MethodPost, "/addresses?ip="+sentinel, body(""))
	requireError(t, rec, http.StatusBadRequest, "query ip must be a valid ip")
	rec = s.do(http.MethodPost, "/addresses?ips=192.0.2.1,", body(""))
	requireError(t, rec, http.StatusBadRequest, "query ips.1 must be a valid ip")
	rec = s.do(http.MethodPost, "/addresses", body(`,"allowed":""`))
	requireError(t, rec, http.StatusBadRequest, "allowed must be at least 1 character")

	// An empty parameter is absent: an optional one is the zero value.
	req := httptest.NewRequest(http.MethodPost, "/addresses?ip=", strings.NewReader(body("")))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("X-Addr", "")
	rec = httptest.NewRecorder()
	s.e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Nil(t, got.Query)
	require.Equal(t, netip.Addr{}, got.Header)

	rec = s.do(http.MethodPost, "/addresses?ip=2001:db8::2&ips=192.0.2.1,2001:db8::1", body(`,"pointer":null,"list":["2001:db8::1"],"optional":null,"by_name":{"home":"192.0.2.2"},"allowed":"10.0.0.0/8"`), "X-Addr", "192.0.2.3")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, got.QueryList, 2)
	require.Equal(t, netip.MustParseAddr("192.0.2.3"), got.Header)
	require.Equal(t, netip.MustParsePrefix("10.0.0.0/8"), got.Allowed)
	require.Nil(t, got.Pointer)
	require.Len(t, got.List, 1)
	require.True(t, got.Optional.Set)
	require.True(t, got.Optional.Null)
	require.True(t, net.ParseIP("192.0.2.2").Equal(got.ByName["home"]))
	require.True(t, net.ParseIP("2001:db8::2").Equal(got.Query))

	// A zone passes the format: netip.Addr keeps it and net.IP's decoder
	// refuses it.
	rec = s.do(http.MethodPost, "/addresses", `{"ip":"192.0.2.1","addr":"fe80::1%eth0"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "eth0", got.Addr.Zone())
	rec = s.do(http.MethodPost, "/addresses", `{"ip":"fe80::1%eth0","addr":"192.0.2.1"}`)
	requireError(t, rec, http.StatusBadRequest, "body could not be decoded")
	rec = s.do(http.MethodPost, "/addresses?ip=fe80::1%25eth0", body(""))
	requireError(t, rec, http.StatusBadRequest, "query ip is invalid")
}

// optionalPrefixItems holds a list of optional prefixes.
type optionalPrefixItems struct {
	requests.NoRules
	A []types.Optional[netip.Prefix] `json:"a" minLength:"0"`
}

// optionalPrefixItemsTwo raises the items' minLength to 2.
type optionalPrefixItemsTwo struct {
	requests.NoRules
	A []types.Optional[netip.Prefix] `json:"a" minLength:"2"`
}

// TestOptionalPrefixItemsMinLength: minLength 0 on the items of a slice of
// types.Optional[netip.Prefix] fails registration, since {"a":[""]} would
// reach the handler as a set, zero prefix; minLength 2 keeps "" refused.
func TestOptionalPrefixItemsMinLength(t *testing.T) {
	reg := api.New(newEcho(), api.Public())
	msg := panicMessage(t, func() {
		api.POST[optionalPrefixItems, nodeResponse](reg.Group("/prefixes"), "", "create", stub)
	})
	require.Equal(t, `api: POST /prefixes (prefixes.create): openapi: api_test.optionalPrefixItems.A: minLength 0 is not supported on []types.Optional[net/netip.Prefix] in a request type: its decoder reads "" as the zero value without an error, and the schema's minLength 1 is what refuses it; drop the tag or set it to 1 or more`, msg)

	e := newEcho()
	reg = api.New(e, api.Public())
	var got *optionalPrefixItemsTwo
	api.POST(reg.Group("/prefixes"), "", "create", func(ctx context.Context, req *optionalPrefixItemsTwo) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/prefixes", `{"a":[""]}`)
	requireError(t, rec, http.StatusBadRequest, "a.0 must be at least 2 characters")
	rec = s.do(http.MethodPost, "/prefixes", `{"a":["10.0.0.0/8",null]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []types.Optional[netip.Prefix]{
		{Set: true, Value: netip.MustParsePrefix("10.0.0.0/8")},
		{Set: true, Null: true},
	}, got.A)
}

// addrPortForm is a multipart request with a list of addresses with ports
// and an address read from form values.
type addrPortForm struct {
	requests.NoRules
	File *multipart.FileHeader `json:"-" form:"file"`
	List []netip.AddrPort      `json:"list"`
	IP   net.IP                `json:"ip"`
}

// TestAddrPortFormList: an empty item of a comma-separated form value of
// netip.AddrPort is refused by its minLength 1, and net.IP's decoder refuses
// a zoned address in a form value.
func TestAddrPortFormList(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *addrPortForm
	api.POST(reg.Group("/forms"), "", "create", func(ctx context.Context, req *addrPortForm) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}
	post := func(parts ...part) *httptest.ResponseRecorder {
		body, contentType := form(t, parts...)
		return s.do(http.MethodPost, "/forms", body, echo.HeaderContentType, contentType)
	}

	rec := post(part{name: "list", value: "192.0.2.1:80,"})
	requireError(t, rec, http.StatusBadRequest, "list.1 must be at least 1 character")
	rec = post(part{name: "ip", value: "fe80::1%eth0"})
	requireError(t, rec, http.StatusBadRequest, "form values could not be decoded")

	rec = post(part{name: "list", value: "192.0.2.1:80,[2001:db8::1]:443"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:80"), netip.MustParseAddrPort("[2001:db8::1]:443")}, got.List)
}

type nullableInner struct {
	Name string `json:"name"`
}

// NullableEmbed is embedded with its fields promoted.
type NullableEmbed struct {
	Note string `json:"note"`
}

type nullableValueStruct struct {
	requests.NoRules
	Meta nullableInner `json:"meta" nullable:"true"`
}

type nullablePointerStruct struct {
	requests.NoRules
	Meta *nullableInner `json:"meta" nullable:"true"`
}

type nullableOptionalStruct struct {
	requests.NoRules
	Meta types.Optional[nullableInner] `json:"meta" nullable:"true"`
}

type nullableIgnoredStruct struct {
	requests.NoRules
	Meta nullableInner `json:"-" nullable:"true"`
}

type nullableIgnoredEmbed struct {
	requests.NoRules
	NullableEmbed `json:"-" nullable:"true"`
}

type nullableFormStruct struct {
	requests.NoRules
	File *multipart.FileHeader `json:"-" form:"file"`
	Meta nullableInner         `json:"-" form:"meta" nullable:"true"`
}

type nullableQueryStruct struct {
	requests.NoRules
	Meta nullableInner `json:"-" query:"meta" nullable:"true"`
}

type nullableOptionalResponse struct {
	Meta types.Optional[nullableInner] `json:"meta,omitzero" nullable:"true"`
}

type valueStruct struct {
	requests.NoRules
	Meta *nullableInner `json:"meta"`
}

type optionalStruct struct {
	requests.NoRules
	Meta types.Optional[nullableInner] `json:"meta"`
}

type optionalResponse struct {
	Meta types.Optional[nullableInner] `json:"meta,omitzero"`
}

type ignoredStruct struct {
	requests.NoRules
	Meta nullableInner `json:"-"`
}

type ignoredEmbed struct {
	requests.NoRules
	NullableEmbed `json:"-"`
}

type formStruct struct {
	requests.NoRules
	File *multipart.FileHeader `json:"-" form:"file"`
	Meta nullableInner         `json:"-" form:"meta"`
}

type queryStruct struct {
	requests.NoRules
	Meta nullableInner `json:"-" query:"meta"`
}

// nullableOptionalStrings tags types.Optional of types other than a struct
// nullable, which publishes a type list with null.
type nullableOptionalStrings struct {
	requests.NoRules
	Name  types.Optional[string]       `json:"name" nullable:"true"`
	Tags  types.Optional[[]string]     `json:"tags" nullable:"true"`
	Count types.Optional[int]          `json:"count" nullable:"true"`
	Net   types.Optional[netip.Prefix] `json:"net" nullable:"true"`
}

// TestNullableTagAdvice: a nullable tag on a struct field is refused with
// advice that fits the field, and following the advice registers and
// passes Ready, or leaves only the field's other problem. nullable:"true"
// on a types.Optional of anything but a struct stays allowed.
func TestNullableTagAdvice(t *testing.T) {
	refused := func(t *testing.T, register func(reg *api.Registry)) string {
		t.Helper()
		reg := api.New(newEcho(), api.Public())
		return panicMessage(t, func() { register(reg) })
	}
	ready := func(t *testing.T, register func(reg *api.Registry)) {
		t.Helper()
		reg := api.New(newEcho(), api.Public())
		register(reg)
		reg.Ready()
	}
	const prefix = `api: POST /meta (meta.create): openapi: `

	msg := refused(t, func(reg *api.Registry) {
		api.POST[nullableValueStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullableValueStruct.Meta: nullable tag is not supported on object references; in a request use *api_test.nullableInner, which accepts null unless it is required; to tell null from an absent key, or to send null in a response, use types.Optional[api_test.nullableInner], without the nullable tag`, msg)
	ready(t, func(reg *api.Registry) {
		api.POST[valueStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	ready(t, func(reg *api.Registry) {
		api.POST[optionalStruct, optionalResponse](reg.Group("/meta"), "", "create", stub)
	})

	msg = refused(t, func(reg *api.Registry) {
		api.POST[nullablePointerStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullablePointerStruct.Meta: nullable tag is not supported on object references; in a request *api_test.nullableInner already accepts null unless it is required, so drop the tag; to tell null from an absent key, or to send null in a response, use types.Optional[api_test.nullableInner], without the nullable tag`, msg)

	msg = refused(t, func(reg *api.Registry) {
		api.POST[nullableOptionalStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullableOptionalStruct.Meta: the nullable tag is not supported on a types.Optional of a struct, which accepts null already; drop the tag`, msg)
	msg = refused(t, func(reg *api.Registry) {
		api.POST[valueStruct, nullableOptionalResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Contains(t, msg, `api_test.nullableOptionalResponse.Meta: the nullable tag is not supported on a types.Optional of a struct, which accepts null already; drop the tag`)

	msg = refused(t, func(reg *api.Registry) {
		api.POST[nullableIgnoredStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullableIgnoredStruct.Meta: the nullable tag does not apply to a field that is not read from the body (json:"-"); drop the tag`, msg)
	ready(t, func(reg *api.Registry) {
		api.POST[ignoredStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})

	msg = refused(t, func(reg *api.Registry) {
		api.POST[nullableIgnoredEmbed, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullableIgnoredEmbed.NullableEmbed: the nullable tag does not apply to a field that is not read from the body (json:"-"); drop the tag`, msg)
	ready(t, func(reg *api.Registry) {
		api.POST[ignoredEmbed, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})

	// A struct form or query field is refused for its type once the tag is
	// dropped.
	msg = refused(t, func(reg *api.Registry) {
		api.POST[nullableFormStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullableFormStruct.Meta: the nullable tag does not apply to a field that is not read from the body (json:"-"); drop the tag`, msg)
	msg = refused(t, func(reg *api.Registry) {
		api.POST[formStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, `api: POST /meta (meta.create): form:"meta" field Meta must be *multipart.FileHeader or []*multipart.FileHeader`, msg)

	msg = refused(t, func(reg *api.Registry) {
		api.POST[nullableQueryStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Equal(t, prefix+`api_test.nullableQueryStruct.Meta: the nullable tag does not apply to a field that is not read from the body (json:"-"); drop the tag`, msg)
	msg = refused(t, func(reg *api.Registry) {
		api.POST[queryStruct, nodeResponse](reg.Group("/meta"), "", "create", stub)
	})
	require.Contains(t, msg, `struct query parameters are not supported`)

	e := newEcho()
	reg := api.New(e, api.Public())
	api.POST[nullableOptionalStrings, nodeResponse](reg.Group("/strings"), "", "create", stub)
	reg.Ready()
	s := &server{e: e, reg: reg}
	rec := s.do(http.MethodPost, "/strings", `{"name":null,"tags":null,"count":null,"net":null}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

type fixedArrayRequest struct {
	requests.NoRules
	Codes [3]int `json:"codes" required:"true" minimum:"1"`
}

type embeddedPaging struct {
	Ratio float64 `json:"-" query:"ratio" exclusiveMinimum:"1"`
}

type embeddedPagingRequest struct {
	requests.NoRules
	embeddedPaging
}

// A null where a fixed-size array is declared is refused: encoding/json
// would leave the array at its zero value, which the items' bound never saw.
func TestNullFixedArray(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/codes"), "", "create", func(ctx context.Context, req *fixedArrayRequest) (nodeResponse, error) {
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/codes", `{"codes":[1,2,3]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = s.do(http.MethodPost, "/codes", `{"codes":null}`)
	requireError(t, rec, http.StatusBadRequest, "codes must be array")

	rec = s.do(http.MethodPost, "/codes", `{"codes":[0,1,1]}`)
	requireError(t, rec, http.StatusBadRequest, "codes.0 must be >= 1")
}

// The parameters of an unexported struct embedded by value are linted as the
// request type's own.
func TestEmbeddedParamsAreLinted(t *testing.T) {
	reg := api.New(newEcho(), api.Public())
	msg := panicMessage(t, func() {
		api.GET(reg.Group("/pages"), "", "list", func(ctx context.Context, req *embeddedPagingRequest) (nodeResponse, error) {
			return nodeResponse{OK: true}, nil
		})
	})
	require.Equal(t, "api: GET /pages (pages.list): openapi: api_test.embeddedPaging.Ratio: exclusiveMinimum is not supported on float64 in a request type: the schema checks the number as the client wrote it, and the float can round it onto the bound; use an inclusive bound, a json.Number field, or a check in Validate()", msg)
}

type bigRequest struct {
	requests.NoRules
}

type bigResponse struct {
	N     big.Int                 `json:"n"`
	Maybe types.Optional[big.Int] `json:"maybe"`
	List  []big.Int               `json:"list"`
}

// A response returned by value is marshalled through a pointer, so a field
// whose marshaler has a pointer receiver is sent as the document says, an
// integer, not as the object encoding/json makes of an unaddressable one.
func TestResponseByValueIsAddressable(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	api.GET(reg.Group("/big"), "", "get", func(ctx context.Context, req *bigRequest) (bigResponse, error) {
		return bigResponse{N: *big.NewInt(42), Maybe: types.Some(*big.NewInt(7)), List: []big.Int{*big.NewInt(1)}}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/big", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"n":42,"maybe":7,"list":[1]}`, rec.Body.String())
	apitest.New(t, reg).AssertResponse(t, "big.get", http.StatusOK, rec.Body.Bytes())
}

// TenantBase is reached through an unexported struct embedded by value.
type TenantBase struct {
	Tenant string `json:"-" header:"x-tenant"`
}

func (b *TenantBase) Validate() error {
	if b.Tenant == "bad" {
		return ez.New(ez.EINVALID, "tenant is bad", nil)
	}
	return nil
}

type tenantHolder struct {
	*TenantBase
}

type tenantRequest struct {
	tenantHolder
	Name string `json:"name"`
}

// An exported embedded pointer inside an unexported struct embedded by value
// is allocated like any other, so the Validate promoted through it runs when
// none of its parameters is sent.
func TestEmbeddedPointerThroughUnexportedValue(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *tenantRequest
	api.POST(reg.Group("/tenants"), "", "create", func(ctx context.Context, req *tenantRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/tenants", `{"name":"a"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, got.TenantBase)

	rec = s.do(http.MethodPost, "/tenants", `{"name":"a"}`, "X-Tenant", "bad")
	requireError(t, rec, http.StatusBadRequest, "tenant is bad")
}

type tagsRequest struct {
	requests.NoRules
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
}

type createOrderRequest struct {
	requests.NoRules
	Lines []struct {
		Qty int `json:"qty" required:"true" minimum:"1"`
	} `json:"lines"`
}

type updateOrderRequest struct {
	requests.NoRules
	Lines []struct {
		Qty int `json:"qty" required:"true" minimum:"1"`
	} `json:"lines"`
}

// An anonymous struct used by a second operation is validated against its
// own component, not against the one another anonymous struct was given
// first under the same hint.
func TestAnonymousStructIsValidated(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	ok := func(ctx context.Context) (nodeResponse, error) {
		return nodeResponse{OK: true}, nil
	}
	api.POST(reg.Group("/tags"), "", "create", func(ctx context.Context, req *tagsRequest) (nodeResponse, error) { return ok(ctx) })
	api.POST(reg.Group("/orders"), "", "create", func(ctx context.Context, req *createOrderRequest) (nodeResponse, error) { return ok(ctx) })
	api.PATCH(reg.Group("/orders"), "", "update", func(ctx context.Context, req *updateOrderRequest) (nodeResponse, error) { return ok(ctx) })
	reg.Ready()
	s := &server{e: e, reg: reg}

	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		rec := s.do(method, "/orders", `{"lines":[{"qty":-5}]}`)
		requireError(t, rec, http.StatusBadRequest, "lines.0.qty must be >= 1")

		rec = s.do(method, "/orders", `{"lines":[{}]}`)
		requireError(t, rec, http.StatusBadRequest, "lines.0.qty is required")

		rec = s.do(method, "/orders", `{"lines":[{"qty":2}]}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
}

// lowerSlug decodes itself with UnmarshalJSON only: it trims the text and
// refuses upper case.
type lowerSlug string

func (s *lowerSlug) UnmarshalJSON(data []byte) error {
	var text string
	err := json.Unmarshal(data, &text)
	if err != nil {
		return ez.New(ez.EINVALID, "slug is not a string", err)
	}
	text = strings.TrimSpace(text)
	if text != strings.ToLower(text) {
		return ez.New(ez.EINVALID, "slug has upper case", nil)
	}
	*s = lowerSlug(text)
	return nil
}

// evenCount decodes itself with UnmarshalJSON only: it refuses odd numbers.
type evenCount int

func (n *evenCount) UnmarshalJSON(data []byte) error {
	var value int
	err := json.Unmarshal(data, &value)
	if err != nil {
		return ez.New(ez.EINVALID, "count is not a number", err)
	}
	if value%2 != 0 {
		return ez.New(ez.EINVALID, "count is odd", nil)
	}
	*n = evenCount(value)
	return nil
}

type jsonDecodedParamsRequest struct {
	requests.NoRules
	ID    lowerSlug   `json:"-" path:"id"`
	Slug  *lowerSlug  `json:"-" query:"slug"`
	Slugs []lowerSlug `json:"-" query:"slugs"`
	Count evenCount   `json:"-" query:"count"`
	Body  lowerSlug   `json:"body"`
}

// A parameter whose type has only a JSON decoder is decoded by it, as the
// same type is in a body: its refusal is a 400 and its normalisation
// reaches the handler.
func TestParamsUseJSONDecoder(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *jsonDecodedParamsRequest
	api.POST(reg.Group("/slugs"), "/:id", "create", func(ctx context.Context, req *jsonDecodedParamsRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/slugs/abc?slug=%20x%20&slugs=a,b&count=%2B4", `{"body":"ok"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, lowerSlug("abc"), got.ID)
	require.Equal(t, lowerSlug("x"), *got.Slug)
	require.Equal(t, []lowerSlug{"a", "b"}, got.Slugs)
	require.Equal(t, evenCount(4), got.Count)

	rec = s.do(http.MethodPost, "/slugs/ABC", `{"body":"ok"}`)
	requireError(t, rec, http.StatusBadRequest, "path id is invalid")

	rec = s.do(http.MethodPost, "/slugs/abc?slug=ABC", `{"body":"ok"}`)
	requireError(t, rec, http.StatusBadRequest, "query slug is invalid")

	rec = s.do(http.MethodPost, "/slugs/abc?slugs=a,B", `{"body":"ok"}`)
	requireError(t, rec, http.StatusBadRequest, "query slugs is invalid")

	rec = s.do(http.MethodPost, "/slugs/abc?count=3", `{"body":"ok"}`)
	requireError(t, rec, http.StatusBadRequest, "query count is invalid")

	// In the body the decoder's ez error reaches the client.
	rec = s.do(http.MethodPost, "/slugs/abc", `{"body":"NO"}`)
	requireError(t, rec, http.StatusBadRequest, "slug has upper case")
}

// decoderRefusal is what the phone decoders below return for text: nil for
// "ok", an ez ENOTFOUND for "missing", an ez EINTERNAL for "internal", an
// ez.Wrap of a plain error for "wrapped", a plain error for "plain", and
// otherwise an ez EINVALID written for the client that names the value and
// carries it as data.
func decoderRefusal(text string) error {
	switch text {
	case "ok":
		return nil
	case "missing":
		return ez.New(ez.ENOTFOUND, "missing is not a known phone number", nil)
	case "internal":
		return ez.New(ez.EINTERNAL, "lookup table missing", nil)
	case "wrapped":
		return ez.Wrap(errors.New("unknown value"))
	case "plain":
		return errors.New("unknown value")
	}
	return ez.New(ez.EINVALID, text+" is not a valid phone number", nil).AddData("value", text)
}

// jsonPhone decodes itself with UnmarshalJSON only.
type jsonPhone string

func (p *jsonPhone) UnmarshalJSON(data []byte) error {
	var text string
	err := json.Unmarshal(data, &text)
	if err != nil {
		return ez.New(ez.EINVALID, "phone is not a string", err)
	}
	err = decoderRefusal(text)
	if err != nil {
		return err
	}
	*p = jsonPhone(text)
	return nil
}

// textPhone decodes itself with UnmarshalText only.
type textPhone string

func (p *textPhone) UnmarshalText(text []byte) error {
	err := decoderRefusal(string(text))
	if err != nil {
		return err
	}
	*p = textPhone(text)
	return nil
}

type phoneRequest struct {
	requests.NoRules
	JSON         jsonPhone                 `json:"json"`
	Text         textPhone                 `json:"text"`
	OptionalJSON types.Optional[jsonPhone] `json:"optional_json"`
	OptionalText types.Optional[textPhone] `json:"optional_text"`
}

type phoneForm struct {
	requests.NoRules
	File *multipart.FileHeader `json:"-" form:"file"`
	JSON jsonPhone             `json:"json"`
	Text textPhone             `json:"text"`
}

// TestDecoderErrors: when a field's own decoder refuses a body or form value
// with an ez error that is not EINTERNAL, the client gets its code, message
// and status and the app's error handler its data, also under
// types.Optional. Any other decoder error is the generic 400, which does not
// echo it, except a plain error under types.Optional, which answers
// Optional's own message.
func TestDecoderErrors(t *testing.T) {
	e := newEcho()
	var seen error
	answer := rest.ErrorHandler()
	e.HTTPErrorHandler = func(c *echo.Context, err error) {
		seen = err
		answer(c, err)
	}
	reg := api.New(e, api.Public())
	api.POST[phoneRequest, nodeResponse](reg.Group("/phones"), "", "create", stub)
	api.POST[phoneForm, nodeResponse](reg.Group("/forms"), "", "create", stub)
	reg.Ready()
	s := &server{e: e, reg: reg}
	post := func(target, name, value string) *httptest.ResponseRecorder {
		if target == "/phones" {
			body, err := json.Marshal(map[string]string{name: value})
			require.NoError(t, err)
			return s.do(http.MethodPost, target, string(body))
		}
		body, contentType := form(t, part{name: name, value: value})
		return s.do(http.MethodPost, target, body, echo.HeaderContentType, contentType)
	}

	generic := map[string]string{
		"/phones": "body could not be decoded",
		"/forms":  "form values could not be decoded",
	}
	fields := map[string][]string{
		"/phones": {"json", "text", "optional_json", "optional_text"},
		"/forms":  {"json", "text"},
	}
	for _, target := range []string{"/phones", "/forms"} {
		for _, name := range fields[target] {
			where := target + " " + name
			rec := post(target, name, "ok")
			require.Equal(t, http.StatusOK, rec.Code, where+": "+rec.Body.String())

			rec = post(target, name, "+5212")
			resp := requireError(t, rec, http.StatusBadRequest, "")
			require.Equal(t, "+5212 is not a valid phone number", resp.Error.Message, where)
			// The outermost error the handler saw is the app's, with its own
			// data: a generic wrapper around it would fail here.
			outer, ok := seen.(*ez.Error)
			require.True(t, ok, where)
			require.Equal(t, ez.EINVALID, outer.Code, where)
			require.Equal(t, "+5212 is not a valid phone number", outer.Message, where)
			require.Equal(t, "+5212", outer.Data["value"], where)

			rec = post(target, name, "missing")
			require.Equal(t, http.StatusNotFound, rec.Code, where+": "+rec.Body.String())
			var notFound handler.ErrorResponse
			err := json.Unmarshal(rec.Body.Bytes(), &notFound)
			require.NoError(t, err)
			require.Equal(t, ez.ENOTFOUND, notFound.Error.Code, where)
			require.Equal(t, "missing is not a known phone number", notFound.Error.Message, where)

			for _, value := range []string{"wrapped", "internal"} {
				rec = post(target, name, value)
				resp = requireError(t, rec, http.StatusBadRequest, "")
				require.Equal(t, generic[target], resp.Error.Message, where+" "+value)
			}

			// A plain error under types.Optional answers Optional's message.
			want := generic[target]
			if strings.HasPrefix(name, "optional_") {
				want = "value could not be decoded"
			}
			rec = post(target, name, "plain")
			resp = requireError(t, rec, http.StatusBadRequest, "")
			require.Equal(t, want, resp.Error.Message, where+" plain")
		}
	}
}

// shortRatio decodes itself with UnmarshalJSON only and keeps the text it
// was handed.
type shortRatio float32

var shortRatioText string

func (r *shortRatio) UnmarshalJSON(data []byte) error {
	shortRatioText = string(data)
	var value float32
	err := json.Unmarshal(data, &value)
	if err != nil {
		return ez.New(ez.EINVALID, "ratio is not a number", err)
	}
	*r = shortRatio(value)
	return nil
}

type ratioRequest struct {
	requests.NoRules
	Ratio shortRatio `json:"-" query:"ratio"`
}

// A float parameter type with a JSON decoder is handed the client's own
// text, as a body would hand it over, not the digits of the float it rounds
// to.
func TestFloatParamKeepsClientText(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *ratioRequest
	api.GET(reg.Group("/ratios"), "", "get", func(ctx context.Context, req *ratioRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodGet, "/ratios?ratio=0.1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "0.1", shortRatioText)
	require.Equal(t, shortRatio(0.1), got.Ratio)

	rec = s.do(http.MethodGet, "/ratios?ratio=1.50", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "1.50", shortRatioText)
}

// codeList is a slice with a JSON decoder of its own and no text decoder.
type codeList []string

func (c *codeList) UnmarshalJSON(data []byte) error {
	var items []string
	err := json.Unmarshal(data, &items)
	if err != nil {
		return ez.New(ez.EINVALID, "codes are not a list", err)
	}
	*c = items
	return nil
}

type codeListRequest struct {
	requests.NoRules
	Codes codeList `json:"-" query:"codes"`
}

// A slice parameter type with its own UnmarshalJSON is refused: its items
// would be set one by one without that decoder running.
func TestSliceParamWithJSONDecoderIsRefused(t *testing.T) {
	reg := api.New(newEcho(), api.Public())
	msg := panicMessage(t, func() {
		api.GET(reg.Group("/codes"), "", "list", func(ctx context.Context, req *codeListRequest) (nodeResponse, error) {
			return nodeResponse{OK: true}, nil
		})
	})
	require.Equal(t, "api: GET /codes (codes.list): query parameter codes: type api_test.codeList is a slice with its own UnmarshalJSON, which a parameter's items would not go through (give it an UnmarshalText, or use a plain slice)", msg)
}

// unitRatio is a float with only a JSON decoder: the registry publishes and
// validates it as a number, and the decoder rounds what it reads.
type unitRatio float64

func (r *unitRatio) UnmarshalJSON(data []byte) error {
	var value float64
	err := json.Unmarshal(data, &value)
	if err != nil {
		return ez.New(ez.EINVALID, "ratio is not a number", err)
	}
	*r = unitRatio(value)
	return nil
}

type ownFloatBody struct {
	requests.NoRules
	R unitRatio `json:"r" required:"true" exclusiveMinimum:"0"`
}

type ownFloatQuery struct {
	requests.NoRules
	R unitRatio `json:"-" query:"r" required:"true" exclusiveMinimum:"0"`
}

type ownFloatPath struct {
	requests.NoRules
	R unitRatio `json:"-" path:"r" exclusiveMaximum:"1"`
}

type ownFloatForm struct {
	requests.NoRules
	R    *unitRatio            `json:"r" exclusiveMaximum:"1"`
	File *multipart.FileHeader `json:"-" form:"file"`
}

type ownFloatItems struct {
	requests.NoRules
	R []unitRatio `json:"r" exclusiveMinimum:"0"`
}

// ownFloatInclusive bounds the float inclusively, which holds through the
// rounding.
type ownFloatInclusive struct {
	requests.NoRules
	R unitRatio `json:"r" required:"true" minimum:"0" maximum:"1"`
}

// numberExclusive bounds a json.Number exclusively, which keeps the
// client's digits.
type numberExclusive struct {
	requests.NoRules
	N json.Number `json:"n" required:"true" exclusiveMinimum:"0"`
	Q json.Number `json:"-" query:"q" exclusiveMinimum:"0"`
}

// TestOwnFloatExclusiveBoundIsRefused: a float type with only an
// UnmarshalJSON is published and validated as a number and decoded into a
// float, which turns 1e-400 into 0, past exclusiveMinimum 0, so registration
// refuses an exclusive bound on it as on a float64: in a body, a query or
// path parameter, a form value and on items. An inclusive bound stays, and
// a json.Number keeps its exclusive bound and the client's digits.
func TestOwnFloatExclusiveBoundIsRefused(t *testing.T) {
	handle := func(ctx context.Context, req requests.Body) (nodeResponse, error) {
		return nodeResponse{OK: true}, nil
	}
	advice := "the schema checks the number as the client wrote it, and the float can round it onto the bound; use an inclusive bound, a json.Number field, or a check in Validate()"
	cases := []struct {
		register func(g *api.Group)
		want     string
	}{
		{func(g *api.Group) {
			api.POST(g, "", "create", func(ctx context.Context, req *ownFloatBody) (nodeResponse, error) { return handle(ctx, req) })
		}, "api: POST /ratios (ratios.create): openapi: api_test.ownFloatBody.R: exclusiveMinimum is not supported on api_test.unitRatio in a request type: " + advice},
		{func(g *api.Group) {
			api.GET(g, "", "list", func(ctx context.Context, req *ownFloatQuery) (nodeResponse, error) { return handle(ctx, req) })
		}, "api: GET /ratios (ratios.list): openapi: api_test.ownFloatQuery.R: exclusiveMinimum is not supported on api_test.unitRatio in a request type: " + advice},
		{func(g *api.Group) {
			api.GET(g, "/:r", "get", func(ctx context.Context, req *ownFloatPath) (nodeResponse, error) { return handle(ctx, req) })
		}, "api: GET /ratios/:r (ratios.get): openapi: api_test.ownFloatPath.R: exclusiveMaximum is not supported on api_test.unitRatio in a request type: " + advice},
		{func(g *api.Group) {
			api.POST(g, "", "upload", func(ctx context.Context, req *ownFloatForm) (nodeResponse, error) { return handle(ctx, req) })
		}, "api: POST /ratios (ratios.upload): openapi: api_test.ownFloatForm.R: exclusiveMaximum is not supported on *api_test.unitRatio in a request type: " + advice},
		{func(g *api.Group) {
			api.POST(g, "", "create", func(ctx context.Context, req *ownFloatItems) (nodeResponse, error) { return handle(ctx, req) })
		}, "api: POST /ratios (ratios.create): openapi: api_test.ownFloatItems.R: exclusiveMinimum is not supported on []api_test.unitRatio in a request type: " + advice},
	}
	for _, c := range cases {
		reg := api.New(newEcho(), api.Public())
		msg := panicMessage(t, func() {
			c.register(reg.Group("/ratios"))
		})
		require.Equal(t, c.want, msg)
	}

	e := newEcho()
	reg := api.New(e, api.Public())
	var ratio unitRatio
	api.POST(reg.Group("/ratios"), "", "create", func(ctx context.Context, req *ownFloatInclusive) (nodeResponse, error) {
		ratio = req.R
		return nodeResponse{OK: true}, nil
	})
	var number *numberExclusive
	api.POST(reg.Group("/numbers"), "", "create", func(ctx context.Context, req *numberExclusive) (nodeResponse, error) {
		number = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/ratios", `{"r":1e-400}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, unitRatio(0), ratio)
	rec = s.do(http.MethodPost, "/ratios", `{"r":-1e-400}`)
	requireError(t, rec, http.StatusBadRequest, "r must be >= 0")

	rec = s.do(http.MethodPost, "/numbers?q=1e-400", `{"n":1e-400}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, json.Number("1e-400"), number.N)
	require.Equal(t, json.Number("1e-400"), number.Q)
	rec = s.do(http.MethodPost, "/numbers?q=0", `{"n":0e-400}`)
	resp := requireError(t, rec, http.StatusBadRequest, "query q must be > 0; n must be > 0")
	require.Equal(t, "query q must be > 0; n must be > 0", resp.Error.Message)
}

// multipleOfRequest checks multipleOf on the numbers of the body and the
// query, and leaves one number unchecked.
type multipleOfRequest struct {
	requests.NoRules
	Num   json.Number `json:"num" multipleOf:"1000000000"`
	Big   *big.Int    `json:"big" multipleOf:"1000000000"`
	Value big.Int     `json:"value" multipleOf:"1000000000"`
	Float float64     `json:"float" multipleOf:"1000000000"`
	Free  json.Number `json:"free"`
	Query json.Number `json:"-" query:"num" multipleOf:"1000000000"`
}

type multipleOfForm struct {
	requests.NoRules
	Num  json.Number           `json:"num" multipleOf:"1000000000"`
	File *multipart.FileHeader `json:"-" form:"file"`
}

// TestMultipleOfPastTheExactDigits: a number of more than 64 significant
// digits under multipleOf is refused as one that cannot be checked, in a
// body, a query parameter and a form value, where from 74 significant digits
// its first 64 digits and a 5 once passed multipleOf 10^9 whatever its
// remaining digits. A number of at most 64 significant digits, trailing
// zeros not counted, is checked exactly, and a number under no multipleOf
// passes at any length.
func TestMultipleOfPastTheExactDigits(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	var got *multipleOfRequest
	api.POST(reg.Group("/multiples"), "", "create", func(ctx context.Context, req *multipleOfRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	var form *multipleOfForm
	api.POST(reg.Group("/forms"), "", "upload", func(ctx context.Context, req *multipleOfForm) (nodeResponse, error) {
		form = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}
	sendForm := func(value string) *httptest.ResponseRecorder {
		body, contentType := formBody(t, value)
		return s.do(http.MethodPost, "/forms", body, echo.HeaderContentType, contentType)
	}

	digits64 := "1234567890123456789012345678901234567890123456789012345678901234"
	multiple73 := digits64 + "000000000"
	notMultiple73 := "1234567890123456789012345678901234567890123456789012345678901234567890123"
	notMultiple76 := "1234567890123456789012345678901234567890123456789012345678901234567890123457"

	for _, field := range []string{"num", "big", "value", "float"} {
		rec := s.do(http.MethodPost, "/multiples", `{"`+field+`":`+multiple73+`}`)
		require.Equal(t, http.StatusOK, rec.Code, field+": "+rec.Body.String())

		rec = s.do(http.MethodPost, "/multiples", `{"`+field+`":`+digits64+`}`)
		requireError(t, rec, http.StatusBadRequest, field+" must be a multiple of 1000000000")

		for _, number := range []string{notMultiple73, notMultiple76} {
			rec = s.do(http.MethodPost, "/multiples", `{"`+field+`":`+number+`}`)
			resp := requireError(t, rec, http.StatusBadRequest, "")
			require.Equal(t, field+" has too many digits to be checked as a multiple of 1000000000", resp.Error.Message)
		}
	}
	rec := s.do(http.MethodPost, "/multiples", `{"num":`+multiple73+`,"big":`+multiple73+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, json.Number(multiple73), got.Num)
	require.Equal(t, multiple73, got.Big.String())

	rec = s.do(http.MethodPost, "/multiples", `{"free":`+notMultiple76+`}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, json.Number(notMultiple76), got.Free)

	rec = s.do(http.MethodPost, "/multiples?num="+multiple73, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, json.Number(multiple73), got.Query)
	rec = s.do(http.MethodPost, "/multiples?num="+digits64, "")
	requireError(t, rec, http.StatusBadRequest, "query num must be a multiple of 1000000000")
	rec = s.do(http.MethodPost, "/multiples?num="+notMultiple73, "")
	requireError(t, rec, http.StatusBadRequest, "query num has too many digits to be checked as a multiple of 1000000000")

	rec = sendForm(multiple73)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, json.Number(multiple73), form.Num)
	rec = sendForm(digits64)
	requireError(t, rec, http.StatusBadRequest, "num must be a multiple of 1000000000")
	rec = sendForm(notMultiple76)
	requireError(t, rec, http.StatusBadRequest, "num has too many digits to be checked as a multiple of 1000000000")
}

// multipleOfSiblings has numbers under multipleOf side by side.
type multipleOfSiblings struct {
	requests.NoRules
	Small json.Number   `json:"small" multipleOf:"0.5"`
	Opt   json.Number   `json:"opt" multipleOf:"1000000000"`
	Items []json.Number `json:"items" multipleOf:"1000000000"`
}

// TestTooManyDigitsKeepsOtherFields: a number refused as too long to be
// checked hides the multipleOf failure of no other field or item.
func TestTooManyDigitsKeepsOtherFields(t *testing.T) {
	e := newEcho()
	reg := api.New(e, api.Public())
	api.POST(reg.Group("/multiples"), "", "create", func(ctx context.Context, req *multipleOfSiblings) (nodeResponse, error) {
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}
	long := "1" + strings.Repeat("2", 64) + "000000001"

	rec := s.do(http.MethodPost, "/multiples", `{"opt":`+long+`,"small":0.3}`)
	resp := requireError(t, rec, http.StatusBadRequest, "")
	require.Equal(t, "opt has too many digits to be checked as a multiple of 1000000000; small must be a multiple of 0.5", resp.Error.Message)

	rec = s.do(http.MethodPost, "/multiples", `{"items":[`+long+`,1]}`)
	resp = requireError(t, rec, http.StatusBadRequest, "")
	require.Equal(t, "items.0 has too many digits to be checked as a multiple of 1000000000; items.1 must be a multiple of 1000000000", resp.Error.Message)
}

// formBody encodes a form with the value num.
func formBody(t *testing.T, num string) (string, string) {
	t.Helper()
	return form(t, part{name: "num", value: num})
}

type unixTimeRequest struct {
	requests.NoRules
	At time.Time `json:"at,format:unix"`
}

type hexBytesRequest struct {
	requests.NoRules
	B []byte `json:"b,omitempty,format:hex"`
}

type secondsRequest struct {
	requests.NoRules
	D time.Duration `json:"d,format:sec"`
}

type unixTimeResponse struct {
	At time.Time `json:"at,format:unix"`
}

// tagOptionsRequest keeps the format struct tag, which is the OpenAPI
// format, and a json option encoding/json ignores on every toolchain.
type tagOptionsRequest struct {
	requests.NoRules
	ID   string `json:"id,omitempty" format:"uuid"`
	Note string `json:"note,foo"`
	Bare string `json:"bare,format:"`
}

// TestJSONFormatOptionIsRefused: a json format: option, which encoding/json
// ignores on Go 1.26 and on Go 1.27 refuses for every value of the struct,
// so that every request was a 400 and every response a 500, fails
// registration on a request type and a response type on every toolchain.
// The format struct tag, other unknown json options and a format: with no
// value, which encoding/json accepts on both, still register.
func TestJSONFormatOptionIsRefused(t *testing.T) {
	advice := "encoding/json reads it differently or not at all depending on the Go version (Go 1.26 ignores it, Go 1.27 refuses every value of the struct wherever it reads the struct's tags, also through a conversion in the type's own UnmarshalJSON or MarshalJSON); drop it, and give the field a type that reads and writes the form you want"
	cases := []struct {
		register func(g *api.Group)
		want     string
	}{
		{func(g *api.Group) {
			api.POST(g, "", "create", func(ctx context.Context, req *unixTimeRequest) (nodeResponse, error) { return nodeResponse{}, nil })
		}, "api: POST /tags (tags.create): openapi: api_test.unixTimeRequest.At: the json option format:unix is not supported: " + advice},
		{func(g *api.Group) {
			api.POST(g, "", "create", func(ctx context.Context, req *hexBytesRequest) (nodeResponse, error) { return nodeResponse{}, nil })
		}, "api: POST /tags (tags.create): openapi: api_test.hexBytesRequest.B: the json option format:hex is not supported: " + advice},
		{func(g *api.Group) {
			api.POST(g, "", "create", func(ctx context.Context, req *secondsRequest) (nodeResponse, error) { return nodeResponse{}, nil })
		}, "api: POST /tags (tags.create): openapi: api_test.secondsRequest.D: the json option format:sec is not supported: " + advice},
		{func(g *api.Group) {
			api.POST(g, "", "create", func(ctx context.Context, req *whoRequest) (unixTimeResponse, error) { return unixTimeResponse{}, nil })
		}, "api: POST /tags (tags.create): openapi: api_test.unixTimeResponse.At: the json option format:unix is not supported: " + advice},
	}
	for _, c := range cases {
		reg := api.New(newEcho(), api.Public())
		msg := panicMessage(t, func() {
			c.register(reg.Group("/tags"))
		})
		require.Equal(t, c.want, msg)
	}

	e := newEcho()
	reg := api.New(e, api.Public())
	var got *tagOptionsRequest
	api.POST(reg.Group("/tags"), "", "create", func(ctx context.Context, req *tagOptionsRequest) (nodeResponse, error) {
		got = req
		return nodeResponse{OK: true}, nil
	})
	reg.Ready()
	s := &server{e: e, reg: reg}

	rec := s.do(http.MethodPost, "/tags", `{"id":"`+projectID.String()+`","note":"n","bare":"b"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, projectID.String(), got.ID)
	require.Equal(t, "n", got.Note)
	require.Equal(t, "b", got.Bare)
	rec = s.do(http.MethodPost, "/tags", `{"id":"no"}`)
	requireError(t, rec, http.StatusBadRequest, "id must be a valid uuid")
}
