package delta

// OwnershipKey identifies an assignment value for ownership: Terraform owns a
// live assignment when it owns a value with the same OwnershipKey. It is the
// Key of the value as an assignment (target or construction, and order) plus
// its orgRef and tenantRef, each by target (oid, else filter) and relation
// (absent is "org:default"), not by type. Two placements of one role in
// different orgs or tenants are therefore different assignments, and so are a
// plain and a manager assignment of it. For a value with a targetRef or a
// construction, "@id" and every item other than these are not part of the
// key. A value with neither (a policyRule assignment, say) has no identity
// but its content: Key falls back to the whole value, so editing any of its
// items in midPoint makes it another assignment, which Terraform no longer
// owns.
func OwnershipKey(v any) string {
	k := Key("assignment", v)
	m, ok := v.(map[string]any)
	if !ok {
		return k
	}
	return "owned:" + tuple(k, ownershipRefKey(m["orgRef"]), ownershipRefKey(m["tenantRef"]))
}

// ownershipRefKey identifies the orgRef or tenantRef value v of an
// assignment: "" when it has none (an absent value and one with nothing but
// an "@id" are alike), else its target and relation.
func ownershipRefKey(v any) string {
	if emptyValue(v) {
		return ""
	}
	m, ok := v.(map[string]any)
	if !ok {
		return fingerprint(v)
	}
	relation := m["relation"]
	if relation == nil {
		relation = defaultRelation
	}
	return tuple(refTarget(m), relation)
}

// KeepOwned returns a deep copy of actual, a canonical body, whose item (an
// assignment item) keeps only the values that owned claims, and those for
// which always, when not nil, reports true; the item is removed when no value
// is left. midPoint reads a single value of the item as a bare map; it counts
// as a one-element list, and a kept item is always a list. Neither input is
// modified.
//
// Matching is counted: each value of owned, a list of canonical values, claims
// at most one live value, the first free one in live order, whose
// OwnershipKey equals its own either as read or after aligning it to the
// owned value the way Align does (so an owned value that states less than the
// server returns, such as a reference without type or a target given by
// filter only, still claims its live value). A live value is kept when an
// owned value claims it or always reports true for it; always never consumes
// an owned value, so an owned value still claims a live value of its own. A
// live value kept by neither is left out of the result, which hides it from
// every comparison.
func KeepOwned(item string, owned []any, actual map[string]any, always func(v map[string]any) bool) map[string]any {
	out := deepCopyMap(actual)
	cur := out[item]
	if cur == nil {
		return out
	}
	live, ok := cur.([]any)
	if !ok {
		live = []any{cur}
	}

	liveKeys := make([]string, len(live))
	for j, lv := range live {
		liveKeys[j] = OwnershipKey(lv)
	}
	claimed := make([]bool, len(live))
	for _, o := range owned {
		k := OwnershipKey(o)
		for j, lv := range live {
			if !claimed[j] && (liveKeys[j] == k || OwnershipKey(alignValue(item, o, lv)) == k) {
				claimed[j] = true
				break
			}
		}
	}

	kept := make([]any, 0, len(live))
	for j, lv := range live {
		if claimed[j] {
			kept = append(kept, lv)
		} else if m, ok := lv.(map[string]any); ok && always != nil && always(m) {
			kept = append(kept, lv)
		}
	}
	if len(kept) == 0 {
		delete(out, item)
	} else {
		out[item] = kept
	}
	return out
}

// OwnedUnion returns the values of a followed by those of b that a does not
// already have, so that the result has as many values of an assignment as
// the larger of the two lists (not their sum). A value of b is already had
// when it claims a free value of a the way KeepOwned claims a live value:
// the same OwnershipKey, or the same after aligning either value to the
// other (a target given by filter only on one side and the oid it resolved
// to on the other is one assignment). Each value of a is claimed at most
// once. It returns a new list that shares the values with a and b, and
// modifies neither.
func OwnedUnion(a, b []any) []any {
	out := make([]any, len(a), len(a)+len(b))
	copy(out, a)
	aKeys := make([]string, len(a))
	for i, v := range a {
		aKeys[i] = OwnershipKey(v)
	}
	claimed := make([]bool, len(a))
	claim := func(match func(i int) bool) bool {
		for i := range a {
			if !claimed[i] && match(i) {
				claimed[i] = true
				return true
			}
		}
		return false
	}
	for _, v := range b {
		k := OwnershipKey(v)
		if claim(func(i int) bool { return aKeys[i] == k }) {
			continue
		}
		if claim(func(i int) bool {
			return OwnershipKey(alignValue("assignment", a[i], v)) == aKeys[i] ||
				OwnershipKey(alignValue("assignment", v, a[i])) == k
		}) {
			continue
		}
		out = append(out, v)
	}
	return out
}
