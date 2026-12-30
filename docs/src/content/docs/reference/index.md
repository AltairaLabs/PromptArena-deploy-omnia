---
title: Reference
description: API and configuration reference for the Omnia adapter
---

This section contains detailed reference documentation for the Omnia deploy adapter.

## Contents

- [Configuration Reference](/reference/configuration/) -- complete JSON Schema and field-by-field documentation for all adapter configuration options.
- [Resource Types](/reference/resource-types/) -- the five managed Kubernetes resource types, their naming conventions, payload structures, and API operations.

## Adapter metadata

The adapter reports the following metadata via the `GetProviderInfo` operation:

| Field | Value |
|---|---|
| Name | `omnia` |
| Capabilities | `plan`, `apply`, `destroy`, `status`, `login`, `partial_apply_state`, `sessions` |
| Config schema | See [Configuration Reference](/reference/configuration/) |

The `import` capability is not yet supported.

`partial_apply_state` means a failed apply returns a state the CLI can save in place of the stored one. That state keeps the prior resources the apply never reached, records what it created or updated, and leaves out any resource whose create failed. When it learns nothing new, it returns the prior state unchanged. See [State after a failed apply](/explanation/resource-lifecycle/#state-after-a-failed-apply).

`sessions` means the adapter can read recorded sessions, so `promptarena generate --source omnia` can turn them into scenarios. See [Generate scenarios from recorded sessions](/how-to/configure/#generate-scenarios-from-recorded-sessions).
