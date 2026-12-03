package delta

import (
	"reflect"
	"testing"
)

// Fixtures: a role target R and S, and the placements an operator can add
// next to a configured assignment.
const (
	ownedRoleR      = `"targetRef":{"oid":"r1","type":"RoleType","relation":"org:default"}`
	ownedRoleS      = `"targetRef":{"oid":"s1","type":"RoleType","relation":"org:default"}`
	ownedOrgSocA    = `"orgRef":{"oid":"soc-a","type":"OrgType","relation":"org:default"}`
	ownedTenantSocA = `"tenantRef":{"oid":"soc-a","type":"OrgType","relation":"org:default"}`
)

// assignments decodes a list of assignment values.
func assignments(t *testing.T, s string) []any {
	t.Helper()
	return mustJSON(t, `{"assignment":`+s+`}`)["assignment"].([]any)
}

// keptIDs returns the "@id" of each assignment of the body's assignment list,
// in order; nil when the body has no assignment.
func keptIDs(t *testing.T, body map[string]any) []string {
	t.Helper()
	v, ok := body["assignment"]
	if !ok {
		return nil
	}
	list, ok := v.([]any)
	if !ok {
		t.Fatalf("assignment is %T, want a list: %v", v, v)
	}
	ids := []string{}
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("assignment value is %T, want a map: %v", e, e)
		}
		id, _ := m["@id"].(interface{ String() string })
		if id == nil {
			ids = append(ids, "")
			continue
		}
		ids = append(ids, id.String())
	}
	return ids
}

func TestOwnershipKey(t *testing.T) {
	assignment := func(t *testing.T, s string) map[string]any {
		t.Helper()
		return mustJSON(t, "{"+s+"}")
	}
	tests := []struct {
		name  string
		a, b  string
		equal bool
	}{
		{
			name:  "same_target",
			a:     ownedRoleR,
			b:     ownedRoleR + `,"@id":4,"description":"other"`,
			equal: true,
		},
		{
			name: "other_target",
			a:    ownedRoleR,
			b:    ownedRoleS,
		},
		{
			name: "orgRef_distinguishes",
			a:    ownedRoleR,
			b:    ownedRoleR + "," + ownedOrgSocA,
		},
		{
			name: "tenantRef_distinguishes",
			a:    ownedRoleR,
			b:    ownedRoleR + "," + ownedTenantSocA,
		},
		{
			name: "orgRef_and_tenantRef_of_one_oid_differ",
			a:    ownedRoleR + "," + ownedOrgSocA,
			b:    ownedRoleR + "," + ownedTenantSocA,
		},
		{
			name: "other_orgRef",
			a:    ownedRoleR + `,"orgRef":{"oid":"soc-a"}`,
			b:    ownedRoleR + `,"orgRef":{"oid":"soc-b"}`,
		},
		{
			name:  "orgRef_type_is_ignored",
			a:     ownedRoleR + `,"orgRef":{"oid":"soc-a"}`,
			b:     ownedRoleR + "," + ownedOrgSocA,
			equal: true,
		},
		{
			name:  "orgRef_absent_relation_is_the_default_relation",
			a:     ownedRoleR + `,"orgRef":{"oid":"soc-a"}`,
			b:     ownedRoleR + `,"orgRef":{"oid":"soc-a","relation":"org:default"}`,
			equal: true,
		},
		{
			name: "orgRef_relation_manager_vs_absent",
			a:    ownedRoleR + `,"orgRef":{"oid":"soc-a"}`,
			b:    ownedRoleR + `,"orgRef":{"oid":"soc-a","relation":"org:manager"}`,
		},
		{
			name: "targetRef_relation_manager_vs_absent",
			a:    `"targetRef":{"oid":"r1","type":"RoleType"}`,
			b:    `"targetRef":{"oid":"r1","type":"RoleType","relation":"org:manager"}`,
		},
		{
			name:  "orgRef_filter_without_oid",
			a:     ownedRoleR + `,"orgRef":{"filter":{"text":"name = \"a\""}}`,
			b:     ownedRoleR + `,"orgRef":{"filter":{"text":"name = \"a\""},"type":"OrgType"}`,
			equal: true,
		},
		{
			name: "orgRef_other_filter",
			a:    ownedRoleR + `,"orgRef":{"filter":{"text":"name = \"a\""}}`,
			b:    ownedRoleR + `,"orgRef":{"filter":{"text":"name = \"b\""}}`,
		},
		{
			name: "order_is_part_of_the_key",
			a:    ownedRoleR,
			b:    ownedRoleR + `,"order":2`,
		},
		{
			name:  "empty_orgRef_is_absent",
			a:     ownedRoleR,
			b:     ownedRoleR + `,"orgRef":{"@id":9}`,
			equal: true,
		},
		{
			name: "construction",
			a:    `"construction":{"resourceRef":{"oid":"res1"},"kind":"account","intent":"default"}`,
			b:    `"construction":{"resourceRef":{"oid":"res1"},"kind":"account","intent":"admin"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ka, kb := OwnershipKey(assignment(t, tt.a)), OwnershipKey(assignment(t, tt.b))
			if (ka == kb) != tt.equal {
				t.Errorf("OwnershipKey equal = %v, want %v\n a: %s\n b: %s", ka == kb, tt.equal, ka, kb)
			}
		})
	}
}

func TestOwnershipKey_notAMap(t *testing.T) {
	// A value that is no map has no references; it is keyed like Key does.
	if got, want := OwnershipKey("x"), OwnershipKey("x"); got != want {
		t.Errorf("OwnershipKey is not deterministic: %q != %q", got, want)
	}
	if OwnershipKey("x") == OwnershipKey("y") {
		t.Error("OwnershipKey(x) == OwnershipKey(y)")
	}
}

func TestKeepOwned(t *testing.T) {
	archetypeTarget := func(v map[string]any) bool {
		ref, _ := v["targetRef"].(map[string]any)
		return ref["type"] == "ArchetypeType"
	}
	tests := []struct {
		name   string
		live   string // JSON of the live assignment value(s): a list or a bare map
		owned  string // JSON list of owned assignment values
		always func(v map[string]any) bool
		want   []string // "@id"s kept, in order; nil when the item is gone
	}{
		{
			name:  "owned_target_does_not_claim_the_same_target_with_an_orgRef",
			live:  `[{` + ownedRoleR + `,"@id":1},{` + ownedRoleR + `,` + ownedOrgSocA + `,"@id":2}]`,
			owned: `[{` + ownedRoleR + `}]`,
			want:  []string{"1"},
		},
		{
			name:  "owned_target_with_orgRef_claims_only_that_placement",
			live:  `[{` + ownedRoleR + `,"@id":1},{` + ownedRoleR + `,` + ownedOrgSocA + `,"@id":2}]`,
			owned: `[{` + ownedRoleR + `,` + ownedOrgSocA + `}]`,
			want:  []string{"2"},
		},
		{
			name:  "tenantRef_distinguishes_like_orgRef",
			live:  `[{` + ownedRoleR + `,"@id":1},{` + ownedRoleR + `,` + ownedTenantSocA + `,"@id":2}]`,
			owned: `[{` + ownedRoleR + `,` + ownedTenantSocA + `}]`,
			want:  []string{"2"},
		},
		{
			name:  "relation_manager_is_not_the_default_relation",
			live:  `[{"targetRef":{"oid":"r1","type":"RoleType","relation":"org:manager"},"@id":1},{` + ownedRoleR + `,"@id":2}]`,
			owned: `[{"targetRef":{"oid":"r1"}}]`,
			want:  []string{"2"},
		},
		{
			name:  "live_orgRef_with_type_and_default_relation_is_claimed_by_a_bare_orgRef",
			live:  `[{` + ownedRoleR + `,` + ownedOrgSocA + `,"@id":1}]`,
			owned: `[{` + ownedRoleR + `,"orgRef":{"oid":"soc-a"}}]`,
			want:  []string{"1"},
		},
		{
			name:  "live_target_type_and_default_relation_are_aligned_to_the_owned_value",
			live:  `[{` + ownedRoleR + `,"@id":1}]`,
			owned: `[{"targetRef":{"oid":"r1"}}]`,
			want:  []string{"1"},
		},
		{
			name:  "an_owned_value_claims_one_live_value_the_first_one",
			live:  `[{` + ownedRoleR + `,"@id":1},{` + ownedRoleR + `,"@id":2}]`,
			owned: `[{` + ownedRoleR + `}]`,
			want:  []string{"1"},
		},
		{
			name:  "two_owned_values_claim_two_live_values",
			live:  `[{` + ownedRoleR + `,"@id":1},{` + ownedRoleR + `,"@id":2},{` + ownedRoleR + `,"@id":3}]`,
			owned: `[{` + ownedRoleR + `},{` + ownedRoleR + `}]`,
			want:  []string{"1", "2"},
		},
		{
			name:  "filter_only_owned_target_claims_the_resolved_live_target",
			live:  `[{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"},"@id":3}]`,
			owned: `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`,
			want:  []string{"3"},
		},
		{
			name:  "filter_only_owned_target_claims_a_structured_live_filter_of_the_same_text",
			live:  `[{"targetRef":{"oid":"o1","filter":{"equal":{"path":"name","value":["x"]}},"type":"RoleType","relation":"org:default"},"@id":3}]`,
			owned: `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`,
			want:  []string{"3"},
		},
		{
			name:  "other_live_target_is_not_claimed",
			live:  `[{` + ownedRoleS + `,"@id":1}]`,
			owned: `[{` + ownedRoleR + `}]`,
			want:  nil,
		},
		{
			name:   "always_keeps_an_unclaimed_value",
			live:   `[{"targetRef":{"oid":"y","type":"ArchetypeType","relation":"org:default"},"@id":1},{` + ownedRoleS + `,"@id":2}]`,
			owned:  `[{"targetRef":{"oid":"x","type":"ArchetypeType"}}]`,
			always: archetypeTarget,
			want:   []string{"1"},
		},
		{
			name:   "always_and_claimed_values_are_kept_in_live_order",
			live:   `[{` + ownedRoleS + `,"@id":1},{"targetRef":{"oid":"y","type":"ArchetypeType","relation":"org:default"},"@id":2},{` + ownedRoleR + `,"@id":3}]`,
			owned:  `[{` + ownedRoleR + `}]`,
			always: archetypeTarget,
			want:   []string{"2", "3"},
		},
		{
			name:   "always_does_not_consume_a_claim",
			live:   `[{"targetRef":{"oid":"x","type":"ArchetypeType","relation":"org:default"},"@id":1},{"targetRef":{"oid":"x","type":"ArchetypeType","relation":"org:default"},"@id":2}]`,
			owned:  `[{"targetRef":{"oid":"x","type":"ArchetypeType"}}]`,
			always: func(v map[string]any) bool { return false },
			want:   []string{"1"},
		},
		{
			name:  "nil_always_keeps_nothing_extra",
			live:  `[{"targetRef":{"oid":"y","type":"ArchetypeType","relation":"org:default"},"@id":1}]`,
			owned: `[{` + ownedRoleR + `}]`,
			want:  nil,
		},
		{
			name:  "nothing_owned_removes_the_item",
			live:  `[{` + ownedRoleR + `,"@id":1},{` + ownedRoleS + `,"@id":2}]`,
			owned: `[]`,
			want:  nil,
		},
		{
			name:  "bare_live_value_is_a_one_element_list",
			live:  `{` + ownedRoleR + `,"@id":1}`,
			owned: `[{` + ownedRoleR + `}]`,
			want:  []string{"1"},
		},
		{
			name:  "bare_live_value_not_owned_removes_the_item",
			live:  `{` + ownedRoleS + `,"@id":1}`,
			owned: `[{` + ownedRoleR + `}]`,
			want:  nil,
		},
		{
			name:  "construction_is_owned_by_its_own_key",
			live:  `[{"construction":{"resourceRef":{"oid":"res1"},"kind":"account","intent":"default"},"@id":1},{"construction":{"resourceRef":{"oid":"res1"},"kind":"account","intent":"admin"},"@id":2}]`,
			owned: `[{"construction":{"resourceRef":{"oid":"res1","type":"ResourceType"},"kind":"account","intent":"admin"}}]`,
			want:  []string{"2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := mustJSON(t, `{"name":"u","assignment":`+tt.live+`}`)
			owned := assignments(t, tt.owned)
			before := mustJSON(t, `{"name":"u","assignment":`+tt.live+`}`)
			ownedBefore := assignments(t, tt.owned)

			got := KeepOwned("assignment", owned, actual, tt.always)

			if ids := keptIDs(t, got); !reflect.DeepEqual(ids, tt.want) {
				t.Errorf("kept @ids = %v, want %v\ngot: %v", ids, tt.want, got)
			}
			if got["name"] != "u" {
				t.Errorf("other items changed: %v", got)
			}
			if !reflect.DeepEqual(actual, before) {
				t.Errorf("actual was modified:\n got: %v\nwant: %v", actual, before)
			}
			if !reflect.DeepEqual(owned, ownedBefore) {
				t.Errorf("owned was modified:\n got: %v\nwant: %v", owned, ownedBefore)
			}
		})
	}
}

func TestKeepOwned_resultIsACopy(t *testing.T) {
	actual := mustJSON(t, `{"name":"u","assignment":[{`+ownedRoleR+`,"@id":1,"description":"d"}]}`)
	got := KeepOwned("assignment", assignments(t, `[{`+ownedRoleR+`}]`), actual, nil)
	got["name"] = "changed"
	got["assignment"].([]any)[0].(map[string]any)["description"] = "changed"
	if actual["name"] != "u" || actual["assignment"].([]any)[0].(map[string]any)["description"] != "d" {
		t.Errorf("modifying the result changed actual: %v", actual)
	}
}

func TestKeepOwned_otherItemsAreUntouched(t *testing.T) {
	actual := mustJSON(t, `{"name":"u","description":"d","linkRef":[{"oid":"s1"}],"assignment":[{`+ownedRoleR+`,"@id":1}]}`)
	got := KeepOwned("assignment", nil, actual, nil)
	if _, ok := got["assignment"]; ok {
		t.Errorf("assignment is still there: %v", got)
	}
	want := mustJSON(t, `{"name":"u","description":"d","linkRef":[{"oid":"s1"}]}`)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestKeepOwned_noItem(t *testing.T) {
	actual := mustJSON(t, `{"name":"u"}`)
	got := KeepOwned("assignment", assignments(t, `[{`+ownedRoleR+`}]`), actual, nil)
	if !reflect.DeepEqual(got, actual) {
		t.Errorf("got %v, want %v", got, actual)
	}
	if got := KeepOwned("assignment", nil, nil, nil); got != nil {
		t.Errorf("KeepOwned of a nil body = %v, want nil", got)
	}
}

func TestKeepOwned_bareValueIsAList(t *testing.T) {
	actual := mustJSON(t, `{"assignment":{`+ownedRoleR+`,"@id":1}}`)
	got := KeepOwned("assignment", assignments(t, `[{`+ownedRoleR+`}]`), actual, nil)
	want := mustJSON(t, `{"assignment":[{`+ownedRoleR+`,"@id":1}]}`)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestOwnedUnion(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want string
	}{
		{
			name: "per_key_the_larger_count",
			a:    `[{` + ownedRoleR + `},{` + ownedRoleR + `}]`,
			b:    `[{` + ownedRoleR + `},{` + ownedRoleS + `}]`,
			want: `[{` + ownedRoleR + `},{` + ownedRoleR + `},{` + ownedRoleS + `}]`,
		},
		{
			name: "b_has_more_of_a_key",
			a:    `[{` + ownedRoleR + `}]`,
			b:    `[{` + ownedRoleR + `},{` + ownedRoleR + `}]`,
			want: `[{` + ownedRoleR + `},{` + ownedRoleR + `}]`,
		},
		{
			name: "a_comes_first_then_b_beyond_a",
			a:    `[{` + ownedRoleS + `}]`,
			b:    `[{` + ownedRoleR + `},{` + ownedRoleS + `}]`,
			want: `[{` + ownedRoleS + `},{` + ownedRoleR + `}]`,
		},
		{
			name: "orgRef_makes_another_key",
			a:    `[{` + ownedRoleR + `}]`,
			b:    `[{` + ownedRoleR + `,` + ownedOrgSocA + `}]`,
			want: `[{` + ownedRoleR + `},{` + ownedRoleR + `,` + ownedOrgSocA + `}]`,
		},
		{
			name: "same_key_with_other_content_counts_once",
			a:    `[{` + ownedRoleR + `,"description":"a"}]`,
			b:    `[{` + ownedRoleR + `,"description":"b","@id":7}]`,
			want: `[{` + ownedRoleR + `,"description":"a"}]`,
		},
		{
			// The plan states a target by filter only; the prior state holds
			// the oid it resolved to. One value, not two.
			name: "filter_only_value_covers_its_resolved_value",
			a:    `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`,
			b:    `[{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}}]`,
			want: `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`,
		},
		{
			name: "resolved_value_covers_its_filter_only_value",
			a:    `[{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}}]`,
			b:    `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`,
			want: `[{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}}]`,
		},
		{
			name: "a_covering_value_is_claimed_once",
			a:    `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`,
			b: `[{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}},` +
				`{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}}]`,
			want: `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}},` +
				`{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}}]`,
		},
		{
			name: "a_empty",
			a:    `[]`,
			b:    `[{` + ownedRoleR + `}]`,
			want: `[{` + ownedRoleR + `}]`,
		},
		{
			name: "b_empty",
			a:    `[{` + ownedRoleR + `}]`,
			b:    `[]`,
			want: `[{` + ownedRoleR + `}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := assignments(t, tt.a), assignments(t, tt.b)
			aBefore, bBefore := assignments(t, tt.a), assignments(t, tt.b)

			got := OwnedUnion(a, b)

			if want := assignments(t, tt.want); !reflect.DeepEqual(got, want) {
				t.Errorf("OwnedUnion = %v, want %v", got, want)
			}
			if !reflect.DeepEqual(a, aBefore) || !reflect.DeepEqual(b, bBefore) {
				t.Error("OwnedUnion modified its input")
			}
		})
	}
}

// TestOwnedUnion_filterOnlyTargetKeepsOneLiveValue checks the update case:
// the plan's value states its target by filter only, the prior state's the
// oid it resolved to. Their union claims one live value, so an operator's
// assignment to the same oid stays unowned.
func TestOwnedUnion_filterOnlyTargetKeepsOneLiveValue(t *testing.T) {
	plan := assignments(t, `[{"targetRef":{"filter":{"text":"name = \"x\""},"type":"RoleType"}}]`)
	prior := assignments(t, `[{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"}}]`)
	live := map[string]any{"assignment": assignments(t, `[`+
		`{"targetRef":{"oid":"o1","filter":{"text":"name = \"x\""},"type":"RoleType","relation":"org:default"},"@id":1},`+
		`{"targetRef":{"oid":"o1","type":"RoleType","relation":"org:default"},"@id":2}]`)}

	got := keptIDs(t, KeepOwned("assignment", OwnedUnion(plan, prior), live, nil))

	if want := []string{"1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
}

func TestOwnedUnion_nil(t *testing.T) {
	if got := OwnedUnion(nil, nil); len(got) != 0 {
		t.Errorf("OwnedUnion(nil, nil) = %v, want empty", got)
	}
	if got := OwnedUnion(nil, assignments(t, `[{`+ownedRoleR+`}]`)); len(got) != 1 {
		t.Errorf("OwnedUnion(nil, [R]) = %v, want [R]", got)
	}
}
