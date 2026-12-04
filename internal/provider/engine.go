package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/client"
	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/delta"
	"github.com/Brokenloop-org/terraform-provider-midpoint/internal/normalize"
)

// engineSpec describes one midPoint object type to the CRUD engine.
type engineSpec struct {
	// RestType is the REST collection type, e.g. "roles".
	RestType string
	// ShortName is the key into the provider's default_options, e.g. "role".
	ShortName string
	// CreateOptions and UpdateOptions are the built-in execution options,
	// used when neither the resource nor default_options set any.
	CreateOptions, UpdateOptions []string
	// ReadOptions are sent on every read, e.g. ["noFetch"] for resources.
	ReadOptions []string
	// MembersCheck returns the REST type and Axiom filter of a search for
	// objects that still reference oid; a delete is refused while it finds
	// any, unless forced. nil means no check. Use roleMembersCheck or
	// shadowsCheck.
	MembersCheck func(oid string) (restType, axiomFilter string)
	// PrepareCreate, when set, returns the body to send for a create in
	// place of the desired body; PrepareDeltas returns the deltas to send in
	// place of those computed against desired (the raw desired body). They
	// change only what goes over the wire: comparison and state use the
	// desired body.
	PrepareCreate func(body map[string]any) map[string]any
	PrepareDeltas func(desired map[string]any, deltas []client.ItemDelta) []client.ItemDelta
}

// objectState is what a resource hands the engine to create an object.
type objectState struct {
	// OID is the configured oid; empty lets midPoint generate one.
	OID           string
	AdoptExisting bool
	ForceDestroy  bool
	// Options is the resource's options attribute: nil when unset, an empty
	// slice for an explicitly empty list (send no options).
	Options []string
	// Body is the desired object body without the type wrapper.
	Body map[string]any
}

// Summaries of what the provider observes after a write midPoint accepted.
const (
	unappliedWriteSummary    = "Write not reflected in midPoint"
	objectStillExistsSummary = "Object still exists after delete"
)

// engine runs create, read, update and delete for one object type and
// enforces the safety rules: no overwrite of an existing object (unless
// adopted), narrow item deltas only, and no delete of a still-referenced
// object unless forced.
//
// The engine never logs or reports object bodies or delta values: they can
// hold secrets.
type engine struct {
	c        *client.Client
	defaults map[string][]string
	spec     engineSpec
	// failOnUnappliedWrite turns the warnings about an update or a delete
	// midPoint accepted but did not visibly apply into errors.
	failOnUnappliedWrite bool
	// partialWarning makes a partial error on a create or update a warning.
	partialWarning bool
	// observe, when set, receives the canonical body of every successful
	// readInto (refresh, import and the read-back after a write), whether
	// or not it differs from the desired body. Resources use it for
	// computed attributes, e.g. a resource's connector_oid.
	observe func(actual map[string]any)
	// raw is the body of the last successful read as midPoint returned it,
	// before canonicalization: what Canonical strips (a cache stamp, say)
	// is still there.
	raw map[string]any
	// ownership, when set, is the keep mode of unmanaged_assignments: only
	// the assignments it claims take part in comparisons and writes. nil is
	// the strict two-way compare.
	ownership *assignmentOwnership
	// refreshSchema makes an update of a resource that changes its connector
	// or connector configuration refresh midPoint's cached resource schema
	// before the other changes are sent (see update).
	refreshSchema bool
}

// assignmentOwnership says which assignments of an object Terraform owns.
type assignmentOwnership struct {
	// Owned holds the canonical assignment values Terraform owns.
	Owned []any
	// Always, when not nil, reports live assignments that are owned whatever
	// Owned says, e.g. the one that stands for the archetype.
	Always func(v map[string]any) bool
}

// scope returns actual, a canonical body, as the engine compares and writes
// it: with ownership, a copy reduced to the assignments Terraform owns (the
// others are never compared, written or reported), else actual itself.
func (e *engine) scope(actual map[string]any) map[string]any {
	if e.ownership == nil {
		return actual
	}
	return delta.KeepOwned(assignmentItem, e.ownership.Owned, actual, e.ownership.Always)
}

// assignmentItem is the item the ownership covers.
const assignmentItem = "assignment"

// keepModeDeltas makes the deltas of a keep-mode update safe to send. They
// were computed against scoped, the actual body reduced to the owned
// assignments, but midPoint applies a whole-item change of assignment to every
// value of it, owned or not. A replace of the whole item (which Compute emits
// to remove the item, or to change a lone value that has no id) becomes a
// delete of each owned value by "@id" plus, when the replace has values, an
// add of them. Any other delta on the item must keep to the owned values: a
// delete is refused unless every value is the "@id" of an owned one. Paths
// into a value (assignment[n]/...) and other items pass through. The error
// holds no values: they can be secrets.
func keepModeDeltas(deltas []client.ItemDelta, scoped map[string]any) ([]client.ItemDelta, error) {
	var ids []any
	owned := map[string]bool{}
	allHaveIDs := true
	for _, v := range asList(scoped[assignmentItem]) {
		m, _ := v.(map[string]any)
		if id := m["@id"]; id != nil {
			ids = append(ids, id)
			owned[fmt.Sprint(id)] = true
		} else {
			allHaveIDs = false
		}
	}

	out := make([]client.ItemDelta, 0, len(deltas)+1)
	for _, d := range deltas {
		if d.Path != assignmentItem {
			out = append(out, d)
			continue
		}
		switch d.ModificationType {
		case "replace":
			if !allHaveIDs {
				return nil, errors.New("unmanaged_assignments = \"keep\" cannot replace the assignments as a whole: an owned assignment has no container id to delete it by")
			}
			if len(ids) > 0 {
				byID := make([]any, len(ids))
				for i, id := range ids {
					byID[i] = map[string]any{"@id": id}
				}
				out = append(out, client.ItemDelta{ModificationType: "delete", Path: assignmentItem, Value: byID})
			}
			if values := asList(d.Value); len(values) > 0 {
				out = append(out, client.ItemDelta{ModificationType: "add", Path: assignmentItem, Value: values})
			}
		case "delete":
			values := asList(d.Value)
			if len(values) == 0 {
				return nil, errors.New("unmanaged_assignments = \"keep\" cannot delete assignments without naming them by container id")
			}
			for _, v := range values {
				if m, ok := v.(map[string]any); !ok || len(m) != 1 || !owned[fmt.Sprint(m["@id"])] {
					return nil, errors.New("unmanaged_assignments = \"keep\" cannot delete an assignment other than an owned one, named by container id")
				}
			}
			out = append(out, d)
		default:
			out = append(out, d)
		}
	}
	return out, nil
}

// newEngine returns the engine for spec using the configured provider.
func newEngine(data *providerData, spec engineSpec) *engine {
	return &engine{c: data.Client, defaults: data.DefaultOptions, failOnUnappliedWrite: data.FailOnUnappliedWrite, partialWarning: data.PartialWarning, spec: spec}
}

// roleMembersCheck finds the objects assigned to oid or holding it in
// roleMembershipRef (members of a role, org, service or archetype).
// AssignmentHolderType is the most general type that defines both items;
// midPoint 4.9 rejects the filter on "objects".
func roleMembersCheck(oid string) (restType, axiomFilter string) {
	q := axiomString(oid)
	return "assignmentHolders", "roleMembershipRef matches (oid = " + q + ") or assignment/targetRef matches (oid = " + q + ")"
}

// shadowsCheck finds the shadows of resource oid.
func shadowsCheck(oid string) (restType, axiomFilter string) {
	return "shadows", "resourceRef matches (oid = " + axiomString(oid) + ")"
}

// axiomString quotes s as an Axiom string literal.
func axiomString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (e *engine) ref(oid string) string {
	return e.spec.RestType + "/" + oid
}

func (e *engine) getOptions() client.GetOptions {
	return client.GetOptions{Options: e.spec.ReadOptions, Exclude: readExcludes}
}

// create adds the object described by st. With an OID (st.OID, or an "oid"
// in st.Body when st.OID is empty) it first reads that OID: when the object
// exists and st.AdoptExisting is false it fails without writing anything;
// when it exists and st.AdoptExisting is true it returns adopted == true
// without writing (the caller then runs update). Without an OID it generates
// a random one. It then POSTs the body with empty items pruned and the oid in
// the body, using the effective create options plus reevaluateSearchFilters
// when the body holds a filter-only reference, and returns the oid.
//
// A partial error (HTTP 250), or a server error after which the object exists
// (see savedDespite), means the object was saved although part of the
// operation failed. The oid then comes back with an error diagnostic (or a
// warning, with on_partial_error = "warning"), and the caller must still
// record the object: otherwise it would be orphaned. A recorded object with an
// error is tainted.
func (e *engine) create(ctx context.Context, st objectState) (oid string, adopted bool, diags diag.Diagnostics) {
	body := pruneEmpty(st.Body)
	oid = st.OID
	if oid == "" {
		oid, _ = body["oid"].(string)
	}
	switch {
	case oid != "":
		_, err := e.c.Get(ctx, e.spec.RestType, oid, e.getOptions())
		switch {
		case err == nil && !st.AdoptExisting:
			diags.AddError("Object already exists",
				fmt.Sprintf("object %s already exists; import it or set adopt_existing = true", e.ref(oid)))
			return "", false, diags
		case err == nil:
			return oid, true, diags
		case !errors.Is(err, client.ErrNotFound):
			diags.AddError("Cannot check for an existing object",
				fmt.Sprintf("reading %s before creating it: %s", e.ref(oid), err))
			return "", false, diags
		}
	default:
		// The provider picks the oid, so that it can find the object when
		// midPoint saves it but answers with an error and no Location (see
		// savedDespite). A random UUID needs no check for an existing object.
		oid = uuid.NewString()
	}
	body["oid"] = oid

	options := effectiveOptions(e.defaults, e.spec.ShortName, st.Options, e.spec.CreateOptions)
	if hasFilterOnlyReference(body) {
		options = withOption(options, optionReevaluateSearchFilters)
	}
	if e.spec.PrepareCreate != nil {
		body = e.spec.PrepareCreate(body)
	}
	tflog.Debug(ctx, "creating midPoint object", map[string]any{"type": e.spec.RestType, "oid": oid, "options": options})
	created, err := e.c.Create(ctx, client.Object{Type: e.spec.RestType, Body: body}, options)
	switch {
	case err == nil:
		return created, false, diags
	case client.IsPartialError(err):
		// A partial error means the object was saved; it has the oid sent.
		if created == "" {
			created = oid
		}
		e.createdWithError(&diags, "Object created with a partial error", created, err)
		return created, false, diags
	}
	saved, checkErr := e.savedDespite(ctx, oid, err)
	switch {
	case saved:
		e.createdWithError(&diags, "Object created despite an error", oid, err)
		return oid, false, diags
	case checkErr != nil:
		diags.AddError("Cannot create object", fmt.Sprintf("creating %s: %s. Whether midPoint saved it anyway cannot be checked (%s); if it did, import %s", e.spec.RestType, err, checkErr, e.ref(oid)))
	default:
		diags.AddError("Cannot create object", fmt.Sprintf("creating %s: %s", e.spec.RestType, err))
	}
	return "", false, diags
}

// createdWithError reports an object that midPoint saved although part of the
// create failed: an error (the object is recorded and tainted), or a warning
// with on_partial_error = "warning".
func (e *engine) createdWithError(diags *diag.Diagnostics, summary, oid string, err error) {
	if e.partialWarning {
		diags.AddWarning(summary,
			fmt.Sprintf("%s was created, but part of the operation failed: %s. It is kept in state; midPoint has to complete what failed, for example by a reconciliation.", e.ref(oid), err))
		return
	}
	diags.AddError(summary,
		fmt.Sprintf("%s was created, but part of the operation failed: %s. It is kept in state and marked tainted, so the next apply replaces it, which also removes any accounts it already has on other resources. Run `terraform untaint` to keep it, or set on_partial_error = \"warning\" on the provider.", e.ref(oid), err))
}

// savedDespite reports whether a create of oid that failed with err saved the
// object anyway; checkErr is set when that cannot be read. midPoint 4.9 saves the focus before provisioning it, so a
// fatal provisioning error answers 502 with no Location for an object that
// exists. Only a server error (5xx) is followed up: a 4xx such as a conflict
// may come from an object that existed before. The object did not exist before
// the create: a configured oid was checked, and a generated one is random.
func (e *engine) savedDespite(ctx context.Context, oid string, err error) (saved bool, checkErr error) {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.Status < 500 || apiErr.Status > 599 {
		return false, nil
	}
	_, getErr := e.c.Get(ctx, e.spec.RestType, oid, e.getOptions())
	switch {
	case getErr == nil:
		return true, nil
	case errors.Is(getErr, client.ErrNotFound):
		return false, nil
	default:
		return false, getErr
	}
}

// hasFilterOnlyReference reports whether body holds a reference with a
// filter and no oid, using the same detection as for update deltas.
func hasFilterOnlyReference(body map[string]any) bool {
	adds := make([]client.ItemDelta, 0, len(body))
	for name, v := range body {
		adds = append(adds, client.ItemDelta{ModificationType: "add", Path: name, Value: v})
	}
	return delta.NeedsFilterReevaluation(adds)
}

// read returns the canonical body (normalize.Canonical) of the object oid.
// found is false when midPoint answers 404 (no diagnostic) and when the read
// fails (an error diagnostic); check diags first.
func (e *engine) read(ctx context.Context, oid string) (actual map[string]any, found bool, diags diag.Diagnostics) {
	obj, err := e.c.Get(ctx, e.spec.RestType, oid, e.getOptions())
	if errors.Is(err, client.ErrNotFound) {
		return nil, false, diags
	}
	if err != nil {
		diags.AddError("Cannot read object", fmt.Sprintf("reading %s: %s", e.ref(oid), err))
		return nil, false, diags
	}
	e.raw = obj.Body
	return normalize.Canonical(e.spec.RestType, obj.Body), true, diags
}

// canonicalPair returns the canonical forms of desired (empty maps, lists
// and nulls pruned first: they never belong in a desired body) and actual.
func (e *engine) canonicalPair(desired, actual map[string]any) (d, a map[string]any) {
	return normalize.Canonical(e.spec.RestType, pruneEmpty(desired)), normalize.Canonical(e.spec.RestType, actual)
}

// reconcile compares desired with actual (either raw or canonical; both are
// canonicalized) and returns whether they are equal and, when not, the item
// deltas that turn actual into desired. err is set when the difference
// cannot be expressed as item deltas. ctx is reserved for logging.
func (e *engine) reconcile(_ context.Context, desired, actual map[string]any) (equal bool, deltas []client.ItemDelta, err error) {
	cd, ca := e.canonicalPair(desired, actual)
	d, a := delta.AlignForType(e.spec.RestType, cd, ca)
	if normalize.Equal(d, a) {
		return true, nil, nil
	}
	// Compute aligns again without the type; the type-aligned pair keeps
	// it from deleting items compared only when configured for the type.
	deltas, err = delta.Compute(d, a)
	return false, deltas, err
}

// update reads the object oid and, when it differs from desired, sends one
// PATCH with the item deltas, using the effective update options (options is
// the resource attribute, nil when unset) plus reevaluateSearchFilters when a
// delta adds a filter-only reference. Nothing is sent when they are equal;
// when they differ but no item delta expresses the difference, nothing is
// sent either and the update fails, naming the differing items.
//
// With ownership set (see scope) the comparison sees only the owned
// assignments, and keepModeDeltas rewrites the deltas before anything else
// (PrepareDeltas included) touches them; a delta it refuses fails the update
// with nothing sent.
//
// With refreshSchema set and connector deltas among them (isConnectorDelta),
// the update runs refreshUpdate instead of the single PATCH.
func (e *engine) update(ctx context.Context, oid string, desired map[string]any, options []string) diag.Diagnostics {
	actual, found, diags := e.read(ctx, oid)
	if diags.HasError() {
		return diags
	}
	if !found {
		diags.AddError("Object not found", fmt.Sprintf("cannot update %s: the object no longer exists in midPoint", e.ref(oid)))
		return diags
	}
	actual = e.scope(actual)
	equal, deltas, err := e.reconcile(ctx, desired, actual)
	if err == nil && !equal && e.ownership != nil {
		// A refused delta is reported with the other errors of computing them.
		deltas, err = keepModeDeltas(deltas, actual)
	}
	if err != nil {
		diags.AddError("Cannot compute the changes", fmt.Sprintf("updating %s: %s", e.ref(oid), err))
		return diags
	}
	if equal {
		return diags
	}
	if len(deltas) == 0 {
		diags.Append(e.noDeltaError(oid, desired, actual))
		return diags
	}

	opts := effectiveOptions(e.defaults, e.spec.ShortName, options, e.spec.UpdateOptions)
	if delta.NeedsFilterReevaluation(deltas) {
		opts = withOption(opts, optionReevaluateSearchFilters)
	}
	if e.refreshSchema {
		if connector, rest := splitConnectorDeltas(deltas); len(connector) > 0 {
			diags.Append(e.refreshUpdate(ctx, oid, desired, connector, rest, opts)...)
			return diags
		}
	}
	diags.Append(e.modify(ctx, oid, desired, deltas, opts, e.partialWarning)...)
	return diags
}

// modify sends deltas (computed against desired) in one PATCH with opts,
// after PrepareDeltas. With partialWarning a partial error is a warning,
// otherwise every error is an error.
func (e *engine) modify(ctx context.Context, oid string, desired map[string]any, deltas []client.ItemDelta, opts []string, partialWarning bool) diag.Diagnostics {
	var diags diag.Diagnostics
	if e.spec.PrepareDeltas != nil {
		deltas = e.spec.PrepareDeltas(desired, deltas)
	}
	paths := make([]string, len(deltas))
	for i, d := range deltas {
		paths[i] = d.ModificationType + " " + d.Path
	}
	tflog.Debug(ctx, "modifying midPoint object", map[string]any{"type": e.spec.RestType, "oid": oid, "deltas": paths, "options": opts})
	if err := e.c.Modify(ctx, e.spec.RestType, oid, deltas, opts); err != nil {
		if partialWarning && client.IsPartialError(err) {
			diags.AddWarning("Object updated with a partial error",
				fmt.Sprintf("updating %s: part of the operation failed: %s. midPoint has to complete what failed, for example by a reconciliation.", e.ref(oid), err))
			return diags
		}
		diags.AddError("Cannot update object", fmt.Sprintf("updating %s: %s", e.ref(oid), err))
	}
	return diags
}

// refreshUpdate updates a resource whose connector or connector
// configuration changes, so that the other changes (schema handling, say)
// can use what the new configuration brings to the resource schema:
//
//  1. the connector deltas, with opts;
//  2. a replace of schema/definition with no value and no options, which
//     drops the schema midPoint cached from the connector. It needs no
//     rawOperation authorization; only when it fails and opts hold "raw" is
//     it retried raw;
//  3. the connection test, which makes midPoint fetch the schema again
//     (it needs authorizationTest on the resource; a 403 names it);
//  4. the rest of the deltas, if any, with opts, sent like a single PATCH.
//
// Any error, a partial one included, or a test that has not passed fails the
// update and sends nothing more.
func (e *engine) refreshUpdate(ctx context.Context, oid string, desired map[string]any, connector, rest []client.ItemDelta, opts []string) diag.Diagnostics {
	diags := e.modify(ctx, oid, desired, connector, opts, false)
	if diags.HasError() {
		return diags
	}
	drop := []client.ItemDelta{{ModificationType: "replace", Path: "schema/definition"}}
	tflog.Debug(ctx, "dropping the cached resource schema", map[string]any{"oid": oid})
	err := e.c.Modify(ctx, e.spec.RestType, oid, drop, nil)
	// A partial error is not a refusal: the clear went through, and the
	// partial error fails the update like any other.
	cause := ""
	if err != nil && !client.IsPartialError(err) && slices.Contains(opts, "raw") {
		tflog.Debug(ctx, "dropping the cached resource schema failed, retrying it raw", map[string]any{"oid": oid, "error": err.Error()})
		cause = fmt.Sprintf(" (without raw: %s)", sentence(err))
		err = e.c.Modify(ctx, e.spec.RestType, oid, drop, []string{"raw"})
	}
	if err != nil {
		diags.AddError("Cannot refresh the resource schema",
			fmt.Sprintf("updating %s: the connector changes were sent, but clearing the cached schema (schema/definition) failed: %s%s", e.ref(oid), sentence(err), cause))
		return diags
	}
	result, err := e.c.TestResource(ctx, oid)
	if err != nil {
		hint := ""
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
			hint = fmt.Sprintf(" The identity the provider authenticates as needs the authorization %s on the resource.", authorizationTest)
		}
		diags.AddError("Resource connection test failed",
			fmt.Sprintf("updating %s: the connector changes were sent and the cached schema cleared, but the connection test could not run: %s.%s The other changes were not sent.", e.ref(oid), sentence(err), hint))
		return diags
	}
	if !result.Passed() {
		diags.AddError("Resource connection test failed",
			fmt.Sprintf("updating %s: the connector changes were sent and the cached schema cleared, but the connection test ended with %s: %s. The other changes were not sent.", e.ref(oid), result.Status, result.Message))
		return diags
	}
	if len(rest) > 0 {
		diags.Append(e.modify(ctx, oid, desired, rest, opts, e.partialWarning)...)
	}
	return diags
}

// sentence returns err's text without a trailing period or space, for
// messages that put it inside a sentence of their own.
func sentence(err error) string {
	return strings.TrimRight(err.Error(), ". ")
}

// authorizationTest is the midPoint authorization the connection test of a
// resource (POST resources/{oid}/test) needs.
const authorizationTest = "http://midpoint.evolveum.com/xml/ns/public/security/authorization-model-3#test"

// isConnectorDelta reports whether a computed delta path changes the
// connector (connectorRef) or its configuration (connectorConfiguration and
// below); container ids are ignored.
func isConnectorDelta(path string) bool {
	p := stripContainerIDs(path)
	return p == "connectorRef" || p == connectorConfigurationItem || strings.HasPrefix(p, connectorConfigurationItem+"/")
}

// splitConnectorDeltas partitions deltas into the connector deltas and the
// rest, each in its original order.
func splitConnectorDeltas(deltas []client.ItemDelta) (connector, rest []client.ItemDelta) {
	for _, d := range deltas {
		if isConnectorDelta(d.Path) {
			connector = append(connector, d)
		} else {
			rest = append(rest, d)
		}
	}
	return connector, rest
}

// noDeltaError reports a difference between desired and actual that no item
// delta expresses. It is an error so that an apply never succeeds with nothing
// sent. No body is known to get here: the one case found, an empty list stored
// in midPoint, is not a difference (normalize.Canonical drops it).
func (e *engine) noDeltaError(oid string, desired, actual map[string]any) diag.Diagnostic {
	items := "the object"
	if names := e.differingItems(desired, actual); len(names) > 0 {
		items = strings.Join(names, ", ")
	}
	return diag.NewErrorDiagnostic("Change not sent to midPoint",
		fmt.Sprintf("%s: the configuration differs from midPoint in %s but no item delta can express the change; "+
			"nothing was sent. This is a bug in the provider; please report it.", e.ref(oid), items))
}

// delete removes the object oid. Unless force is set, a spec with a
// MembersCheck first searches (raw, at most membersSearchLimit results) for
// objects that still reference it and refuses while any exist. An object
// that is already gone is a success.
func (e *engine) delete(ctx context.Context, oid string, force bool) diag.Diagnostics {
	var diags diag.Diagnostics
	if e.spec.MembersCheck != nil && !force {
		typ, filter := e.spec.MembersCheck(oid)
		objs, total, err := e.c.Search(ctx, typ, filter, membersSearchLimit, membersSearchOptions)
		if err != nil {
			diags.AddError("Cannot check for references",
				fmt.Sprintf("cannot delete %s: searching for objects that still reference it: %s", e.ref(oid), err))
			return diags
		}
		if total > 0 || len(objs) > 0 {
			diags.AddError("Object still referenced", membersMessage(e.ref(oid), objs, total))
			return diags
		}
	}
	if err := e.c.Delete(ctx, e.spec.RestType, oid, nil); err != nil {
		if !errors.Is(err, client.ErrNotFound) {
			diags.AddError("Cannot delete object", fmt.Sprintf("deleting %s: %s", e.ref(oid), err))
		}
		return diags
	}
	// midPoint answers a delete held for approval like a completed one. The
	// delete itself succeeded, so a failed check is not a failed delete.
	_, found, readDiags := e.read(ctx, oid)
	if readDiags.HasError() || !found {
		return diags
	}
	detail := fmt.Sprintf("midPoint accepted the delete of %s, but the object still exists. A possible cause is that the delete is waiting on approval; check midPoint.", e.ref(oid))
	if e.failOnUnappliedWrite {
		diags.AddError(objectStillExistsSummary, detail+" The object stays in state.")
	} else {
		diags.AddWarning(objectStillExistsSummary, detail+" Terraform no longer tracks it: if midPoint keeps it, it stays there unmanaged.")
	}
	return diags
}

// refuseAdopted returns an error when the object oid was adopted (its prior
// state has adopt_existing = true) and force is not set: an adopted object
// (typically a midPoint built-in) is not Terraform's to delete. Removing it
// from state with a removed block (destroy = false) leaves it in midPoint.
func (e *engine) refuseAdopted(oid string, adopted, force bool) diag.Diagnostics {
	var diags diag.Diagnostics
	if adopted && !force {
		diags.AddError("Adopted object not deleted",
			fmt.Sprintf("%s was adopted from midPoint; refusing to delete it. Remove it from state with a "+
				"`removed { lifecycle { destroy = false } }` block, or set force_destroy = true to delete it anyway.", e.ref(oid)))
	}
	return diags
}

// membersMessage explains a refused delete. total is the server's count, or
// -1 when it reported none (then len(objs) is a lower bound).
func membersMessage(ref string, objs []client.Object, total int) string {
	count := fmt.Sprintf("%d objects", max(total, len(objs)))
	if total < 0 {
		count = fmt.Sprintf("at least %d objects", len(objs))
	}
	first := ""
	if len(objs) > 0 {
		names := make([]string, len(objs))
		for i, o := range objs {
			names[i] = objectName(o)
		}
		first = " (first: " + strings.Join(names, ", ") + ")"
	}
	return fmt.Sprintf("cannot delete %s: %s still reference it%s; set force_destroy = true to delete anyway", ref, count, first)
}

// objectName is an object's name (string or polystring), else its oid.
func objectName(o client.Object) string {
	switch n := o.Body["name"].(type) {
	case string:
		return n
	case map[string]any:
		if s, ok := n["orig"].(string); ok {
			return s
		}
	}
	return o.OID
}

// readInto reads the object oid and compares it with desired. found is false
// when the object is gone (the resource removes itself from state) or the
// read failed (an error diagnostic; check diags first). When they are equal
// nothing else happens. When they differ:
//
//   - afterWrite (right after create or update): a warning names the
//     differing top-level items; midPoint's response cannot say why they
//     differ (an update held for approval answers like a completed one).
//     setFromActual is not called, so the state keeps the configured values
//     and the next plan shows the difference;
//   - otherwise (refresh, import): setFromActual receives the canonical
//     actual body so the resource can surface the drift.
//
// With ownership set (see scope) the compare, observe and setFromActual see
// only the owned assignments; e.raw stays the whole body.
func (e *engine) readInto(ctx context.Context, oid string, desired map[string]any, afterWrite bool, setFromActual func(actual map[string]any)) (found bool, diags diag.Diagnostics) {
	actual, found, diags := e.read(ctx, oid)
	if diags.HasError() || !found {
		return found, diags
	}
	actual = e.scope(actual)
	if e.observe != nil {
		e.observe(actual)
	}
	cd, ca := e.canonicalPair(desired, actual)
	d, a := delta.AlignForType(e.spec.RestType, cd, ca)
	if normalize.Equal(d, a) {
		return true, diags
	}
	if afterWrite {
		items := "the object"
		if names := differingItems(d, a); len(names) > 0 {
			items = strings.Join(names, ", ")
		}
		diags.AddWarning(unappliedWriteSummary, fmt.Sprintf("midPoint accepted the write to %s, but the object read back differs from the configuration in %s. "+
			"Possible causes: the change is waiting on approval, or midPoint normalized the value; check midPoint. "+
			"The next plan will show this difference; applying it again while an approval is pending can open another approval request.", e.ref(oid), items))
		return true, diags
	}
	setFromActual(actual)
	return true, diags
}

// readAfterWrite reads the object oid back right after a write and compares
// it with desired, keeping the configured state (readInto with afterWrite;
// a difference is the readInto warning).
//
// created says the write was a create or an adoption and the resource has
// already recorded the object in state. A read-back failure (transport or
// API error, or the object not found) is then a warning: an error would
// taint the object, and the next apply would replace it, deleting an object
// that was written successfully (or a built-in that was adopted). The next
// refresh reconciles the state. After an update (created false) the
// failures stay errors; a failed update does not taint.
func (e *engine) readAfterWrite(ctx context.Context, oid string, desired map[string]any, created bool) diag.Diagnostics {
	found, diags := e.readInto(ctx, oid, desired, true, func(map[string]any) {})
	if !found && !diags.HasError() {
		diags.AddError("Object not found after write",
			fmt.Sprintf("%s was written but cannot be read back", e.ref(oid)))
	}
	if !created && e.failOnUnappliedWrite {
		diags = unappliedWriteAsError(diags)
	}
	if !created || !diags.HasError() {
		return diags
	}
	var out diag.Diagnostics
	for _, d := range diags {
		if d.Severity() != diag.SeverityError {
			out.Append(d)
			continue
		}
		out.AddWarning(d.Summary(), fmt.Sprintf("%s. %s was written and is kept in state with the configured values; the next refresh reconciles it with midPoint.",
			strings.TrimSuffix(d.Detail(), "."), e.ref(oid)))
	}
	return out
}

// unappliedWriteAsError returns diags with the unapplied-write warning as an
// error.
func unappliedWriteAsError(diags diag.Diagnostics) diag.Diagnostics {
	var out diag.Diagnostics
	for _, d := range diags {
		if d.Severity() == diag.SeverityWarning && d.Summary() == unappliedWriteSummary {
			out.AddError(d.Summary(), d.Detail())
			continue
		}
		out.Append(d)
	}
	return out
}

// hasUnappliedWriteError reports whether fail_on_unapplied_write turned an
// update's read-back difference into an error. The write did not visibly
// apply, so the resource keeps the prior state.
func hasUnappliedWriteError(diags diag.Diagnostics) bool {
	for _, d := range diags.Errors() {
		if d.Summary() == unappliedWriteSummary {
			return true
		}
	}
	return false
}

// differingItems lists the top-level items in which desired and actual
// (either raw or canonical) differ once canonicalized and aligned.
func (e *engine) differingItems(desired, actual map[string]any) []string {
	cd, ca := e.canonicalPair(desired, actual)
	return differingItems(delta.AlignForType(e.spec.RestType, cd, ca))
}

// differingItems lists, sorted, the top-level items (not "@" annotations)
// whose values differ between two aligned canonical bodies.
func differingItems(d, a map[string]any) []string {
	var names []string
	for k, v := range d {
		if !strings.HasPrefix(k, "@") && !normalize.Equal(v, a[k]) {
			names = append(names, k)
		}
	}
	for k, v := range a {
		if _, seen := d[k]; !seen && !strings.HasPrefix(k, "@") && !normalize.Equal(nil, v) {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	return names
}

// pruneEmpty returns a copy of m without nulls, empty maps and empty lists,
// recursively (a map or list that becomes empty is removed too). A desired
// body never holds empty items: delta.Compute sends nothing for an empty
// desired list against a missing actual one while normalize.Equal reports
// them unequal. A nil m yields an empty map.
func pruneEmpty(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if pv, keep := pruneValue(v); keep {
			out[k] = pv
		}
	}
	return out
}

func pruneValue(v any) (any, bool) {
	switch t := v.(type) {
	case nil:
		return nil, false
	case map[string]any:
		p := pruneEmpty(t)
		return p, len(p) > 0
	case []any:
		out := make([]any, 0, len(t))
		for _, e := range t {
			if pe, keep := pruneValue(e); keep {
				out = append(out, pe)
			}
		}
		return out, len(out) > 0
	default:
		return v, true
	}
}

// adoptionMaxChanges caps the changes the adoption warning lists.
const adoptionMaxChanges = 20

// adoptionKeepFallback ends the adoption warning whose changes cannot be
// listed in keep mode.
const adoptionKeepFallback = `items the configuration leaves out are removed, except unconfigured assignments, which stay ` +
	`(unmanaged_assignments = "keep"; while archetype or holder_type is set, other archetype or holderType ` +
	`assignments are removed).`

// adoptionWarning is the detail of the plan-time warning for adopting the
// existing object oid, read as actual, with the configured body desired
// (nil when it is not known at plan time). It lists the item deltas the
// adoption's update will send, one "<modificationType> <path>" line each,
// without values: they can hold secrets. A replace without a value removes
// the item and says so. When the changes cannot be computed it falls back to
// a generic sentence. With ownership set (see scope) the changes are those
// against the owned assignments only, as keepModeDeltas rewrites them. keeps
// says the plan keeps unconfigured assignments (unmanaged_assignments =
// "keep") when no ownership is set: the generic sentence then says so.
func (e *engine) adoptionWarning(ctx context.Context, address, oid string, desired, actual map[string]any, keeps bool) string {
	lead := fmt.Sprintf("%s %s exists and will be adopted", address, e.ref(oid))
	if desired == nil {
		lead += "; the configured content is applied as an update. Some configured values are known " +
			"only during apply, so the changes cannot be listed; "
		if e.ownership != nil || keeps {
			return lead + adoptionKeepFallback
		}
		return lead + "items the configuration leaves out are removed."
	}
	if e.ownership != nil {
		// actual is the body as midPoint returned it; scope takes a canonical one.
		actual = e.scope(normalize.Canonical(e.spec.RestType, actual))
	}
	equal, deltas, err := e.reconcile(ctx, desired, actual)
	if err == nil && !equal && e.ownership != nil {
		// What the update will really send (see update).
		deltas, err = keepModeDeltas(deltas, actual)
	}
	if err != nil {
		return lead + "; the configured content is applied as an update"
	}
	if equal || len(deltas) == 0 {
		return lead + "; applying the configuration will send no changes."
	}
	lines := make([]string, 0, min(len(deltas), adoptionMaxChanges)+1)
	for i, d := range deltas {
		if i == adoptionMaxChanges {
			lines = append(lines, fmt.Sprintf("and %d more", len(deltas)-adoptionMaxChanges))
			break
		}
		line := d.ModificationType + " " + d.Path
		if d.ModificationType == "replace" && d.Value == nil {
			line += " (removes it)"
		}
		lines = append(lines, "  "+line)
	}
	return lead + "; applying the configuration will send these changes:\n" + strings.Join(lines, "\n")
}
