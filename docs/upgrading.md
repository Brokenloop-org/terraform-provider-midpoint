# Upgrading

## To v0.4.2

v0.4.2 breaks nothing. It makes `refresh_schema = "on_connector_change"` work
for an identity without the `rawOperation` authorization.

### Refreshing the resource schema without the raw option

v0.4.1 cleared the cached `schema/definition` with a raw write, which midPoint
refuses for an identity without `rawOperation` ("not authorized for operation
...#rawOperation"). v0.4.2 clears it without options. Only when that is refused
and the update options include `raw` is the clear retried raw.

The identity the provider authenticates as needs, on the resources it manages:

- `http://midpoint.evolveum.com/xml/ns/public/security/authorization-model-3#modify`
  for the changes and the clear;
- `http://midpoint.evolveum.com/xml/ns/public/security/authorization-model-3#test`
  for the connection test, which fetches the new schema.

A connection test refused with HTTP 403 now names the `#test` authorization in
the error. The test stays necessary: the provider reads resources with
`noFetch`, and on midPoint 4.9, 4.10 and 4.11 nothing fetches the cleared
schema before the other changes are sent unless something else (the GUI, a
task, a read without `noFetch`) happens to use the resource in between.

## To v0.4.1

v0.4.1 breaks nothing. It fixes how a changed connector property is sent and
adds one opt-in attribute, `refresh_schema`, to `midpoint_resource`. A
configuration that applied cleanly plans no change.

### Connector properties named like midPoint items

A change to a property under `connector_configuration.configurationProperties`
is now addressed in the connector namespace configured as `"@ns"`. Before, a
property named like a midPoint item, such as `mapping`, was taken for that item
and the update failed with "PrismPropertyValueImpl cannot be cast to
PrismContainerValue". Nothing to change in the configuration; a resource without
`"@ns"` is sent as before.

### Refreshing the resource schema on a connector change

Some connectors build their schema from their configuration: a new
configuration brings new object classes or attributes. midPoint keeps the schema
it cached until something refreshes it, so schema handling that uses the new
classes or attributes failed in the same apply ("No definition found ..." or
"Definition of attribute ... not found"), and the schema had to be refreshed by
hand between two applies. Set `refresh_schema = "on_connector_change"` to have
one apply send the connector changes, refresh the schema (clear the cached
`schema/definition` and run the connection test) and then send the rest:

```hcl
resource "midpoint_resource" "app" {
  # ...
  refresh_schema = "on_connector_change"
}
```

A connection test that does not pass fails the apply, and the other changes are
not sent. The attribute cannot be combined with a static `schema.definition`.

## To v0.4.0

v0.4.0 breaks nothing. It adds one opt-in attribute, `unmanaged_assignments`,
to `midpoint_service`, `midpoint_role`, `midpoint_org` and `midpoint_archetype`.
Without it the provider behaves as in v0.3.0, and a configuration that applied
cleanly plans no change.

### Keeping assignments made in midPoint

An operator can assign a role to a service in the midPoint GUI, for example to
place it on an org. By default the provider treats every assignment the
configuration does not hold as drift, so the next update of the service deletes
it. Set `unmanaged_assignments = "keep"` to leave such assignments alone. See
[Drift semantics](../README.md#drift-semantics) for what Terraform then owns.

```hcl
resource "midpoint_service" "app" {
  name                  = "app"
  archetype             = "00000000-0000-0000-0000-000000000329" # Application
  unmanaged_assignments = "keep"
}
```

#### From `ignore_changes = [assignment]`

`lifecycle { ignore_changes = [assignment] }` only half works for this: an
assignment added between the plan and the apply is still deleted, and refresh
still writes every live assignment into state. To move to the attribute, set
`unmanaged_assignments = "keep"` and drop `assignment` from `ignore_changes` in
the same change:

```hcl
resource "midpoint_service" "app" {
  name                  = "app"
  archetype             = "00000000-0000-0000-0000-000000000329" # Application
  unmanaged_assignments = "keep"

  # Removed: lifecycle { ignore_changes = [assignment] }
}
```

Keep `assignment` in `ignore_changes` and the plan holds the blocks from state,
so every assignment in state, the operators' included, becomes yours.

The one plan of that change shows the assignments in state that the
configuration does not hold as removed from state, with the warning
"Unconfigured assignments stay in midPoint". The apply leaves them in midPoint
and stops tracking them. The apply owns only the assignments in the
configuration, so removing an assignment block in that same change leaves its
assignment in midPoint too. Remove the block in a later change, after this
apply, to delete it. The same holds for the first apply after you import an
object with `"keep"` configured.

Two edges to know:

- A configured assignment claims any live assignment with the same target (or
  construction), `order`, `orgRef` and `tenantRef`, including an identical one
  an operator made. Terraform edits it in place and deletes it when you remove
  the block.
- If an operator edits the target, `order`, `orgRef` or `tenantRef` of an
  assignment you own, midPoint now holds one that is not yours. It leaves state,
  the plan adds the configured assignment again, and midPoint ends up with both.

## To v0.3.0

v0.3.0 breaks configuration in two ways. Read this before you upgrade.

A `~> 0.2` version constraint allows 0.3, so the next `terraform init -upgrade`
can bring in these changes. To stay on 0.2 until you are ready, use `~> 0.2.0`.

### `connector` and `schema` are blocks

Every `midpoint_resource` configuration has to change once. Remove the `=`:

```hcl
# Up to v0.2.0
resource "midpoint_resource" "csv" {
  name = "HR"
  connector = {
    type    = "com.evolveum.polygon.connector.csv.CsvConnector"
    version = "2.8"
  }
  schema = {
    generation_constraints = { generateObjectClass = ["ri:AccountObjectClass"] }
  }
}

# From v0.3.0
resource "midpoint_resource" "csv" {
  name = "HR"
  connector {
    type    = "com.evolveum.polygon.connector.csv.CsvConnector"
    version = "2.8"
  }
  schema {
    generation_constraints = { generateObjectClass = ["ri:AccountObjectClass"] }
  }
}
```

If the value comes from a variable, as in `connector = var.connector`, spell
out the attributes it holds. If it can be null, as in `schema = var.schema`, use
a `dynamic` block, which writes nothing when the list is empty:

```hcl
resource "midpoint_resource" "csv" {
  name = "HR"
  connector {
    type    = var.connector.type
    version = var.connector.version
  }
  dynamic "schema" {
    for_each = var.schema == null ? [] : [var.schema]
    content {
      generation_constraints = schema.value.generation_constraints
    }
  }
}
```

The old form fails with a Terraform error. An unknown key in these blocks now
fails `terraform validate`; before, Terraform dropped it without a word. Existing
state carries over: with the block form, a resource applied by v0.2.0 plans no
changes.

### Invalid items fail the plan

The provider now checks free-form attributes such as `extra`, `schema_handling`
and `body` against the schema of the server's midPoint version. An unknown key, or
a value that cannot be right, fails `terraform plan`. A configuration that used to
plan can fail after the upgrade, because of settings that were doing nothing all
along. For example:

```
Error: Invalid midPoint item

extra: descripton is not an item of RoleType in midPoint 4.9. Fix it, or set
on_invalid_item = "warning" if this midPoint version accepts it.
```

Fix the item. If the check is wrong for your server, or you need time to clean
up, set the way out in the provider block:

```hcl
provider "midpoint" {
  on_invalid_item = "warning"
}
```

Two things to know:

- **Items midPoint itself marks as removed or moved now fail the plan.** midPoint
  can still read some of them and only warn. They are not in its schema, so the
  provider treats them as unknown keys. Move them to their new place, or use
  `on_invalid_item = "warning"` until you have.
- **Keys inside references such as `targetRef` are not checked.** A typo there
  still passes the plan and is left to midPoint.

[What is checked and what is not](compatibility.md#invalid-item-checks).

### midPoint 4.11

If you run midPoint 4.11, see
[4.11 differences found](compatibility.md#411-differences-found).

### Licence

Releases up to v0.2.0 were released under the Apache License 2.0. From v0.3.0 on,
the provider is under the European Union Public Licence 1.2 (EUPL-1.2).
