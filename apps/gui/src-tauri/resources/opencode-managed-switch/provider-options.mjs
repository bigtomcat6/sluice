/**
 * Private per-request bridge headers for the managed provider route.
 *
 * The context hook writes only `{handle, epoch}` into request provider options.
 * The provider resolves the handle through the in-process binding registry and
 * adds the bridge-only bearer/scope/binding/request headers. No target, token,
 * account or trusted claim is read from caller options.
 */

import { getBinding } from "./registry.mjs"
import {
  BRIDGE_AUTH_HEADER,
  BRIDGE_BINDING_HEADER,
  BRIDGE_REQUEST_HEADER,
  BRIDGE_SCOPE_HEADER,
} from "./constants.mjs"
import { encodeScope } from "./scope.mjs"

export function managedBindingFromOptions(options) {
  if (typeof options !== "object" || options === null) return undefined
  const value = options.managedBinding
  if (typeof value !== "object" || value === null || Array.isArray(value)) return undefined
  if (typeof value.handle !== "string" || !/^[A-Za-z0-9_-]{24,128}$/.test(value.handle)) return undefined
  if (typeof value.epoch !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(value.epoch)) return undefined
  return { handle: value.handle, epoch: value.epoch }
}

export function bridgeHeaders(input) {
  const binding = managedBindingFromOptions(input.options)
  if (!binding) throw new Error("managed binding option is missing or invalid")
  const record = getBinding(binding.handle)
  if (!record) throw new Error("managed binding is not registered")
  if (record.state !== "active") throw new Error("managed binding is not active")
  if (record.bridgeEpoch !== binding.epoch) throw new Error("managed binding epoch changed")
  if (!sameScope(record.scope, input.scope)) throw new Error("managed binding scope changed")
  if (typeof record.activeRequestID !== "string" || record.activeRequestID.length === 0)
    throw new Error("managed primary request intent is missing")
  return {
    [BRIDGE_AUTH_HEADER]: input.capability,
    [BRIDGE_SCOPE_HEADER]: encodeScope(input.scope),
    [BRIDGE_BINDING_HEADER]: binding.handle,
    [BRIDGE_REQUEST_HEADER]: record.activeRequestID,
  }
}

function sameScope(a, b) {
  return (
    a.scopeID === b.scopeID &&
    a.instanceID === b.instanceID &&
    a.location === b.location &&
    a.epoch === b.epoch
  )
}
