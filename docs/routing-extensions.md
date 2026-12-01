# Routing extension configuration and downgrade notes

This build accepts the routing-extension fields in `router.json` version 6 and 7
without changing the document version. They are optional and absent until a user
saves them. The format identity adds the `+routing-ext-v1` suffix.

Defaults when a field is absent:

| Field | Default |
| --- | --- |
| `first_token_timeout` | off, 45 s, 200000 input tokens |
| `failover_patience_seconds` | 60 |
| `image_fallback` | `describe`; a describe mode without a describer behaves as `note` |
| `pricing.cny_per_usd` | 7.2 |
| provider `first_token_timeout_exempt` | false |
| provider `upstream_stream` | `follow` |
| provider `billing` | `auto`, multiplier 1 |
| model `price` | no custom price |
| route `first_token_timeout` | `inherit` |

The new features stay off until `GET /api/v3/routing/extensions` reports them
as true. In this build `instance_allocation_groups` is true and the other feature
flags are false; `allocation_modes` is empty because the four new allocation mode
values are accepted and stored but still execute through the sequential
scheduler. `instance_allocation_groups` permits an allocation group with explicit
`spec_mode` `min`/`max` and direct `{provider, model}` members; without it an
older GUI must keep authoring only the legacy allocation form.

## Downgrade

- Database migration `017` is one-way. Once a new Core opens a database, an
  older Core refuses that schema. Stop Core, back up the configuration and state
  directory before upgrading.
- `router.json` rejects unknown fields. After saving any routing-extension field
  in this build, an older Core cannot read the document. Clear those settings in
  the new GUI before downgrading.
- Allocation group `mode` can now contain `quota_first`, `pace`, `fastest` or
  `weighted`. An older GUI reports a decode error instead of silently dropping
  the value; upgrade GUI and Core together.
