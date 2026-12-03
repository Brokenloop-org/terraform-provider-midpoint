package delta

// OwnershipKey identifies an assignment value for ownership: Terraform owns a
// live assignment when it owns a value with the same OwnershipKey. It is the
// Key of the value as an assignment (target or construction, and order) plus
// its orgRef and tenantRef, each by target (oid, else filter) and relation
// (absent is "org:default"), not by type. Two placements of one role in
// different orgs or tenants are therefore different assignments, and so are a
// plain and a manager assignment of it. "@id" and every item other than these
// are not part of the key.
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
// filter only, still claims its live value). A live value that always keeps
// does not use up a claim; any other value that no owned value claims is left
// out of the result, which hides it from every comparison.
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
// already have: per OwnershipKey, the values of b beyond the count a holds, so
// that the result has as many values of a key as the larger of the two lists
// (not their sum). It returns a new list that shares the values with a and b,
// and modifies neither.
func OwnedUnion(a, b []any) []any {
	out := make([]any, len(a), len(a)+len(b))
	copy(out, a)
	have := make(map[string]int, len(a))
	for _, v := range a {
		have[OwnershipKey(v)]++
	}
	for _, v := range b {
		k := OwnershipKey(v)
		if have[k] > 0 {
			have[k]--
			continue
		}
		out = append(out, v)
	}
	return out
}
