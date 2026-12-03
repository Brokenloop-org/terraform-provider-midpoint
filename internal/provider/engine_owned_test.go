package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/client"
	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/mpstub"
)

const (
	keepRole1OID = "aaaaaaaa-0000-0000-0000-000000000001"
	keepRole2OID = "aaaaaaaa-0000-0000-0000-000000000002"
	keepRole3OID = "aaaaaaaa-0000-0000-0000-000000000003"
	keepSOCOID   = "50c00000-0000-0000-0000-000000000001"
)

// keepAssignment is an assignment of the role oid (the archetype when oid is
// engArchetypeOID) with the container id id (none when 0) and, when org is
// not empty, that orgRef: an operator's placement.
func keepAssignment(oid string, id int, org string) map[string]any {
	typ := "RoleType"
	if oid == engArchetypeOID {
		typ = "ArchetypeType"
	}
	a := map[string]any{"targetRef": map[string]any{"oid": oid, "type": typ}}
	if id != 0 {
		a["@id"] = id
	}
	if org != "" {
		a["orgRef"] = map[string]any{"oid": org, "type": "OrgType"}
	}
	return a
}

// keepRole is a role whose assignments are the given ones, with the
// inducement and the other items of seededRole.
func keepRole(assignments ...any) map[string]any {
	r := seededRole()
	if len(assignments) == 0 {
		delete(r, "assignment")
	} else {
		r["assignment"] = assignments
	}
	return r
}

// keepDesired is keepRole as a resource hands it to the engine.
func keepDesired(assignments ...any) map[string]any {
	d := keepRole(assignments...)
	delete(d, "oid")
	return d
}

// storedAssignmentIDs are the container ids of the assignments the stub holds
// for the test role, in order.
func storedAssignmentIDs(s *mpstub.Server) []string {
	var ids []string
	for _, a := range asList(s.Get("roles", engRoleOID)["assignment"]) {
		ids = append(ids, fmt.Sprint(a.(map[string]any)["@id"]))
	}
	return ids
}

// onlyPatchDeltas returns the item deltas of the single PATCH the stub saw.
func onlyPatchDeltas(t *testing.T, s *mpstub.Server) any {
	t.Helper()
	patches := requests(s, http.MethodPatch)
	if len(patches) != 1 {
		t.Fatalf("sent %d PATCHes, want 1", len(patches))
	}
	body := asJSON(t, patches[0].Body).(map[string]any)
	return body["objectModification"].(map[string]any)["itemDelta"]
}

func TestEngineUpdate_keepLeavesUnownedAssignment(t *testing.T) {
	e, s := testEngine(t, testRoleSpec, nil)
	s.Put("roles", keepRole(
		keepAssignment(engArchetypeOID, 1, ""),
		keepAssignment(keepRole1OID, 2, keepSOCOID), // the operator's placement
	))
	e.ownership = &assignmentOwnership{Owned: []any{archetypeAssignment(engArchetypeOID)}}
	desired := keepDesired(archetypeAssignment(engArchetypeOID))
	desired["description"] = "new"

	noErrors(t, e.update(context.Background(), engRoleOID, desired, nil))
	want := []any{map[string]any{"modificationType": "replace", "path": "description", "value": "new"}}
	if got := onlyPatchDeltas(t, s); !reflect.DeepEqual(got, asJSON(t, want)) {
		t.Fatalf("deltas = %v, want %v", got, want)
	}
	if got := storedAssignmentIDs(s); !reflect.DeepEqual(got, []string{"1", "2"}) {
		t.Fatalf("stored assignments = %v, want [1 2]", got)
	}
}

// The control of the test above: without ownership the same update removes
// the placement.
func TestEngineUpdate_defaultModeDeletesUnownedAssignment(t *testing.T) {
	e, s := testEngine(t, testRoleSpec, nil)
	s.Put("roles", keepRole(
		keepAssignment(engArchetypeOID, 1, ""),
		keepAssignment(keepRole1OID, 2, keepSOCOID),
	))
	desired := keepDesired(archetypeAssignment(engArchetypeOID))
	desired["description"] = "new"

	noErrors(t, e.update(context.Background(), engRoleOID, desired, nil))
	want := []any{
		map[string]any{"modificationType": "delete", "path": "assignment", "value": []any{map[string]any{"@id": 2}}},
		map[string]any{"modificationType": "replace", "path": "description", "value": "new"},
	}
	if got := onlyPatchDeltas(t, s); !reflect.DeepEqual(got, asJSON(t, want)) {
		t.Fatalf("deltas = %v, want %v", got, want)
	}
}

func TestEngineUpdate_keepRemovingLastOwnedSendsDeleteByID(t *testing.T) {
	e, s := testEngine(t, testRoleSpec, nil)
	s.Put("roles", keepRole(
		keepAssignment(keepRole1OID, 5, ""),
		keepAssignment(keepRole2OID, 6, keepSOCOID),
	))
	e.ownership = &assignmentOwnership{Owned: []any{keepAssignment(keepRole1OID, 0, "")}}

	// No assignment is configured any more: Compute alone would replace the
	// whole item with nothing, which takes the operator's placement along.
	noErrors(t, e.update(context.Background(), engRoleOID, keepDesired(), nil))
	want := []any{map[string]any{"modificationType": "delete", "path": "assignment", "value": []any{map[string]any{"@id": 5}}}}
	if got := onlyPatchDeltas(t, s); !reflect.DeepEqual(got, asJSON(t, want)) {
		t.Fatalf("deltas = %v, want %v", got, want)
	}
	if got := storedAssignmentIDs(s); !reflect.DeepEqual(got, []string{"6"}) {
		t.Fatalf("stored assignments = %v, want only the placement [6]", got)
	}
}

func TestEngineUpdate_keepRemovedBlockDeleted(t *testing.T) {
	e, s := testEngine(t, testRoleSpec, nil)
	s.Put("roles", keepRole(
		keepAssignment(keepRole1OID, 5, ""),
		keepAssignment(keepRole3OID, 7, ""),
		keepAssignment(keepRole2OID, 9, keepSOCOID),
	))
	// The prior state owned R1 and R3; the configuration keeps only R1.
	e.ownership = &assignmentOwnership{Owned: []any{keepAssignment(keepRole1OID, 0, ""), keepAssignment(keepRole3OID, 0, "")}}

	noErrors(t, e.update(context.Background(), engRoleOID, keepDesired(keepAssignment(keepRole1OID, 0, "")), nil))
	want := []any{map[string]any{"modificationType": "delete", "path": "assignment", "value": []any{map[string]any{"@id": 7}}}}
	if got := onlyPatchDeltas(t, s); !reflect.DeepEqual(got, asJSON(t, want)) {
		t.Fatalf("deltas = %v, want %v", got, want)
	}
	if got := storedAssignmentIDs(s); !reflect.DeepEqual(got, []string{"5", "9"}) {
		t.Fatalf("stored assignments = %v, want [5 9]", got)
	}
}

// Review focus: keep mode with no assignment configured and none owned still
// leaves the operators' assignments alone.
func TestEngineUpdate_keepNoAssignmentConfigured(t *testing.T) {
	e, s := testEngine(t, testRoleSpec, nil)
	s.Put("roles", keepRole(
		keepAssignment(keepRole1OID, 1, keepSOCOID),
		keepAssignment(keepRole2OID, 2, keepSOCOID),
	))
	e.ownership = &assignmentOwnership{}
	desired := keepDesired()
	desired["description"] = "new"

	noErrors(t, e.update(context.Background(), engRoleOID, desired, nil))
	want := []any{map[string]any{"modificationType": "replace", "path": "description", "value": "new"}}
	if got := onlyPatchDeltas(t, s); !reflect.DeepEqual(got, asJSON(t, want)) {
		t.Fatalf("deltas = %v, want %v", got, want)
	}
	if got := storedAssignmentIDs(s); !reflect.DeepEqual(got, []string{"1", "2"}) {
		t.Fatalf("stored assignments = %v, want [1 2]", got)
	}
}

func TestEngineReadInto_keepHidesUnowned(t *testing.T) {
	tests := []struct {
		name         string
		keep         bool
		drift        bool
		afterWrite   bool
		wantCallback bool
	}{
		{name: "default mode shows the operator's assignment as drift", wantCallback: true},
		{name: "keep mode finds no difference", keep: true},
		{name: "keep mode after a write warns of nothing", keep: true, afterWrite: true},
		{name: "keep mode still surfaces drift of an owned item", keep: true, drift: true, wantCallback: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, s := testEngine(t, testRoleSpec, nil)
			s.Put("roles", keepRole(
				keepAssignment(engArchetypeOID, 1, ""),
				keepAssignment(keepRole1OID, 2, keepSOCOID),
			))
			if tt.keep {
				e.ownership = &assignmentOwnership{Owned: []any{archetypeAssignment(engArchetypeOID)}}
			}
			desired := keepDesired(archetypeAssignment(engArchetypeOID))
			if tt.drift {
				desired["description"] = "configured"
			}
			var got map[string]any
			called := false
			found, diags := e.readInto(context.Background(), engRoleOID, desired, tt.afterWrite, func(actual map[string]any) {
				called, got = true, actual
			})
			noErrors(t, diags)
			if !found {
				t.Fatal("not found")
			}
			if called != tt.wantCallback {
				t.Fatalf("callback called = %v, want %v", called, tt.wantCallback)
			}
			if len(diags) != 0 {
				t.Fatalf("unexpected diagnostics:\n%s", diagText(diags))
			}
			if called && tt.keep {
				if n := len(asList(got["assignment"])); n != 1 {
					t.Fatalf("callback actual holds %d assignments, want only the owned one", n)
				}
			}
		})
	}
}

func TestEngineObserve_keepSeesOwnedOnly(t *testing.T) {
	e, s := testEngine(t, testRoleSpec, nil)
	s.Put("roles", keepRole(
		keepAssignment(engArchetypeOID, 1, ""),
		keepAssignment(keepRole1OID, 2, keepSOCOID),
	))
	e.ownership = &assignmentOwnership{Owned: []any{archetypeAssignment(engArchetypeOID)}}
	var seen map[string]any
	e.observe = func(actual map[string]any) { seen = actual }

	_, diags := e.readInto(context.Background(), engRoleOID, keepDesired(archetypeAssignment(engArchetypeOID)), false, func(map[string]any) {})
	noErrors(t, diags)
	if n := len(asList(seen["assignment"])); n != 1 {
		t.Fatalf("observe saw %d assignments, want only the owned one", n)
	}
}

func TestKeepModeDeltas(t *testing.T) {
	const secret = "s3cret-value"
	scoped := map[string]any{"assignment": []any{
		map[string]any{"@id": "3", "description": secret, "targetRef": map[string]any{"oid": keepRole1OID}},
		map[string]any{"@id": "4", "targetRef": map[string]any{"oid": keepRole2OID}},
	}}
	newValue := map[string]any{"description": secret, "targetRef": map[string]any{"oid": keepRole3OID}}
	byID := func(ids ...any) []any {
		var out []any
		for _, id := range ids {
			out = append(out, map[string]any{"@id": id})
		}
		return out
	}
	tests := []struct {
		name    string
		scoped  map[string]any
		deltas  []client.ItemDelta
		want    []client.ItemDelta
		wantErr bool
	}{
		{
			name:   "a whole replace becomes delete by id and add",
			scoped: scoped,
			deltas: []client.ItemDelta{
				{ModificationType: "replace", Path: "description", Value: "x"},
				{ModificationType: "replace", Path: "assignment", Value: []any{newValue}},
			},
			want: []client.ItemDelta{
				{ModificationType: "replace", Path: "description", Value: "x"},
				{ModificationType: "delete", Path: "assignment", Value: byID("3", "4")},
				{ModificationType: "add", Path: "assignment", Value: []any{newValue}},
			},
		},
		{
			name:   "a whole replace with no value becomes delete by id",
			scoped: scoped,
			deltas: []client.ItemDelta{{ModificationType: "replace", Path: "assignment"}},
			want:   []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID("3", "4")}},
		},
		{
			name:   "ids keep the form they were read in",
			scoped: map[string]any{"assignment": []any{map[string]any{"@id": 8}}},
			deltas: []client.ItemDelta{{ModificationType: "replace", Path: "assignment"}},
			want:   []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID(8)}},
		},
		{
			name:   "a whole replace of nothing owned is an add",
			scoped: map[string]any{},
			deltas: []client.ItemDelta{{ModificationType: "replace", Path: "assignment", Value: []any{newValue}}},
			want:   []client.ItemDelta{{ModificationType: "add", Path: "assignment", Value: []any{newValue}}},
		},
		{
			name:    "a whole replace cannot address an owned value without an id",
			scoped:  map[string]any{"assignment": []any{map[string]any{"description": secret}}},
			deltas:  []client.ItemDelta{{ModificationType: "replace", Path: "assignment", Value: []any{newValue}}},
			wantErr: true,
		},
		{
			name:   "a delete by the id of an owned value passes",
			scoped: scoped,
			deltas: []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID("4")}},
			want:   []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID("4")}},
		},
		{
			name:   "an id read as a number matches the owned one",
			scoped: scoped,
			deltas: []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID(3)}},
			want:   []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID(3)}},
		},
		{
			name:    "a delete of a whole value is refused",
			scoped:  scoped,
			deltas:  []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: []any{newValue}}},
			wantErr: true,
		},
		{
			name:    "a delete by an id that is not owned is refused",
			scoped:  scoped,
			deltas:  []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: byID("3", "9")}},
			wantErr: true,
		},
		{
			name:    "a delete of an id with more in the value is refused",
			scoped:  scoped,
			deltas:  []client.ItemDelta{{ModificationType: "delete", Path: "assignment", Value: []any{map[string]any{"@id": "3", "description": secret}}}},
			wantErr: true,
		},
		{
			name:    "a delete with no value is refused",
			scoped:  scoped,
			deltas:  []client.ItemDelta{{ModificationType: "delete", Path: "assignment"}},
			wantErr: true,
		},
		{
			name:   "an add passes",
			scoped: scoped,
			deltas: []client.ItemDelta{{ModificationType: "add", Path: "assignment", Value: []any{newValue}}},
			want:   []client.ItemDelta{{ModificationType: "add", Path: "assignment", Value: []any{newValue}}},
		},
		{
			name:   "a change inside an assignment passes",
			scoped: scoped,
			deltas: []client.ItemDelta{{ModificationType: "replace", Path: "assignment[3]/description", Value: "x"}},
			want:   []client.ItemDelta{{ModificationType: "replace", Path: "assignment[3]/description", Value: "x"}},
		},
		{
			name:   "other items pass",
			scoped: scoped,
			deltas: []client.ItemDelta{
				{ModificationType: "delete", Path: "inducement", Value: byID("1")},
				{ModificationType: "replace", Path: "description"},
			},
			want: []client.ItemDelta{
				{ModificationType: "delete", Path: "inducement", Value: byID("1")},
				{ModificationType: "replace", Path: "description"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := keepModeDeltas(tt.deltas, tt.scoped)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("no error, deltas = %+v", got)
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), keepRole3OID) {
					t.Fatalf("the error reports assignment values: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(asJSON(t, got), asJSON(t, tt.want)) {
				t.Fatalf("deltas = %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestEngineUpdate_keepRefusedDeltaSendsNothing(t *testing.T) {
	// midPoint always gives an assignment a container id; a server that does
	// not leaves an owned value that cannot be deleted by id, and one
	// configured value against one live value is a whole-item replace.
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"role": {"oid": %q, "name": "r1", "assignment": [{"targetRef": {"oid": %q, "type": "RoleType"}}]}}`, engRoleOID, keepRole1OID)
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{URL: srv.URL, Username: "administrator", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{c: c, spec: testRoleSpec, ownership: &assignmentOwnership{Owned: []any{keepAssignment(keepRole1OID, 0, "")}}}

	diags := e.update(context.Background(), engRoleOID, map[string]any{"name": "r1", "assignment": []any{keepAssignment(keepRole2OID, 0, "")}}, nil)
	if !diags.HasError() {
		t.Fatal("no error")
	}
	if text := diagText(diags); !strings.Contains(text, "Cannot compute the changes") || strings.Contains(text, keepRole1OID) || strings.Contains(text, keepRole2OID) {
		t.Fatalf("diagnostics = %s", text)
	}
	if n := writes.Load(); n != 0 {
		t.Fatalf("sent %d writes after a refused delta", n)
	}
}

func TestEngineAdoptionWarning_keep(t *testing.T) {
	// A raw body as midPoint returns it (container ids, prefixed types): a
	// placement made by an operator next to the assignment the configuration
	// states.
	actual := map[string]any{
		"name":        "r",
		"description": "old",
		"assignment": []any{
			map[string]any{"@id": 1, "targetRef": map[string]any{"oid": engArchetypeOID, "type": "c:ArchetypeType", "relation": "org:default"}},
			map[string]any{"@id": 2, "targetRef": map[string]any{"oid": keepRole1OID, "type": "c:RoleType", "relation": "org:default"}, "orgRef": map[string]any{"oid": keepSOCOID, "type": "c:OrgType", "relation": "org:default"}},
		},
	}
	desired := map[string]any{
		"name":        "r",
		"description": "new",
		"assignment":  []any{archetypeAssignment(engArchetypeOID)},
	}
	adoption := "roles/o exists and will be adopted"

	def := &engine{spec: engineSpec{RestType: "roles"}}
	got := def.adoptionWarning(context.Background(), "midpoint_role", "o", desired, actual, false)
	if !strings.Contains(got, "  delete assignment") {
		t.Fatalf("default mode warning lacks the delete of the unowned assignment (the control of this test):\n%s", got)
	}

	keep := &engine{spec: engineSpec{RestType: "roles"}, ownership: &assignmentOwnership{Owned: []any{archetypeAssignment(engArchetypeOID)}}}
	got = keep.adoptionWarning(context.Background(), "midpoint_role", "o", desired, actual, false)
	want := "midpoint_role " + adoption + "; applying the configuration will send these changes:\n  replace description"
	if got != want {
		t.Fatalf("keep mode warning:\n%s\nwant:\n%s", got, want)
	}
	if n := len(actual["assignment"].([]any)); n != 2 {
		t.Fatalf("the actual body passed in was modified: %d assignments left", n)
	}
}

// TestEngineAdoptionWarning_keepListsRewrittenDeltas checks that the keep-mode
// adoption warning lists the deltas the update sends after keepModeDeltas,
// not the raw ones: removing the last owned assignment is a delete by id,
// not a whole-item replace, and a delta keepModeDeltas refuses falls back to
// the generic sentence.
func TestEngineAdoptionWarning_keepListsRewrittenDeltas(t *testing.T) {
	actual := map[string]any{
		"name": "r",
		"assignment": []any{
			keepAssignment(keepRole1OID, 1, ""),
			keepAssignment(keepRole2OID, 2, keepSOCOID),
		},
	}
	desired := map[string]any{"name": "r"}
	lead := "midpoint_role roles/o exists and will be adopted"

	keep := &engine{spec: engineSpec{RestType: "roles"}, ownership: &assignmentOwnership{Owned: []any{keepAssignment(keepRole1OID, 0, "")}}}
	got := keep.adoptionWarning(context.Background(), "midpoint_role", "o", desired, actual, false)
	if want := lead + "; applying the configuration will send these changes:\n  delete assignment"; got != want {
		t.Fatalf("keep mode warning:\n%s\nwant:\n%s", got, want)
	}

	// An owned value without a container id cannot be deleted by one.
	actual["assignment"] = []any{keepAssignment(keepRole1OID, 0, ""), keepAssignment(keepRole2OID, 2, keepSOCOID)}
	got = keep.adoptionWarning(context.Background(), "midpoint_role", "o", desired, actual, false)
	if want := lead + "; the configured content is applied as an update"; got != want {
		t.Fatalf("refused delta warning:\n%s\nwant:\n%s", got, want)
	}
}

// TestEngineAdoptionWarning_keepFallback checks the sentence of an adoption
// whose changes cannot be listed: in keep mode, with an ownership or with a
// plan that keeps but no ownership (its computation failed), unconfigured
// assignments are not removed.
func TestEngineAdoptionWarning_keepFallback(t *testing.T) {
	actual := map[string]any{"name": "r"}
	lead := "midpoint_role roles/o exists and will be adopted; the configured content is applied as an update. " +
		"Some configured values are known only during apply, so the changes cannot be listed; "
	strict := lead + "items the configuration leaves out are removed."

	def := &engine{spec: engineSpec{RestType: "roles"}}
	if got := def.adoptionWarning(context.Background(), "midpoint_role", "o", nil, actual, false); got != strict {
		t.Fatalf("default mode fallback:\n%s\nwant:\n%s", got, strict)
	}

	keep := &engine{spec: engineSpec{RestType: "roles"}, ownership: &assignmentOwnership{Owned: []any{}}}
	for name, got := range map[string]string{
		"ownership":  keep.adoptionWarning(context.Background(), "midpoint_role", "o", nil, actual, false),
		"plan keeps": def.adoptionWarning(context.Background(), "midpoint_role", "o", nil, actual, true),
	} {
		if got != lead+adoptionKeepFallback {
			t.Errorf("%s fallback:\n%s\nwant:\n%s", name, got, lead+adoptionKeepFallback)
		}
	}
	if !strings.Contains(adoptionKeepFallback, `unconfigured assignments, which stay (unmanaged_assignments = "keep"`) {
		t.Errorf("keep fallback does not say unconfigured assignments stay: %s", adoptionKeepFallback)
	}
}
