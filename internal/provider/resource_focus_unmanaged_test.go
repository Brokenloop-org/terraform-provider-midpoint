package provider

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/mpstub"
)

const (
	keepServiceAddr = "midpoint_service.app"
	// keepOtherArchetypeOID is an archetype an operator swaps in.
	keepOtherArchetypeOID = "00000000-0000-0000-0000-0000000003a0"
	switchOnSummary       = "Unconfigured assignments stay in midPoint"
	switchOnDetail        = `unmanaged_assignments is switching to "keep": the assignments this plan shows as removed are not in ` +
		`the configuration; they stay in midPoint and are no longer tracked. Only the configured assignments are Terraform's ` +
		`from this apply on.`
)

// keepServiceConfig is a service with the archetype and description desc;
// mode, when not empty, is its unmanaged_assignments; block adds an
// assignment block to keepRole1OID (R); more is added to the body as is.
func keepServiceConfig(mode, desc string, block bool, more string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `
resource "midpoint_service" "app" {
  oid         = %q
  name        = "dev-k8s"
  description = %q
  archetype   = %q
`, stubServiceOID, desc, engArchetypeOID)
	if mode != "" {
		fmt.Fprintf(&b, "  unmanaged_assignments = %q\n", mode)
	}
	if block {
		fmt.Fprintf(&b, `
  assignment {
    target {
      oid  = %q
      type = "RoleType"
    }
  }
`, keepRole1OID)
	}
	b.WriteString(more)
	b.WriteString("}\n")
	return b.String()
}

// operatorPlacement is the assignment an operator makes in the GUI: role R
// on the SOC.
func operatorPlacement() map[string]any {
	return map[string]any{
		"targetRef": map[string]any{"oid": keepRole1OID, "type": "RoleType"},
		"orgRef":    map[string]any{"oid": keepSOCOID, "type": "OrgType"},
	}
}

// editService changes the stored service with fn, as an operator would.
func editService(s *mpstub.Server, fn func(body map[string]any)) {
	body := s.Get("services", stubServiceOID)
	fn(body)
	s.Put("services", body)
}

// addPlacement adds operatorPlacement to the stored service.
func addPlacement(s *mpstub.Server) {
	editService(s, func(body map[string]any) {
		body["assignment"] = append(asList(body["assignment"]), operatorPlacement())
	})
}

// serviceAssignments returns the stored service's assignments.
func serviceAssignments(s *mpstub.Server) []map[string]any {
	var out []map[string]any
	for _, a := range asList(s.Get("services", stubServiceOID)["assignment"]) {
		if m, ok := a.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// targetOID is the target oid of assignment a.
func targetOID(a map[string]any) string {
	ref, _ := a["targetRef"].(map[string]any)
	oid, _ := ref["oid"].(string)
	return oid
}

// findAssignment returns the stored assignment to target, with an orgRef or
// without one, or nil.
func findAssignment(s *mpstub.Server, target string, withOrg bool) map[string]any {
	for _, a := range serviceAssignments(s) {
		if targetOID(a) == target && (a["orgRef"] != nil) == withOrg {
			return a
		}
	}
	return nil
}

// placementKept checks that the operator's placement is still stored.
func placementKept(s *mpstub.Server) error {
	if findAssignment(s, keepRole1OID, true) == nil {
		return fmt.Errorf("the operator's placement is gone: %v", serviceAssignments(s))
	}
	return nil
}

// patchesSince returns the deltas of each PATCH after the first mark ones.
func patchesSince(t *testing.T, s *mpstub.Server, mark int) [][]map[string]any {
	t.Helper()
	var out [][]map[string]any
	for _, p := range requests(s, "PATCH")[mark:] {
		var deltas []map[string]any
		mod := asJSON(t, p.Body).(map[string]any)["objectModification"].(map[string]any)
		for _, d := range asList(mod["itemDelta"]) {
			deltas = append(deltas, d.(map[string]any))
		}
		out = append(out, deltas)
	}
	return out
}

// noAssignmentDelta fails when a PATCH after mark has a delta on assignment.
func noAssignmentDelta(t *testing.T, s *mpstub.Server, mark int) error {
	for _, deltas := range patchesSince(t, s, mark) {
		for _, d := range deltas {
			if p, _ := d["path"].(string); strings.HasPrefix(p, "assignment") {
				return fmt.Errorf("a PATCH changed assignment: %s %s", d["modificationType"], p)
			}
		}
	}
	return nil
}

func TestService_keepOperatorAssignment(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	var mark int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: keepServiceConfig(unmanagedKeep, "a", false, "")},
			{
				PreConfig: func() {
					addPlacement(s)
					mark = len(requests(s, "PATCH"))
				},
				Config: keepServiceConfig(unmanagedKeep, "b", false, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					patches := patchesSince(t, s, mark)
					if len(patches) != 1 || len(patches[0]) != 1 ||
						patches[0][0]["modificationType"] != "replace" || patches[0][0]["path"] != "description" {
						return fmt.Errorf("want one PATCH replacing description, got %v", patches)
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestService_keepRemovedBlockDeleted(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	var mark int
	var rID string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: keepServiceConfig(unmanagedKeep, "a", true, "")},
			{
				PreConfig: func() {
					addPlacement(s)
					rID = fmt.Sprint(findAssignment(s, keepRole1OID, false)["@id"])
					mark = len(requests(s, "PATCH"))
				},
				Config: keepServiceConfig(unmanagedKeep, "a", false, ""),
				Check: checkStub(func() error {
					patches := patchesSince(t, s, mark)
					if len(patches) != 1 || len(patches[0]) != 1 {
						return fmt.Errorf("want one PATCH with one delta, got %v", patches)
					}
					d := patches[0][0]
					values := asList(d["value"])
					if d["modificationType"] != "delete" || d["path"] != "assignment" || len(values) != 1 ||
						fmt.Sprint(values[0].(map[string]any)["@id"]) != rID || len(values[0].(map[string]any)) != 1 {
						return fmt.Errorf("want delete assignment [{@id: %s}], got %v", rID, d)
					}
					if findAssignment(s, keepRole1OID, false) != nil {
						return fmt.Errorf("the removed block's assignment is still stored")
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestService_keepEditedOwnedAssignmentIsDrift(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	var mark int
	var rID string
	cfg := keepServiceConfig(unmanagedKeep, "a", true, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					editService(s, func(body map[string]any) {
						for _, a := range asList(body["assignment"]) {
							if m := a.(map[string]any); targetOID(m) == keepRole1OID {
								m["activation"] = map[string]any{"administrativeStatus": "disabled"}
								rID = fmt.Sprint(m["@id"])
							}
						}
						body["assignment"] = append(asList(body["assignment"]), operatorPlacement())
					})
					mark = len(requests(s, "PATCH"))
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					patches := patchesSince(t, s, mark)
					if len(patches) != 1 || len(patches[0]) == 0 {
						return fmt.Errorf("want one PATCH, got %v", patches)
					}
					want := "assignment[" + rID + "]/activation"
					for _, d := range patches[0] {
						if p, _ := d["path"].(string); !strings.HasPrefix(p, want) {
							return fmt.Errorf("want deltas on %s only, got %s %s", want, d["modificationType"], p)
						}
					}
					if r := findAssignment(s, keepRole1OID, false); r == nil || r["activation"] != nil {
						return fmt.Errorf("the configured assignment is not restored: %v", r)
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestService_keepArchetypeChangedIsDrift(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	cfg := keepServiceConfig(unmanagedKeep, "a", false, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() {
					editService(s, func(body map[string]any) {
						for _, a := range asList(body["assignment"]) {
							if m := a.(map[string]any); targetOID(m) == engArchetypeOID {
								m["targetRef"] = map[string]any{"oid": keepOtherArchetypeOID, "type": "ArchetypeType"}
							}
						}
						body["assignment"] = append(asList(body["assignment"]), operatorPlacement())
					})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					if findAssignment(s, engArchetypeOID, false) == nil {
						return fmt.Errorf("the configured archetype is not restored: %v", serviceAssignments(s))
					}
					if findAssignment(s, keepOtherArchetypeOID, false) != nil {
						return fmt.Errorf("the archetype the operator set is still stored")
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestService_switchOnKeepsUnconfigured(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	rec := &recordedDiags{}
	var mark int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: recordingProviderFactories(t, s, rec),
		Steps: []resource.TestStep{
			{
				Config: keepServiceConfig("", "a", true, ""),
				Check: checkStub(func() error {
					if got := rec.warnings(switchOnSummary); len(got) != 0 {
						return fmt.Errorf("a plan that does not switch to keep warned: %v", got)
					}
					return nil
				}),
			},
			{
				// The refresh before this plan, still strict, puts the
				// placement in state; the plan shows it removed.
				PreConfig: func() {
					addPlacement(s)
					mark = len(requests(s, "PATCH"))
				},
				Config: keepServiceConfig(unmanagedKeep, "a", true, ""),
				Check: checkStub(func() error {
					got := rec.warnings(switchOnSummary)
					if len(got) == 0 {
						return fmt.Errorf("no %q warning on the plan that switches to keep", switchOnSummary)
					}
					for _, g := range got {
						if g != switchOnDetail {
							return fmt.Errorf("warning detail =\n%s\nwant\n%s", g, switchOnDetail)
						}
					}
					if err := noAssignmentDelta(t, s, mark); err != nil {
						return err
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestService_switchOffDeletesNothingUnshown(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	var mark int
	cfgOff := keepServiceConfig("", "a", true, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: keepServiceConfig(unmanagedKeep, "a", true, "")},
			{
				PreConfig: func() {
					addPlacement(s)
					mark = len(requests(s, "PATCH"))
				},
				Config: cfgOff,
				Check: checkStub(func() error {
					if err := noAssignmentDelta(t, s, mark); err != nil {
						return err
					}
					return placementKept(s)
				}),
				// The next refresh is strict: the placement is drift.
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfgOff,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					if findAssignment(s, keepRole1OID, true) != nil {
						return fmt.Errorf("the plan that showed the placement as drift did not remove it")
					}
					return nil
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

// putPlacedService stores the service with the archetype and the
// operator's placement, made outside Terraform.
func putPlacedService(s *mpstub.Server, desc string) {
	s.Put("services", map[string]any{
		"oid": stubServiceOID, "name": "dev-k8s", "description": desc,
		"assignment": []any{archetypeAssignment(engArchetypeOID), operatorPlacement()},
	})
}

func TestService_importThenKeep(t *testing.T) {
	s := newTestStub(t)
	putPlacedService(s, "a")
	oid := stubServiceOID
	cfg := keepServiceConfig(unmanagedKeep, "a", false, "")
	rec := &recordedDiags{}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: recordingProviderFactories(t, s, rec),
		Steps: []resource.TestStep{
			{
				Config:             cfg,
				ResourceName:       keepServiceAddr,
				ImportState:        true,
				ImportStateId:      stubServiceOID,
				ImportStatePersist: true,
			},
			{
				// The first apply after the import switches to keep: it owns
				// the configuration only. The imported state holds the
				// placement, which the plan shows removed, with the warning.
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					got := rec.warnings(switchOnSummary)
					if len(got) == 0 {
						return fmt.Errorf("no %q warning on the first plan after the import", switchOnSummary)
					}
					for _, g := range got {
						if g != switchOnDetail {
							return fmt.Errorf("warning detail =\n%s\nwant\n%s", g, switchOnDetail)
						}
					}
					if err := noAssignmentDelta(t, s, 0); err != nil {
						return err
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestService_adoptKeepsUnconfigured(t *testing.T) {
	s := newTestStub(t)
	putPlacedService(s, "old")
	oid := stubServiceOID
	rec := &recordedDiags{}
	cfg := keepServiceConfig(unmanagedKeep, "a", false, "  adopt_existing = true\n  force_destroy  = true\n")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: recordingProviderFactories(t, s, rec),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: checkStub(func() error {
					want := "midpoint_service services/" + stubServiceOID + " exists and will be adopted; " +
						"applying the configuration will send these changes:\n  replace description"
					got := rec.warnings("Existing object will be adopted")
					if len(got) == 0 || got[0] != want {
						return fmt.Errorf("adoption warning = %q, want %q", got, want)
					}
					if err := noAssignmentDelta(t, s, 0); err != nil {
						return err
					}
					if d := s.Get("services", stubServiceOID)["description"]; d != "a" {
						return fmt.Errorf("description = %v, want the configured one", d)
					}
					return placementKept(s)
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

func TestRole_defaultModeUnchanged(t *testing.T) {
	s := newTestStub(t)
	const addr = "midpoint_role.r"
	cfg := fmt.Sprintf(`
resource "midpoint_role" "r" {
  name      = "r"
  archetype = %q
}
`, engArchetypeOID)
	var oid string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: cfg, Check: captureOID(addr, &oid)},
			{
				PreConfig: func() {
					body := s.Get("roles", oid)
					body["assignment"] = append(asList(body["assignment"]), operatorPlacement())
					s.Put("roles", body)
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					patches := patchesSince(t, s, 0)
					if len(patches) != 1 || len(patches[0]) != 1 || patches[0][0]["modificationType"] != "delete" ||
						patches[0][0]["path"] != "assignment" {
						return fmt.Errorf("want one assignment delete, got %v", patches)
					}
					for _, a := range asList(s.Get("roles", oid)["assignment"]) {
						if a.(map[string]any)["orgRef"] != nil {
							return fmt.Errorf("the out-of-band assignment is still stored")
						}
					}
					return nil
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "roles", &oid),
	})
}

func TestService_switchOnWithNothingUnconfiguredDoesNotWarn(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	rec := &recordedDiags{}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: recordingProviderFactories(t, s, rec),
		Steps: []resource.TestStep{
			{Config: keepServiceConfig("", "a", true, "")},
			{
				Config: keepServiceConfig(unmanagedKeep, "a", true, ""),
				Check: checkStub(func() error {
					if got := rec.warnings(switchOnSummary); len(got) != 0 {
						return fmt.Errorf("switching on with every assignment configured warned: %v", got)
					}
					return nil
				}),
			},
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

// TestService_keepFilterTargetOwnsOneValue checks that a target given by
// filter only owns one assignment on an update: the plan holds the filter,
// the prior state the oid it resolved to, and an operator's assignment to
// that same oid stays unowned.
func TestService_keepFilterTargetOwnsOneValue(t *testing.T) {
	s := newTestStub(t)
	s.Put("roles", map[string]any{"oid": keepRole1OID, "name": "target"})
	oid := stubServiceOID
	var mark int
	block := `
  assignment {
    target {
      type   = "RoleType"
      filter = "name = \"target\""
    }
  }
`
	// operatorRole is the operator's plain assignment of the role the
	// filter selects.
	operatorRole := func() int {
		n := 0
		for _, a := range serviceAssignments(s) {
			ref, _ := a["targetRef"].(map[string]any)
			if targetOID(a) == keepRole1OID && ref["filter"] == nil {
				n++
			}
		}
		return n
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: keepServiceConfig(unmanagedKeep, "a", false, block)},
			{
				PreConfig: func() {
					editService(s, func(body map[string]any) {
						body["assignment"] = append(asList(body["assignment"]), map[string]any{
							"targetRef": map[string]any{"oid": keepRole1OID, "type": "RoleType"},
						})
					})
					mark = len(requests(s, "PATCH"))
				},
				Config: keepServiceConfig(unmanagedKeep, "b", false, block),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					if err := noAssignmentDelta(t, s, mark); err != nil {
						return err
					}
					if n := operatorRole(); n != 1 {
						return fmt.Errorf("the operator's assignment of the filtered role: %d stored, want 1", n)
					}
					return nil
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

// TestService_keepFirstArchetypeLeavesOthers checks that the apply which
// first sets archetype in keep mode deletes no archetype assignment its plan
// did not show: the prior refresh did not own the operator's archetype. The
// next refresh owns every archetype assignment, so the next plan shows it as
// drift and removes it.
func TestService_keepFirstArchetypeLeavesOthers(t *testing.T) {
	s := newTestStub(t)
	oid := stubServiceOID
	var mark int
	cfg := func(archetype bool) string {
		a := ""
		if archetype {
			a = fmt.Sprintf("  archetype = %q\n", engArchetypeOID)
		}
		return fmt.Sprintf(`
resource "midpoint_service" "app" {
  oid                   = %q
  name                  = "dev-k8s"
  unmanaged_assignments = "keep"
%s}
`, stubServiceOID, a)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: stubProviderFactories(t, s),
		Steps: []resource.TestStep{
			{Config: cfg(false)},
			{
				PreConfig: func() {
					editService(s, func(body map[string]any) {
						body["assignment"] = append(asList(body["assignment"]), map[string]any{
							"targetRef": map[string]any{"oid": keepOtherArchetypeOID, "type": "ArchetypeType"},
						})
					})
					mark = len(requests(s, "PATCH"))
				},
				Config: cfg(true),
				Check: checkStub(func() error {
					for _, deltas := range patchesSince(t, s, mark) {
						for _, d := range deltas {
							if d["modificationType"] != "add" && strings.HasPrefix(fmt.Sprint(d["path"]), "assignment") {
								return fmt.Errorf("the apply that sets archetype sent %s %s", d["modificationType"], d["path"])
							}
						}
					}
					if findAssignment(s, engArchetypeOID, false) == nil {
						return fmt.Errorf("the configured archetype is not stored: %v", serviceAssignments(s))
					}
					if findAssignment(s, keepOtherArchetypeOID, false) == nil {
						return fmt.Errorf("the operator's archetype was removed by a plan that did not show it")
					}
					return nil
				}),
				// The next refresh owns every archetype assignment.
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg(true),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(keepServiceAddr, plancheck.ResourceActionUpdate)},
				},
				Check: checkStub(func() error {
					if findAssignment(s, keepOtherArchetypeOID, false) != nil {
						return fmt.Errorf("the plan that showed the operator's archetype as drift did not remove it")
					}
					if findAssignment(s, engArchetypeOID, false) == nil {
						return fmt.Errorf("the configured archetype is gone: %v", serviceAssignments(s))
					}
					return nil
				}),
			},
			refreshIsClean(),
		},
		CheckDestroy: checkGone(s, "services", &oid),
	})
}

// TestService_adoptKeepWithUnknownConfigSaysAssignmentsStay checks the
// adoption warning of a keep-mode plan whose configuration is known only
// during apply: it does not say every unconfigured item is removed.
func TestService_adoptKeepWithUnknownConfigSaysAssignmentsStay(t *testing.T) {
	s := newTestStub(t)
	putPlacedService(s, "old")
	cfg := `
resource "midpoint_role" "other" {
  name = "other"
}
` + keepServiceConfig(unmanagedKeep, "a", false, "  adopt_existing = true\n  identifier     = midpoint_role.other.oid\n")
	assertAdoptionPlan(t, s, cfg, "midpoint_service services/"+stubServiceOID+" exists and will be adopted; "+
		"the configured content is applied as an update. Some configured values are known only during apply, "+
		"so the changes cannot be listed; "+adoptionKeepFallback)
}
