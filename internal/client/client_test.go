package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// recorded is what the stub server saw for one request.
type recorded struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

// reply is what the stub server answers.
type reply struct {
	Status int
	Header map[string]string
	Body   string
}

// stub starts a server that records every request and answers with r.
func stub(t *testing.T, r reply) (*Client, *[]recorded) {
	t.Helper()
	var seen []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		seen = append(seen, recorded{
			Method: req.Method,
			Path:   req.URL.Path,
			Query:  req.URL.Query(),
			Header: req.Header.Clone(),
			Body:   body,
		})
		for k, v := range r.Header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(r.Status)
		_, _ = io.WriteString(w, r.Body)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{URL: srv.URL, Username: "administrator", Password: "5ecr3t"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, &seen
}

// only returns the single recorded request.
func only(t *testing.T, seen *[]recorded) recorded {
	t.Helper()
	if len(*seen) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(*seen))
	}
	return (*seen)[0]
}

// assertJSON compares a request body with the expected JSON document.
func assertJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("request body %q is not JSON: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad expected JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("request body = %s, want %s", got, want)
	}
}

func TestGet_unwrapsAndSendsOptions(t *testing.T) {
	c, seen := stub(t, reply{
		Status: 200,
		Body:   `{"@ns":"http://prism.evolveum.com/xml/ns/public/types-3","role":{"oid":"1","name":"x","riskLevel":3}}`,
	})

	obj, err := c.Get(context.Background(), "roles", "1", GetOptions{Options: []string{"noFetch"}, Exclude: []string{"metadata"}})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	req := only(t, seen)
	if req.Method != http.MethodGet || req.Path != "/midpoint/ws/rest/roles/1" {
		t.Errorf("request = %s %s, want GET /midpoint/ws/rest/roles/1", req.Method, req.Path)
	}
	wantQuery := url.Values{"options": {"noFetch"}, "exclude": {"metadata"}}
	if !reflect.DeepEqual(req.Query, wantQuery) {
		t.Errorf("query = %v, want %v", req.Query, wantQuery)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("administrator:5ecr3t"))
	if got := req.Header.Get("Authorization"); got != wantAuth {
		t.Errorf("Authorization = %q, want %q", got, wantAuth)
	}
	if got := req.Header.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}

	if obj.Type != "roles" || obj.OID != "1" {
		t.Errorf("Type/OID = %q/%q, want roles/1", obj.Type, obj.OID)
	}
	if obj.Body["name"] != "x" {
		t.Errorf("Body[name] = %v, want x", obj.Body["name"])
	}
	if obj.Body["riskLevel"] != json.Number("3") {
		t.Errorf("Body[riskLevel] = %#v, want json.Number(\"3\")", obj.Body["riskLevel"])
	}
}

func TestGet_genericCollectionUnwrapsConcreteType(t *testing.T) {
	c, seen := stub(t, reply{Status: 200, Body: `{"@ns":"x","service":{"oid":"s1","name":"svc"}}`})

	obj, err := c.Get(context.Background(), "objects", "s1", GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if req := only(t, seen); req.Path != "/midpoint/ws/rest/objects/s1" {
		t.Errorf("path = %q, want /midpoint/ws/rest/objects/s1", req.Path)
	}
	if obj.Type != "objects" || obj.OID != "s1" || obj.Body["name"] != "svc" {
		t.Errorf("obj = %+v", obj)
	}
}

func TestGet_notFound(t *testing.T) {
	c, _ := stub(t, reply{Status: 404, Body: `{"operationResult":{"status":"fatal_error","message":"Object of type 'RoleType' with OID '1' was not found."}}`})

	_, err := c.Get(context.Background(), "roles", "1", GetOptions{})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 404 {
		t.Fatalf("err = %#v, want *APIError with status 404", err)
	}
	if !strings.Contains(err.Error(), "was not found") {
		t.Errorf("Error() = %q, want midPoint message", err.Error())
	}
}

// midPoint answers a read it cannot complete (a resource whose connector
// does not resolve, say) with HTTP 250 and its OperationResult in place of
// the object.
func TestGet_operationResultInsteadOfObject(t *testing.T) {
	for _, typ := range []string{"resources", "objects"} {
		t.Run(typ, func(t *testing.T) {
			c, _ := stub(t, reply{Status: 250, Body: `{"@ns":"x","object":{"@type":"c:OperationResultType","operation":"getObject","status":"fatal_error","message":"Connector OID missing"}}`})

			_, err := c.Get(context.Background(), typ, "r1", GetOptions{})
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != 250 {
				t.Fatalf("err = %#v, want *APIError with status 250", err)
			}
			if !strings.Contains(err.Error(), "Connector OID missing") {
				t.Errorf("Error() = %q, want midPoint message", err.Error())
			}
		})
	}
}

// partialResult is the body of a midPoint 4.9 HTTP 250, as captured live.
const partialResult = `{"@ns":"x","object":{"@ns":"y","@type":"c:OperationResultType","operation":"addObject","status":"partial_error","message":"File missing"}}`

func wantPartial(t *testing.T, err error) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 250 {
		t.Fatalf("err = %#v, want *APIError with status 250", err)
	}
	if apiErr.Message != "File missing" {
		t.Errorf("Message = %q, want midPoint's message", apiErr.Message)
	}
	if !IsPartialError(err) {
		t.Error("IsPartialError = false, want true")
	}
}

// A partial error on a create leaves the object saved, so the OID comes back
// together with the error.
func TestCreate_partialErrorReturnsOID(t *testing.T) {
	c, _ := stub(t, reply{
		Status: 250,
		Header: map[string]string{"Location": "http://x/midpoint/ws/rest/users/u1"},
		Body:   partialResult,
	})
	oid, err := c.Create(context.Background(), Object{Type: "users", Body: map[string]any{"name": "u"}}, nil)
	wantPartial(t, err)
	if oid != "u1" {
		t.Errorf("oid = %q, want u1", oid)
	}
}

// Without an OID (midPoint's path for a create awaiting approval) the partial
// error is still what the caller sees, not a complaint about Location.
func TestCreate_partialErrorWithoutLocation(t *testing.T) {
	c, _ := stub(t, reply{Status: 250, Body: partialResult})
	oid, err := c.Create(context.Background(), Object{Type: "users", Body: map[string]any{"name": "u"}}, nil)
	wantPartial(t, err)
	if oid != "" {
		t.Errorf("oid = %q, want none", oid)
	}
}

func TestModify_partialError(t *testing.T) {
	c, _ := stub(t, reply{Status: 250, Body: partialResult})
	wantPartial(t, c.Modify(context.Background(), "users", "u1", nil, nil))
}

func TestDelete_partialError(t *testing.T) {
	c, _ := stub(t, reply{Status: 250, Body: partialResult})
	wantPartial(t, c.Delete(context.Background(), "users", "u1", nil))
}

// HTTP 240 is a handled error, which midPoint documents as equivalent to
// success.
func TestWrites_handledErrorIsSuccess(t *testing.T) {
	handled := reply{
		Status: 240,
		Header: map[string]string{"Location": "http://x/midpoint/ws/rest/users/u1"},
		Body:   `{"@ns":"x","object":{"@type":"c:OperationResultType","status":"handled_error"}}`,
	}
	c, _ := stub(t, handled)
	ctx := context.Background()
	if oid, err := c.Create(ctx, Object{Type: "users", Body: map[string]any{"name": "u"}}, nil); err != nil || oid != "u1" {
		t.Errorf("Create = %q, %v; want u1, no error", oid, err)
	}
	if err := c.Modify(ctx, "users", "u1", nil, nil); err != nil {
		t.Errorf("Modify: %v", err)
	}
	if err := c.Delete(ctx, "users", "u1", nil); err != nil {
		t.Errorf("Delete: %v", err)
	}
}

// midPoint 4.9 nests the OperationResult of an error under "object" too.
func TestAPIError_messageUnderObject(t *testing.T) {
	c, _ := stub(t, reply{Status: 502, Body: `{"@ns":"x","object":{"@type":"c:OperationResultType","status":"fatal_error","message":"Bad gateway detail"}}`})
	err := c.Delete(context.Background(), "users", "u1", nil)
	if err == nil || err.Error() != "midPoint returned HTTP 502: Bad gateway detail" {
		t.Errorf("err = %v, want midPoint's message only", err)
	}
}

func TestCreate_readsLocationHeader(t *testing.T) {
	tests := []struct {
		name     string
		obj      Object
		status   int
		location string
		wantPath string
		wantBody string
		wantOID  string
	}{
		{
			name:     "role",
			obj:      Object{Type: "roles", Body: map[string]any{"name": "r", "description": "d"}},
			status:   201,
			location: "http://x/midpoint/ws/rest/roles/abc",
			wantPath: "/midpoint/ws/rest/roles",
			wantBody: `{"role":{"name":"r","description":"d"}}`,
			wantOID:  "abc",
		},
		{
			name:     "task answers 202",
			obj:      Object{Type: "tasks", Body: map[string]any{"oid": "t1", "name": "t"}},
			status:   202,
			location: "http://x/midpoint/ws/rest/tasks/t1",
			wantPath: "/midpoint/ws/rest/tasks",
			wantBody: `{"task":{"oid":"t1","name":"t"}}`,
			wantOID:  "t1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, seen := stub(t, reply{Status: tc.status, Header: map[string]string{"Location": tc.location}})

			oid, err := c.Create(context.Background(), tc.obj, []string{"isImport", "raw"})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if oid != tc.wantOID {
				t.Errorf("oid = %q, want %q", oid, tc.wantOID)
			}
			req := only(t, seen)
			if req.Method != http.MethodPost || req.Path != tc.wantPath {
				t.Errorf("request = %s %s, want POST %s", req.Method, req.Path, tc.wantPath)
			}
			if got := req.Query["options"]; !reflect.DeepEqual(got, []string{"isImport", "raw"}) {
				t.Errorf("options = %v, want repeated [isImport raw]", got)
			}
			if got := req.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			assertJSON(t, req.Body, tc.wantBody)
		})
	}
}

func TestCreate_missingLocation(t *testing.T) {
	c, _ := stub(t, reply{Status: 201})
	if _, err := c.Create(context.Background(), Object{Type: "roles", Body: map[string]any{"name": "r"}}, nil); err == nil {
		t.Fatal("Create without Location header must fail")
	}
}

func TestCreate_acceptedWithoutLocationSuggestsApproval(t *testing.T) {
	c, _ := stub(t, reply{Status: 202})
	_, err := c.Create(context.Background(), Object{Type: "orgs", Body: map[string]any{"name": "o"}}, nil)
	if err == nil {
		t.Fatal("Create without Location header must fail")
	}
	if !strings.Contains(err.Error(), "approval") {
		t.Errorf("error does not mention approval: %v", err)
	}
}

func TestCreate_conflictIsAPIError(t *testing.T) {
	body := `{"@ns":"http://prism.evolveum.com/xml/ns/public/types-3","status":"fatal_error","message":"Object already exists"}`
	c, _ := stub(t, reply{Status: 409, Body: body})

	_, err := c.Create(context.Background(), Object{Type: "roles", Body: map[string]any{"name": "r"}}, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %#v, want *APIError", err)
	}
	if apiErr.Status != 409 || apiErr.Message != "Object already exists" || apiErr.Body != body {
		t.Errorf("APIError = %+v", apiErr)
	}
	if errors.Is(err, ErrNotFound) {
		t.Error("409 must not be ErrNotFound")
	}
	if msg := err.Error(); !strings.Contains(msg, "409") || !strings.Contains(msg, "Object already exists") {
		t.Errorf("Error() = %q, want status and message", msg)
	}
}

func TestAPIError_message(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantMessage string
		wantInError string
	}{
		{"top-level message", `{"message":"top"}`, "top", "top"},
		{"nested under operationResult", `{"operationResult":{"message":"nested"}}`, "nested", "nested"},
		{"not JSON", `<html>gateway</html>`, "", "<html>gateway</html>"},
		{"empty body", ``, "", "500"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := stub(t, reply{Status: 500, Body: tc.body})
			err := c.Delete(context.Background(), "roles", "1", nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %#v, want *APIError", err)
			}
			if apiErr.Message != tc.wantMessage {
				t.Errorf("Message = %q, want %q", apiErr.Message, tc.wantMessage)
			}
			if !strings.Contains(err.Error(), tc.wantInError) {
				t.Errorf("Error() = %q, want it to contain %q", err.Error(), tc.wantInError)
			}
		})
	}
}

func TestModify_sendsObjectModification(t *testing.T) {
	c, seen := stub(t, reply{Status: 204})

	deltas := []ItemDelta{{ModificationType: "replace", Path: "description", Value: "d"}}
	if err := c.Modify(context.Background(), "roles", "1", deltas, []string{"raw"}); err != nil {
		t.Fatalf("Modify: %v", err)
	}

	req := only(t, seen)
	if req.Method != http.MethodPatch || req.Path != "/midpoint/ws/rest/roles/1" {
		t.Errorf("request = %s %s, want PATCH /midpoint/ws/rest/roles/1", req.Method, req.Path)
	}
	if got := req.Query["options"]; !reflect.DeepEqual(got, []string{"raw"}) {
		t.Errorf("options = %v, want [raw]", got)
	}
	assertJSON(t, req.Body, `{"objectModification":{"itemDelta":[{"modificationType":"replace","path":"description","value":"d"}]}}`)
}

func TestDelete(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		options []string
		wantErr error
	}{
		{name: "deleted", status: 204},
		{name: "with options", status: 204, options: []string{"force", "raw"}},
		{name: "not found", status: 404, wantErr: ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, seen := stub(t, reply{Status: tc.status})
			err := c.Delete(context.Background(), "roles", "1", tc.options)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			req := only(t, seen)
			if req.Method != http.MethodDelete || req.Path != "/midpoint/ws/rest/roles/1" {
				t.Errorf("request = %s %s, want DELETE /midpoint/ws/rest/roles/1", req.Method, req.Path)
			}
			if got := req.Query["options"]; !reflect.DeepEqual(got, tc.options) {
				t.Errorf("options = %v, want %v", got, tc.options)
			}
		})
	}
}

// searchBody renders a midPoint 4.9 search response (see
// internal/normalize/testdata/real/search-roles-superuser.json) holding items
// as the inner result list; no items means the inner key is absent, as midPoint
// sends it for zero matches.
func searchBody(items ...string) string {
	inner := ""
	if len(items) > 0 {
		inner = `,"object":[` + strings.Join(items, ",") + `]`
	}
	return `{"@ns":"http://prism.evolveum.com/xml/ns/public/types-3","object":{` +
		`"@ns":"http://midpoint.evolveum.com/xml/ns/public/common/api-types-3",` +
		`"@type":"http://midpoint.evolveum.com/xml/ns/public/common/api-types-3#ObjectListType"` +
		inner + `}}`
}

func TestSearch_textFilterAndTotalCount(t *testing.T) {
	c, seen := stub(t, reply{
		Status: 200,
		Header: map[string]string{"X-Total-Count": "12"},
		Body:   searchBody(`{"@ns":"http://midpoint.evolveum.com/xml/ns/public/common/common-3","@type":"c:UserType","oid":"u1","name":"a"}`),
	})

	objs, total, err := c.Search(context.Background(), "users", `roleMembershipRef matches (oid = "1")`, 5, nil)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	req := only(t, seen)
	if req.Method != http.MethodPost || req.Path != "/midpoint/ws/rest/users/search" {
		t.Errorf("request = %s %s, want POST /midpoint/ws/rest/users/search", req.Method, req.Path)
	}
	if got := req.Query.Get("returnTotalCount"); got != "true" {
		t.Errorf("returnTotalCount = %q, want true", got)
	}
	assertJSON(t, req.Body, `{"query":{"filter":{"text":"roleMembershipRef matches (oid = \"1\")"},"paging":{"maxSize":5}}}`)

	if total != 12 {
		t.Errorf("total = %d, want 12", total)
	}
	want := []Object{{OID: "u1", Body: map[string]any{
		"@ns": "http://midpoint.evolveum.com/xml/ns/public/common/common-3", "@type": "c:UserType", "oid": "u1", "name": "a",
	}}}
	if !reflect.DeepEqual(objs, want) {
		t.Errorf("objs = %#v, want %#v", objs, want)
	}
}

func TestSearch_resultShapes(t *testing.T) {
	tests := []struct {
		name      string
		header    map[string]string
		body      string
		wantOIDs  []string
		wantTotal int
		wantErr   string
	}{
		{
			name:      "one match without total header",
			body:      searchBody(`{"oid":"u1"}`),
			wantOIDs:  []string{"u1"},
			wantTotal: -1,
		},
		{
			name:      "several matches with total header",
			header:    map[string]string{"X-Total-Count": "7"},
			body:      searchBody(`{"oid":"u1"}`, `{"oid":"u2"}`),
			wantOIDs:  []string{"u1", "u2"},
			wantTotal: 7,
		},
		{
			name:      "zero matches",
			body:      searchBody(),
			wantOIDs:  []string{},
			wantTotal: -1,
		},
		{
			name:    "invalid total header",
			header:  map[string]string{"X-Total-Count": "many"},
			body:    searchBody(`{"oid":"u1"}`),
			wantErr: "X-Total-Count",
		},
		{
			name:    "no ObjectListType",
			body:    `{}`,
			wantErr: `under "object", got nothing`,
		},
		{
			name:    "bare list instead of ObjectListType",
			body:    `{"object":[{"oid":"u1"}]}`,
			wantErr: `under "object", got a list`,
		},
		{
			name:    "single object instead of inner list",
			body:    `{"object":{"@type":"ObjectListType","object":{"oid":"u1"}}}`,
			wantErr: `under "object"."object", got an object`,
		},
		{
			name:    "non-object result",
			body:    `{"object":{"@type":"ObjectListType","object":["u1"]}}`,
			wantErr: "got a string",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := stub(t, reply{Status: 200, Header: tc.header, Body: tc.body})
			objs, total, err := c.Search(context.Background(), "users", "", 0, nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if objs == nil {
				t.Fatal("objs is nil, want a non-nil slice")
			}
			oids := []string{}
			for _, o := range objs {
				oids = append(oids, o.OID)
			}
			if !reflect.DeepEqual(oids, tc.wantOIDs) {
				t.Errorf("oids = %v, want %v", oids, tc.wantOIDs)
			}
			if total != tc.wantTotal {
				t.Errorf("total = %d, want %d", total, tc.wantTotal)
			}
		})
	}
}

func TestSearch_omitsEmptyFilterAndPaging(t *testing.T) {
	c, seen := stub(t, reply{Status: 200, Body: searchBody()})
	if _, _, err := c.Search(context.Background(), "roles", "", 0, []string{"raw"}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	req := only(t, seen)
	assertJSON(t, req.Body, `{"query":{}}`)
	if got := req.Query["options"]; !reflect.DeepEqual(got, []string{"raw"}) {
		t.Errorf("options = %v, want [raw]", got)
	}
}

func TestServerVersion(t *testing.T) {
	c, seen := stub(t, reply{Status: 200, Body: `{"node":{"oid":"n1","build":{"version":"4.9.9"}}}`})

	v, err := c.ServerVersion(context.Background())
	if err != nil {
		t.Fatalf("ServerVersion: %v", err)
	}
	if v != "4.9.9" {
		t.Errorf("version = %q, want 4.9.9", v)
	}
	req := only(t, seen)
	if req.Method != http.MethodGet || req.Path != "/midpoint/ws/rest/nodes/current" {
		t.Errorf("request = %s %s, want GET /midpoint/ws/rest/nodes/current", req.Method, req.Path)
	}
}

func TestServerVersion_missingVersion(t *testing.T) {
	c, _ := stub(t, reply{Status: 200, Body: `{"node":{"oid":"n1"}}`})
	if _, err := c.ServerVersion(context.Background()); err == nil {
		t.Fatal("ServerVersion without build.version must fail")
	}
}

func TestSingularOf(t *testing.T) {
	tests := map[string]string{
		"roles":             "role",
		"objectTemplates":   "objectTemplate",
		"focus":             "focus",
		"objects":           "object",
		"functionLibraries": "functionLibrary",
		"securityPolicies":  "securityPolicy",
		"nodes":             "node",
		"assignmentHolders": "assignmentHolder",
	}
	for in, want := range tests {
		if got := SingularOf(in); got != want {
			t.Errorf("SingularOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWrap(t *testing.T) {
	body := map[string]any{"name": "lib"}
	got := Wrap(Object{Type: "functionLibraries", Body: body})
	want := map[string]any{"functionLibrary": body}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Wrap = %v, want %v", got, want)
	}
}

func TestNew_invalidConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{"empty URL", Config{}},
		{"URL without scheme", Config{URL: "midpoint.example.com"}},
		{"unsupported scheme", Config{URL: "ftp://midpoint.example.com"}},
		{"CA bundle without certificates", Config{URL: "https://midpoint.example.com", CABundle: []byte("not a pem")}},
		{"URL with credentials", Config{URL: "https://admin:s3cret@midpoint.example.com"}},
		{"unparsable URL with credentials", Config{URL: "https://admin:s3cret@midpoint.example.com:port"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if err == nil {
				t.Fatal("New must fail")
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error %q leaks the URL password", err.Error())
			}
		})
	}
}

func TestNew_userAgentAndTrailingSlash(t *testing.T) {
	var gotPath, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotUA = r.URL.Path, r.Header.Get("User-Agent")
		w.WriteHeader(204)
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL + "/", UserAgent: "terraform-provider-midpoint/test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Delete(context.Background(), "roles", "1", nil); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if gotPath != "/midpoint/ws/rest/roles/1" {
		t.Errorf("path = %q", gotPath)
	}
	if gotUA != "terraform-provider-midpoint/test" {
		t.Errorf("User-Agent = %q", gotUA)
	}
}

func TestNew_TLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"node":{"build":{"version":"4.9.9"}}}`)
	}))
	// The untrusted case fails the handshake on purpose; keep test output clean.
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "untrusted certificate", cfg: Config{URL: srv.URL}, wantErr: true},
		{name: "CA bundle", cfg: Config{URL: srv.URL, CABundle: caPEM}},
		{name: "insecure", cfg: Config{URL: srv.URL, Insecure: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(tc.cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.ServerVersion(context.Background())
			if (err != nil) != tc.wantErr {
				t.Errorf("ServerVersion err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

const testResourceOID = "33333333-3333-3333-3333-333333333333"

func TestTestResource_success(t *testing.T) {
	c, seen := stub(t, reply{Status: http.StatusOK, Body: `{"@ns":"http://prism.evolveum.com/xml/ns/public/types-3",
		"object":{"@type":"c:OperationResultType","operation":"test","status":"success"}}`})
	got, err := c.TestResource(context.Background(), testResourceOID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "success" || !got.Passed() {
		t.Errorf("result = %+v, want a passed success", got)
	}
	req := only(t, seen)
	if req.Method != http.MethodPost || req.Path != "/midpoint/ws/rest/resources/"+testResourceOID+"/test" {
		t.Errorf("request = %s %s", req.Method, req.Path)
	}
}

func TestTestResource_warningPasses(t *testing.T) {
	c, _ := stub(t, reply{Status: http.StatusOK, Body: `{"object":{"status":"warning","message":"slow"}}`})
	got, err := c.TestResource(context.Background(), testResourceOID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Passed() {
		t.Errorf("result = %+v, want passed", got)
	}
}

// TestTestResource_failureIsResultNotError: midPoint answers a failed test
// with HTTP 200 and the failure in the result.
func TestTestResource_failureIsResultNotError(t *testing.T) {
	const msg = "Configuration error: File '/nope/x.csv' doesn't exists"
	c, _ := stub(t, reply{Status: http.StatusOK, Body: `{"object":{"status":"fatal_error","message":"` + msg + `",
		"partialResults":[{"status":"fatal_error","message":"inner"}]}}`})
	got, err := c.TestResource(context.Background(), testResourceOID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Passed() || got.Status != "fatal_error" || got.Message != msg {
		t.Errorf("result = %+v, want a failed fatal_error with the top message", got)
	}
}

func TestTestResource_messageFromPartialResults(t *testing.T) {
	c, _ := stub(t, reply{Status: http.StatusOK, Body: `{"object":{"status":"partial_error",
		"partialResults":[{"status":"success"},{"status":"partial_error","partialResults":[{"status":"fatal_error","message":"inner"}]}]}}`})
	got, err := c.TestResource(context.Background(), testResourceOID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Passed() || got.Message != "inner" {
		t.Errorf("result = %+v, want failed with message inner", got)
	}
}

func TestTestResource_notFound(t *testing.T) {
	c, _ := stub(t, reply{Status: http.StatusNotFound, Body: `{"status":"fatal_error","message":"not found"}`})
	if _, err := c.TestResource(context.Background(), testResourceOID); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// TestTestResource_messagePrefersFailedPartialResult: without a top message,
// the message of a failed step wins over a note of a step that succeeded.
func TestTestResource_messagePrefersFailedPartialResult(t *testing.T) {
	c, _ := stub(t, reply{Status: http.StatusOK, Body: `{"object":{"status":"fatal_error",
		"partialResults":[{"status":"success","message":"connector instantiated"},
			{"status":"fatal_error","message":"File '/nope/x.csv' doesn't exists"}]}}`})
	got, err := c.TestResource(context.Background(), testResourceOID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Message != "File '/nope/x.csv' doesn't exists" {
		t.Errorf("message = %q, want the failed step's", got.Message)
	}
}
