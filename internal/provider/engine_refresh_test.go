package provider

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/mpstub"
)

// refreshResource is an LDAP-like resource with the given host and
// schema handling display name.
func refreshResource(host, displayName string) map[string]any {
	r := ldapResource(map[string]any{"host": host})
	r["schemaHandling"] = map[string]any{"objectType": []any{
		map[string]any{"kind": "account", "intent": "default", "displayName": displayName},
	}}
	return r
}

// refreshEngine returns a resource engine with refreshSchema set and a
// seeded resource (host h, display name A, a cached schema definition).
func refreshEngine(t *testing.T) (*engine, *mpstub.Server) {
	t.Helper()
	e, s := testEngine(t, testResourceSpec, nil)
	e.refreshSchema = true
	seeded := refreshResource("h", "A")
	seeded["oid"] = engResourceOID
	seeded["schema"] = map[string]any{"definition": "<xsd:schema/>"}
	s.Put("resources", seeded)
	return e, s
}

// writes lists the non-GET requests as "METHOD path [options] item-paths".
func writes(t *testing.T, s *mpstub.Server) []string {
	t.Helper()
	var out []string
	for _, r := range s.Requests() {
		if r.Method == http.MethodGet {
			continue
		}
		line := r.Method + " " + r.Path
		if o := r.Query["options"]; len(o) > 0 {
			line += " options=" + strings.Join(o, ",")
		}
		if r.Body != nil {
			deltas, _ := asJSON(t, r.Body).(map[string]any)["objectModification"].(map[string]any)["itemDelta"].([]any)
			for _, d := range deltas {
				dm := d.(map[string]any)
				line += " " + dm["modificationType"].(string) + ":" + dm["path"].(string)
				if _, ok := dm["value"]; ok {
					line += "=v"
				}
			}
		}
		out = append(out, line)
	}
	return out
}

func assertWrites(t *testing.T, s *mpstub.Server, want []string) {
	t.Helper()
	if got := writes(t, s); !slices.Equal(got, want) {
		t.Fatalf("requests:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

const (
	refreshPath   = "/resources/" + engResourceOID
	qualifiedHost = "declare namespace cp='urn:c'; connectorConfiguration/configurationProperties/cp:host"
)

func TestEngineUpdate_refreshSchemaOrder(t *testing.T) {
	e, s := refreshEngine(t)
	noErrors(t, e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), nil))
	want := []string{
		"PATCH " + refreshPath + " options=reevaluateSearchFilters replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
		"POST " + refreshPath + "/test",
		"PATCH " + refreshPath + " options=reevaluateSearchFilters replace:schemaHandling/objectType[",
	}
	got := writes(t, s)
	if len(got) != 4 || !slices.Equal(got[:3], want[:3]) || !strings.HasPrefix(got[3], want[3]) ||
		!strings.HasSuffix(got[3], "/displayName=v") {
		t.Fatalf("requests:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestEngineUpdate_refreshSchemaConnectorOnly(t *testing.T) {
	e, s := refreshEngine(t)
	noErrors(t, e.update(context.Background(), engResourceOID, refreshResource("h2", "A"), nil))
	assertWrites(t, s, []string{
		"PATCH " + refreshPath + " options=reevaluateSearchFilters replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
		"POST " + refreshPath + "/test",
	})
}

func TestEngineUpdate_refreshSchemaNoConnectorChange(t *testing.T) {
	e, s := refreshEngine(t)
	noErrors(t, e.update(context.Background(), engResourceOID, refreshResource("h", "B"), nil))
	got := writes(t, s)
	if len(got) != 1 || !strings.Contains(got[0], "schemaHandling/objectType[") {
		t.Fatalf("requests = %q, want one schemaHandling PATCH", got)
	}
}

func TestEngineUpdate_refreshSchemaTestFails(t *testing.T) {
	e, s := refreshEngine(t)
	s.SetTestResult("fatal_error", "boom")
	diags := e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), nil)
	if !diags.HasError() {
		t.Fatal("update succeeded, want the failed test reported")
	}
	text := diagText(diags)
	if !strings.Contains(text, "Resource connection test failed") || !strings.Contains(text, "boom") ||
		!strings.Contains(text, "fatal_error") {
		t.Errorf("diagnostics = %s", text)
	}
	assertWrites(t, s, []string{
		"PATCH " + refreshPath + " options=reevaluateSearchFilters replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
		"POST " + refreshPath + "/test",
	})
}

func TestEngineUpdate_refreshSchemaOffSinglePatch(t *testing.T) {
	e, s := refreshEngine(t)
	e.refreshSchema = false
	noErrors(t, e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), nil))
	got := writes(t, s)
	if len(got) != 1 || !strings.Contains(got[0], qualifiedHost) || !strings.Contains(got[0], "schemaHandling/objectType[") {
		t.Fatalf("requests = %q, want one PATCH with both changes", got)
	}
}

func TestIsConnectorDelta(t *testing.T) {
	for path, want := range map[string]bool{
		"connectorRef":           true,
		"connectorConfiguration": true,
		"connectorConfiguration[2]/configurationProperties/host": true,
		"connectorConfiguration/configurationProperties":         true,
		"schemaHandling/objectType":                              false,
		"schema/definition":                                      false,
		"connectorRefX":                                          false,
		"description":                                            false,
	} {
		if got := isConnectorDelta(path); got != want {
			t.Errorf("isConnectorDelta(%q) = %v, want %v", path, got, want)
		}
	}
}

// isClear reports whether r is the PATCH that clears schema/definition, and
// whether it carries the raw option.
func isClear(r mpstub.Recorded) (clear, raw bool) {
	if r.Method != http.MethodPatch || r.Body == nil {
		return false, false
	}
	deltas, _ := r.Body["objectModification"].(map[string]any)["itemDelta"].([]any)
	if len(deltas) != 1 || deltas[0].(map[string]any)["path"] != "schema/definition" {
		return false, false
	}
	return true, slices.Contains(r.Query["options"], "raw")
}

// faultClear fails the clear with status: without raw when nonRaw is set,
// with raw when withRaw is set.
func faultClear(s *mpstub.Server, status int, nonRaw, withRaw bool) {
	s.SetFault(func(r mpstub.Recorded) int {
		if clear, raw := isClear(r); clear && ((raw && withRaw) || (!raw && nonRaw)) {
			return status
		}
		return 0
	})
}

func TestEngineUpdate_refreshSchemaClearRefusedNoRaw(t *testing.T) {
	e, s := refreshEngine(t)
	faultClear(s, http.StatusForbidden, true, true)
	diags := e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), nil)
	if !diags.HasError() {
		t.Fatal("update succeeded, want the refused clear reported")
	}
	if text := diagText(diags); !strings.Contains(text, "clearing the cached schema (schema/definition) failed") ||
		!strings.Contains(text, "HTTP 403") {
		t.Errorf("diagnostics = %s", text)
	}
	assertWrites(t, s, []string{
		"PATCH " + refreshPath + " options=reevaluateSearchFilters replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
	})
}

func TestEngineUpdate_refreshSchemaClearRawFallback(t *testing.T) {
	e, s := refreshEngine(t)
	faultClear(s, http.StatusForbidden, true, false)
	noErrors(t, e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), []string{"raw"}))
	got := writes(t, s)
	want := []string{
		"PATCH " + refreshPath + " options=raw replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
		"PATCH " + refreshPath + " options=raw replace:schema/definition",
		"POST " + refreshPath + "/test",
	}
	if len(got) != 5 || !slices.Equal(got[:4], want) || !strings.Contains(got[4], "schemaHandling/objectType[") {
		t.Fatalf("requests:\n  %s\nwant:\n  %s\n  <schemaHandling PATCH>", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestEngineUpdate_refreshSchemaClearRawFallbackRefused(t *testing.T) {
	e, s := refreshEngine(t)
	s.SetFault(func(r mpstub.Recorded) int {
		if clear, raw := isClear(r); clear && raw {
			return http.StatusInternalServerError
		} else if clear {
			return http.StatusForbidden
		}
		return 0
	})
	diags := e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), []string{"raw"})
	if !diags.HasError() {
		t.Fatal("update succeeded, want the refused clear reported")
	}
	// Both causes are reported: the raw retry's and the non-raw clear's.
	if text := diagText(diags); !strings.Contains(text, "clearing the cached schema (schema/definition) failed") ||
		!strings.Contains(text, "HTTP 500") || !strings.Contains(text, "without raw: midPoint returned HTTP 403") {
		t.Errorf("diagnostics = %s", text)
	}
	assertWrites(t, s, []string{
		"PATCH " + refreshPath + " options=raw replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
		"PATCH " + refreshPath + " options=raw replace:schema/definition",
	})
}

// faultTest fails the connection test with status.
func faultTest(s *mpstub.Server, status int) {
	s.SetFault(func(r mpstub.Recorded) int {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/test") {
			return status
		}
		return 0
	})
}

func TestEngineUpdate_refreshSchemaTest403(t *testing.T) {
	e, s := refreshEngine(t)
	faultTest(s, http.StatusForbidden)
	diags := e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), nil)
	if !diags.HasError() {
		t.Fatal("update succeeded, want the refused test reported")
	}
	text := diagText(diags)
	if !strings.Contains(text, authorizationTest) || !strings.Contains(text, "were not sent") {
		t.Errorf("diagnostics = %s, want the missing authorization named", text)
	}
	assertWrites(t, s, []string{
		"PATCH " + refreshPath + " options=reevaluateSearchFilters replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
		"POST " + refreshPath + "/test",
	})
}

func TestEngineUpdate_refreshSchemaTest500NoHint(t *testing.T) {
	e, s := refreshEngine(t)
	faultTest(s, http.StatusInternalServerError)
	diags := e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), nil)
	if !diags.HasError() {
		t.Fatal("update succeeded, want the failed test reported")
	}
	if text := diagText(diags); strings.Contains(text, "authorization-model-3") || !strings.Contains(text, "HTTP 500") {
		t.Errorf("diagnostics = %s, want the error without the authorization hint", text)
	}
}

func TestEngineUpdate_refreshSchemaClearPartialErrorNoRetry(t *testing.T) {
	e, s := refreshEngine(t)
	s.SetPartialError(func(r mpstub.Recorded) string {
		if clear, raw := isClear(r); clear && !raw {
			return "provisioning failed"
		}
		return ""
	})
	diags := e.update(context.Background(), engResourceOID, refreshResource("h2", "B"), []string{"raw"})
	if !diags.HasError() {
		t.Fatal("update succeeded, want the partial error on the clear reported")
	}
	if text := diagText(diags); !strings.Contains(text, "provisioning failed") {
		t.Errorf("diagnostics = %s", text)
	}
	assertWrites(t, s, []string{
		"PATCH " + refreshPath + " options=raw replace:" + qualifiedHost + "=v",
		"PATCH " + refreshPath + " replace:schema/definition",
	})
}

func TestSentence(t *testing.T) {
	for in, want := range map[string]string{
		"not authorized for operation x#test.": "not authorized for operation x#test",
		"no period":                            "no period",
		"trailing space. ":                     "trailing space",
	} {
		if got := sentence(errors.New(in)); got != want {
			t.Errorf("sentence(%q) = %q, want %q", in, got, want)
		}
	}
}
