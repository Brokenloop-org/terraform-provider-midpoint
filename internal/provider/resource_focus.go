package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/delta"
)

// focusRootTypes are the midPoint types of the role-like resources, by name.
var focusRootTypes = map[string]string{
	"role": "RoleType", "service": "ServiceType", "org": "OrgType", "archetype": "ArchetypeType",
}

// focusState is implemented by the pointer to each resource's state struct,
// which embeds focusModel and maps the kind-specific attributes.
type focusState interface {
	model() focusModel
	setModel(focusModel)
}

// newFocusResource returns a role-like resource of kind on the shared typed
// lifecycle. S is the resource's state struct and P its pointer type;
// attributes are the kind-specific schema attributes.
func newFocusResource[S any, P interface {
	*S
	focusState
}](kind focusKind, attributes map[string]schema.Attribute) resource.Resource {
	return &typedResource[S]{
		name:   kind.Name,
		spec:   kind.Spec,
		schema: focusSchema(kind, attributes),
		checks: focusSchemaChecks(kind, focusRootTypes[kind.Name]),
		toBody: func(ctx context.Context, s *S, create, raw bool) (map[string]any, diag.Diagnostics) {
			// Only the create body writes the computed archetype references.
			return focusToBody(ctx, P(s).model(), kind, create && raw)
		},
		fromBody: func(ctx context.Context, s *S, actual map[string]any) diag.Diagnostics {
			m, diags := focusFromBody(ctx, actual, P(s).model(), kind)
			P(s).setModel(m)
			return diags
		},
		// The oid of a target configured by filter only is computed: the
		// oid midPoint resolved the filter to.
		observe: func(s *S, actual map[string]any) {
			m := P(s).model()
			resolveTargetOIDs(kind.Spec.RestType, &m, actual)
			P(s).setModel(m)
		},
		bodyModel: func(ctx context.Context, s *S, config tfsdk.Config) (*S, diag.Diagnostics) {
			m, diags := withoutComputedTargetOIDs(ctx, P(s).model(), config)
			out := *s
			P(&out).setModel(m)
			return &out, diags
		},
		ownership: func(ctx context.Context, op ownershipOp, plan, prior *S) (*assignmentOwnership, diag.Diagnostics) {
			ownedFrom, alwaysFrom := ownershipModels[S, P](op, plan, prior)
			if len(ownedFrom) == 0 {
				return nil, nil
			}
			models := func(ss []*S) []focusModel {
				out := make([]focusModel, 0, len(ss))
				for _, s := range ss {
					out = append(out, P(s).model())
				}
				return out
			}
			return splitFocusOwnership(ctx, kind, models(ownedFrom), models(alwaysFrom))
		},
		planUpdate: func(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
			warnSwitchToKeep[S, P](ctx, kind, req, resp)
		},
		validate: func(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
			// A dynamic block whose for_each is not known yet leaves the
			// whole list unknown; it is validated once known.
			for _, block := range []string{"assignment", "inducement"} {
				var l types.List
				resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(block), &l)...)
				if l.IsUnknown() {
					return
				}
			}
			var s S
			resp.Diagnostics.Append(req.Config.Get(ctx, &s)...)
			if resp.Diagnostics.HasError() {
				return
			}
			resp.Diagnostics.Append(validateFocus(ctx, P(&s).model(), kind)...)
		},
	}
}

// ownershipModels are the models whose assignments Terraform owns for op
// (see typedResource.ownership), owned, and those that turn on the
// archetype and holder_type ownership (assignmentOwnership.Always), always;
// none for the strict two-way compare:
//
//   - opRead: the prior state, when it keeps unmanaged assignments;
//   - opCreate and opPlan: the plan, when it keeps them;
//   - opUpdate: the plan alone when it switches to keep, so that what the
//     strict mode had put in state is not owned; else, when the prior state
//     keeps them, the plan and the prior state, so that a removed block is
//     deleted and switching off deletes nothing its plan did not show, with
//     always from the prior state only: the refresh behind the plan did not
//     own the archetype assignments that first setting archetype or
//     holder_type would, so the apply leaves them (the next plan shows them
//     as drift).
func ownershipModels[S any, P interface {
	*S
	focusState
}](op ownershipOp, plan, prior *S) (owned, always []*S) {
	keeps := func(s *S) bool { return s != nil && keepsUnmanaged(P(s).model()) }
	switch {
	case op == opRead && keeps(prior):
		return []*S{prior}, []*S{prior}
	case (op == opCreate || op == opPlan) && keeps(plan):
		return []*S{plan}, []*S{plan}
	case op == opUpdate && keeps(plan) && !keeps(prior):
		return []*S{plan}, []*S{plan}
	case op == opUpdate && keeps(prior):
		return []*S{plan, prior}, []*S{prior}
	}
	return nil, nil
}

// switchToKeepSummary and switchToKeepDetail are the warning on a plan that
// switches unmanaged_assignments to "keep" and shows assignments removed.
const (
	switchToKeepSummary = "Unconfigured assignments stay in midPoint"
	switchToKeepDetail  = `unmanaged_assignments is switching to "keep": the assignments this plan shows as removed are not ` +
		`in the configuration; they stay in midPoint and are no longer tracked. Only the configured assignments are ` +
		`Terraform's from this apply on.`
)

// warnSwitchToKeep warns on the plan of an update that switches
// unmanaged_assignments to "keep" when the prior state holds assignments the
// plan does not: the plan shows them removed, but the apply owns the plan's
// only and leaves them in midPoint. A configuration with unknown values is
// not checked (focusOwnership would read an unknown archetype as unset).
func warnSwitchToKeep[S any, P interface {
	*S
	focusState
}](ctx context.Context, kind focusKind, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.Config.Raw.IsFullyKnown() {
		return
	}
	var plan, prior S
	var diags diag.Diagnostics
	diags.Append(req.Plan.Get(ctx, &plan)...)
	diags.Append(req.State.Get(ctx, &prior)...)
	if diags.HasError() || !keepsUnmanaged(P(&plan).model()) || keepsUnmanaged(P(&prior).model()) {
		return
	}
	// A body error is reported by the apply; the warning is skipped.
	planned, d := withoutComputedTargetOIDs(ctx, P(&plan).model(), req.Config)
	diags.Append(d...)
	if diags.HasError() {
		return
	}
	owned, d := focusOwnership(ctx, kind, planned)
	diags.Append(d...)
	held, d := focusOwnership(ctx, kind, P(&prior).model())
	diags.Append(d...)
	if diags.HasError() {
		return
	}
	kept := delta.KeepOwned(assignmentItem, owned.Owned, map[string]any{assignmentItem: held.Owned}, owned.Always)
	if len(asList(kept[assignmentItem])) < len(held.Owned) {
		resp.Diagnostics.AddWarning(switchToKeepSummary, switchToKeepDetail)
	}
}

// focusSchema is the schema of the role-like resource of kind, with the
// kind-specific attributes.
func focusSchema(kind focusKind, attributes map[string]schema.Attribute) schema.Schema {
	str := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Description: desc, Optional: true}
	}
	attrs := map[string]schema.Attribute{
		"name":            schema.StringAttribute{Description: "Object name.", Required: true},
		"display_name":    str("Display name (displayName)."),
		"description":     str("Description."),
		"identifier":      str("Identifier."),
		"lifecycle_state": str("Lifecycle state (lifecycleState), e.g. active, draft, proposed."),
		"risk_level":      str("Risk level (riskLevel)."),
		"requestable":     schema.BoolAttribute{Description: "Whether users can request it.", Optional: true},
		"delegable":       schema.BoolAttribute{Description: "Whether its holders can delegate it.", Optional: true},
		"archetype": str("OID of the archetype, written as an assignment to it. On read that assignment is shown here " +
			"(after an import, or when archetype was set); do not also write it as an assignment block."),
		"unmanaged_assignments": schema.StringAttribute{
			Description: "\"keep\": assignments in midPoint that the configuration does not hold (for example made by operators " +
				"in the GUI) are not drift and are never changed or deleted; the configured ones, archetype and holder_type stay " +
				"managed. Unset or \"remove\": every unconfigured assignment is drift and removed. Covers assignment only, not " +
				"inducement. See Drift semantics in the README.",
			Optional:   true,
			Validators: []validator.String{stringvalidator.OneOf(unmanagedRemove, unmanagedKeep)},
		},
		"extension": schema.DynamicAttribute{
			Description: "Schema extension items, e.g. { costCenter = \"CC-123\" }. Values are scalars or lists. Each item " +
				"must be defined by a midPoint schema extension: midPoint rejects an undefined item on a write that is not " +
				"raw, and a raw write stores it undefined, returned as \"#costCenter\", which never matches the configuration.",
			Optional: true,
		},
		"extra": schema.DynamicAttribute{
			Description: "Other midPoint items, merged at the object root, in midPoint naming (camelCase, as in the " +
				"REST API), e.g. yamldecode(file(\"extra.yaml\")). An item must not also be set by a typed attribute; " +
				"assignment and inducement values here are added to the blocks (they hold the values a block cannot express).",
			Optional: true,
		},
	}
	for k, v := range attributes {
		attrs[k] = v
	}
	return typedSchema(kind.Spec, kind.Description, attrs, map[string]schema.Block{
		"assignment": assignmentBlock("An assignment (membership, archetype, org)."),
		"inducement": assignmentBlock("An inducement: what holders of this object get."),
		"activation": schema.SingleNestedBlock{
			Description: "Activation. Other activation items (validity) go in extra.",
			Attributes: map[string]schema.Attribute{
				"administrative_status": str("Administrative status (administrativeStatus): enabled, disabled or archived."),
			},
		},
	})
}
