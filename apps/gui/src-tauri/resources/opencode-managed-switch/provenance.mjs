/**
 * Private response provenance and per-assistant native ownership.
 *
 * A record proves that a frozen target identity, a real response/message and
 * the persisted canonical prefix belong together. It contains only hashes and
 * public identifiers: no access/refresh token, account, client, scope or raw
 * provider metadata. Persistence is B1's responsibility; this module only
 * records, reads, serializes and validates plain records. It never reads the
 * current pending/active selection and never assigns a target to old history.
 *
 * Minimal record:
 *   version, kind, target, sessionAffinity, hostEpoch,
 *   responseID?, messageIDs[], messageCount, digest
 *
 * `messageIDs` names exactly the persisted assistant message(s) produced by
 * that actual response. `digest` covers the first `messageCount` raw canonical
 * messages and is a tamper / raw-history consistency check only: it does not
 * make the rest of the prefix belong to that account. Ownership is per
 * assistant ID. A record created for one target, credential identity, session
 * or host epoch cannot authorize native replay for another; a missing, damaged
 * or stale record only removes native-reuse eligibility for its own assistant
 * messages. The caller can always rebuild those messages as plaintext.
 */

import {
  ManagedSwitchError,
  credentialIdentity,
  fail,
  normalizeTargetIdentity,
} from "./profiles.mjs"
import {
  analyzeHistory,
  digestCanonical,
  historyDigest,
  historyHasNativeState,
  messageHasNativeState,
} from "./portable.mjs"

export const PROVENANCE_VERSION = 1
export const PROVENANCE_KIND = "managed-provenance"
export const MAX_PROVENANCE_BYTES = 16 * 1024

export function credentialIdentityDigest(credential) {
  return digestCanonical(credentialIdentity(credential))
}

/**
 * Create a private record from the actual frozen target, the persisted
 * canonical prefix and the real response/message identifiers. Provider-native
 * state (including an itemId-only item) is required; a fully plaintext history
 * needs no record.
 */
export function createProvenanceRecord(input) {
  const record = assertRecord(input, "provenance input")
  assertOnlyKeys(record, CREATE_KEYS, "provenance input")
  const target = normalizeProvenanceTarget(record.target, { requireIdentityDigest: true })
  const sessionAffinity = requiredToken(record.sessionAffinity, "provenance.sessionAffinity")
  const hostEpoch = requiredToken(record.hostEpoch, "provenance.hostEpoch")
  const responseID = optionalToken(record.responseID, "provenance.responseID")
  const messages = record.messages
  if (!Array.isArray(messages) || messages.length === 0)
    fail("provenance_invalid", "provenance.messages must be a non-empty canonical history")
  // Any provider-owned state, including an itemId-only item, justifies a
  // record. The record only names the actual assistant message IDs; the digest
  // is a raw-history tamper proof, not ownership of the whole prefix.
  if (!historyHasNativeState(messages))
    fail("provenance_invalid", "a provenance record requires provider-native history state")

  const messageIDs = normalizeMessageIDs(record.messageIDs)
  for (const id of messageIDs) {
    const message = messages.find((item) => isRecord(item) && item.id === id)
    if (!message) fail("provenance_invalid", `provenance.messageIDs includes ${JSON.stringify(id)} outside the covered history`)
    if (message.role !== "assistant")
      fail("provenance_invalid", `provenance.messageIDs includes ${JSON.stringify(id)}, which is not an assistant response message`)
  }

  return Object.freeze({
    version: PROVENANCE_VERSION,
    kind: PROVENANCE_KIND,
    target,
    sessionAffinity,
    hostEpoch,
    ...(responseID === undefined ? {} : { responseID }),
    messageIDs: Object.freeze([...messageIDs]),
    messageCount: messages.length,
    digest: historyDigest(messages),
  })
}

/**
 * Read an untrusted persisted record (object or JSON text). Unknown fields,
 * secret-looking fields, malformed digests and unsupported versions fail
 * closed. The returned record is a frozen normalized copy.
 */
export function readProvenanceRecord(value) {
  let input = value
  if (typeof value === "string") {
    if (value.length > MAX_PROVENANCE_BYTES)
      fail("provenance_invalid", "provenance record exceeds the maximum size")
    try {
      input = JSON.parse(value)
    } catch {
      fail("provenance_invalid", "provenance record is not valid JSON")
    }
  }
  const record = assertRecord(input, "provenance record")
  assertOnlyKeys(record, RECORD_KEYS, "provenance record")
  if (record.version !== PROVENANCE_VERSION) fail("provenance_invalid", "provenance.version is not supported")
  if (record.kind !== PROVENANCE_KIND) fail("provenance_invalid", "provenance.kind is not supported")

  const target = normalizeProvenanceTarget(record.target, { requireIdentityDigest: true })
  const sessionAffinity = requiredToken(record.sessionAffinity, "provenance.sessionAffinity")
  const hostEpoch = requiredToken(record.hostEpoch, "provenance.hostEpoch")
  const responseID = optionalToken(record.responseID, "provenance.responseID")
  const messageIDs = normalizeMessageIDs(record.messageIDs)
  const messageCount = record.messageCount
  if (!Number.isSafeInteger(messageCount) || messageCount < 1 || messageCount > 100000)
    fail("provenance_invalid", "provenance.messageCount must be a positive safe integer")
  if (messageIDs.length > messageCount)
    fail("provenance_invalid", "provenance.messageIDs cannot exceed the covered message count")
  const digest = record.digest
  if (typeof digest !== "string" || !/^[0-9a-f]{64}$/.test(digest))
    fail("provenance_invalid", "provenance.digest must be a lowercase SHA-256 hex digest")

  return Object.freeze({
    version: PROVENANCE_VERSION,
    kind: PROVENANCE_KIND,
    target,
    sessionAffinity,
    hostEpoch,
    ...(responseID === undefined ? {} : { responseID }),
    messageIDs: Object.freeze([...messageIDs]),
    messageCount,
    digest,
  })
}

/** Plain JSON-safe copy for B1's private persistence. */
export function serializeProvenanceRecord(record) {
  const value = readProvenanceRecord(record)
  return {
    version: value.version,
    kind: value.kind,
    target: { ...value.target },
    sessionAffinity: value.sessionAffinity,
    hostEpoch: value.hostEpoch,
    ...(value.responseID === undefined ? {} : { responseID: value.responseID }),
    messageIDs: [...value.messageIDs],
    messageCount: value.messageCount,
    digest: value.digest,
  }
}

/**
 * Validate a record against the current frozen target, session affinity, host
 * epoch and canonical history. The digest must cover exactly the recorded
 * prefix, and every recorded assistant message ID must still be present.
 */
export function validateProvenanceRecord(record, expectation) {
  const expected = assertRecord(expectation, "provenance expectation")
  assertOnlyKeys(expected, EXPECTATION_KEYS, "provenance expectation")
  const value = readProvenanceRecord(record)
  const target = normalizeProvenanceTarget(expected.target, { requireIdentityDigest: true })
  const messages = expected.messages
  if (!Array.isArray(messages)) fail("provenance_invalid", "provenance expectation.messages must be an array")
  const sessionAffinity = requiredToken(expected.sessionAffinity, "provenance expectation.sessionAffinity")
  const hostEpoch = requiredToken(expected.hostEpoch, "provenance expectation.hostEpoch")

  if (value.target.kind !== target.kind) fail("provenance_target_mismatch", "provenance target kind changed")
  if (value.target.methodID !== target.methodID)
    fail("provenance_target_mismatch", "provenance target method changed")
  if (value.target.model !== target.model) fail("provenance_target_mismatch", "provenance target model changed")
  if (value.target.backend !== target.backend)
    fail("provenance_target_mismatch", "provenance target backend changed")
  if (value.target.connectionID !== target.connectionID)
    fail("provenance_identity_mismatch", "provenance credential connection changed")
  if (value.target.identityDigest !== target.identityDigest)
    fail("provenance_identity_mismatch", "provenance credential identity changed")

  if (value.sessionAffinity !== sessionAffinity)
    fail("provenance_session_mismatch", "provenance session affinity changed")
  if (value.hostEpoch !== hostEpoch) fail("provenance_epoch_mismatch", "provenance host epoch changed")
  if (value.messageCount > messages.length)
    fail("history_tampered", "provenance covers more messages than the current history")

  const prefix = messages.slice(0, value.messageCount)
  if (historyDigest(prefix) !== value.digest)
    fail("history_tampered", "provenance digest does not match the covered history")
  for (const id of value.messageIDs) {
    const message = prefix.find((item) => isRecord(item) && item.id === id)
    if (!message) fail("history_tampered", `provenance message ${JSON.stringify(id)} is missing from the covered history`)
    if (message.role !== "assistant")
      fail("history_tampered", `provenance message ${JSON.stringify(id)} is no longer an assistant response`)
  }

  return Object.freeze({ record: value, prefixLength: value.messageCount })
}

/**
 * Collect the assistant message IDs whose provider-native state is provably
 * owned by the actual frozen target.
 *
 * Ownership is per assistant message ID from the validated record's
 * `messageIDs`; the record's prefix digest is only a tamper / raw-history
 * consistency check, never an assertion that every message in the prefix
 * belongs to that account. A missing, malformed or digest-mismatched record
 * only removes native-reuse eligibility. It never blocks a prior assistant,
 * because the caller can always materialize that assistant's plaintext.
 *
 * Assistants after the current human root are different: they were produced by
 * the current binding, so native state there must have a matching proof. An
 * unproven current-root assistant fails closed; that is the D8 boundary.
 */
export function collectNativeOwnership(messages, context) {
  const request = assertRecord(context, "ownership context")
  assertOnlyKeys(request, OWNERSHIP_KEYS, "ownership context")
  if (!Array.isArray(messages)) fail("history_invalid", "ownership messages must be an array")
  const target = normalizeContextTarget(request.target)
  const sessionAffinity = requiredToken(request.sessionAffinity, "ownership.sessionAffinity")
  const hostEpoch = requiredToken(request.hostEpoch, "ownership.hostEpoch")
  const rootMessageID = requiredToken(request.rootMessageID, "ownership.rootMessageID")
  const sources = request.sources === undefined || request.sources === null ? [] : request.sources
  if (!Array.isArray(sources))
    throwIncompatible("invalid_context", "ownership.sources must be an array of provenance records")
  const rootMessageIndex = findRootMessageIndex(messages, rootMessageID)

  const trusted = new Set()
  const accepted = []
  for (const source of sources) {
    let value
    try {
      value = readProvenanceRecord(source)
    } catch {
      // A malformed old record cannot authorize native reuse. It also must not
      // block the new root.
      continue
    }
    if (value.sessionAffinity !== sessionAffinity) continue
    if (value.hostEpoch !== hostEpoch) continue
    if (!sameProvenanceTarget(value.target, target)) continue
    if (value.messageCount > messages.length) continue
    if (historyDigest(messages.slice(0, value.messageCount)) !== value.digest) continue
    const prefix = messages.slice(0, value.messageCount)
    let valid = true
    for (const id of value.messageIDs) {
      const message = prefix.find((item) => isRecord(item) && item.id === id)
      if (!message || message.role !== "assistant") {
        valid = false
        break
      }
    }
    if (!valid) continue
    for (const id of value.messageIDs) trusted.add(id)
    accepted.push(value.digest)
  }

  // API targets cannot replay native provider state at all, so there is
  // nothing to prove for them. Subscription current-root assistants, however,
  // are this root's actual responses and must carry a matching proof.
  if (target.kind === "subscription") {
    for (let index = rootMessageIndex + 1; index < messages.length; index++) {
      const message = messages[index]
      if (!isRecord(message) || message.role !== "assistant") continue
      if (!messageHasNativeState(message)) continue
      const id = typeof message.id === "string" ? message.id : undefined
      if (id !== undefined && trusted.has(id)) continue
      throwIncompatible(
        "current_root_proof_missing",
        "the current root assistant carries provider state without a matching provenance proof",
      )
    }
  }

  return Object.freeze({
    trustedAssistantIDs: Object.freeze([...trusted]),
    rawDigest: historyDigest(messages),
    rootMessageIndex,
    acceptedRecords: Object.freeze(accepted),
  })
}

/**
 * The provider gate: verify that the LLM input is exactly the projection the
 * actual context hook produced for this private binding, and that no provider
 * state survives outside the assistant IDs proven for the frozen target.
 *
 * This is the replacement for the old raw-prefix compatibility gate. A caller
 * cannot claim trust through provider options: the proof lives only in the
 * in-process registry binding created by the plugin.
 */
export function assertProjectedHistory(binding, messages, expectation) {
  const record = assertRecord(binding, "managed binding")
  const expected = assertRecord(expectation, "projection expectation")
  assertOnlyKeys(expected, PROJECTION_EXPECTATION_KEYS, "projection expectation")
  const projection = record.projection
  if (projection === undefined || projection === null)
    fail("history_projection_missing", "the managed context projection is unavailable")
  assertOnlyKeys(projection, PROJECTION_KEYS, "managed context projection")
  if (projection.version !== PROJECTION_VERSION)
    fail("history_projection_invalid", "the managed context projection version is not supported")
  for (const key of ["handle", "bindingID", "selectionRevision", "sessionID", "humanRoot", "hostEpoch"]) {
    requiredToken(projection[key], `projection.${key}`)
  }
  requireDigest(projection.rawDigest, "projection.rawDigest")
  requireDigest(projection.digest, "projection.digest")
  if (!Number.isSafeInteger(projection.projectedMessageCount) || projection.projectedMessageCount < 0)
    fail("history_projection_invalid", "projection.projectedMessageCount must be a non-negative integer")
  const trusted = normalizeProjectionIDs(projection.trustedAssistantIDs, "projection.trustedAssistantIDs")
  normalizeProjectionIDs(projection.materializedAssistantIDs, "projection.materializedAssistantIDs")
  if (!Number.isSafeInteger(projection.omittedReasoningParts) || projection.omittedReasoningParts < 0)
    fail("history_projection_invalid", "projection.omittedReasoningParts must be a non-negative integer")

  if (record.state !== "active") fail("history_projection_invalid", "the managed binding is not active")
  if (record.handle !== projection.handle) fail("history_projection_invalid", "the managed binding handle changed")
  if (record.bridgeEpoch !== projection.hostEpoch)
    fail("history_projection_invalid", "the managed binding epoch changed")
  if (record.claim?.bindingID !== projection.bindingID)
    fail("history_projection_invalid", "the managed binding identity changed")
  if (record.claim?.selectionRevision !== projection.selectionRevision)
    fail("history_projection_invalid", "the managed selection revision changed")
  if (record.sessionID !== projection.sessionID) fail("history_projection_invalid", "the managed session changed")
  if (record.humanRoot !== projection.humanRoot) fail("history_projection_invalid", "the managed root changed")

  const target = normalizeContextTarget(expected.target)
  if (digestCanonical(projection.target) !== digestCanonical(target))
    fail("history_projection_invalid", "the managed history target changed")

  if (!Array.isArray(messages)) fail("history_tampered", "the managed history is unavailable")
  if (messages.length !== projection.projectedMessageCount)
    fail("history_tampered", "the managed history length changed")
  if (historyDigest(messages) !== projection.digest)
    fail("history_tampered", "the managed history does not match the actual context projection")
  if (target.kind === "api" && trusted.length > 0)
    fail("history_tampered", "an API target cannot replay provider-native state")

  const trustedSet = new Set(trusted)
  for (let index = 0; index < messages.length; index++) {
    const message = messages[index]
    if (!isRecord(message)) fail("history_tampered", "the managed history contains an invalid message")
    if (!messageHasNativeState(message)) continue
    const id = typeof message.id === "string" ? message.id : undefined
    if (message.role !== "assistant" || id === undefined || !trustedSet.has(id))
      fail("history_tampered", "provider-native state survived outside the trusted assistant messages")
  }
  for (const id of trusted) {
    const message = messages.find((item) => isRecord(item) && item.id === id)
    if (!message || message.role !== "assistant")
      fail("history_tampered", `the trusted assistant ${JSON.stringify(id)} is missing from the projection`)
  }

  return Object.freeze({ projection, target })
}

function normalizeProjectionIDs(value, where) {
  if (!Array.isArray(value) || value.length > 4096)
    fail("history_projection_invalid", `${where} must be a bounded array`)
  const ids = []
  const seen = new Set()
  for (const [index, item] of value.entries()) {
    const id = requiredToken(item, `${where}[${index}]`)
    if (seen.has(id)) fail("history_projection_invalid", `${where} includes duplicate ${JSON.stringify(id)}`)
    seen.add(id)
    ids.push(id)
  }
  return ids
}

function requireDigest(value, where) {
  if (typeof value !== "string" || !/^[0-9a-f]{64}$/.test(value))
    fail("history_projection_invalid", `${where} must be a lowercase SHA-256 digest`)
}

function sameProvenanceTarget(value, target) {
  if (value.kind !== target.kind) return false
  if (value.kind === "subscription") {
    return (
      value.methodID === target.methodID &&
      value.model === target.model &&
      value.backend === target.backend &&
      value.connectionID === target.connectionID &&
      value.identityDigest === target.identityDigest
    )
  }
  return (
    value.endpoint === target.endpoint &&
    value.provider === target.provider &&
    value.model === target.model &&
    value.configRevision === target.configRevision &&
    value.backend === target.backend
  )
}

function findRootMessageIndex(messages, rootMessageID) {
  let found = -1
  for (let index = 0; index < messages.length; index++) {
    const message = messages[index]
    if (!isRecord(message) || message.id !== rootMessageID) continue
    if (message.role !== "user")
      throwIncompatible("root_invalid", "the current human root is not a user message")
    if (found >= 0) throwIncompatible("root_ambiguous", "the current human root is not unique")
    found = index
  }
  if (found < 0) throwIncompatible("root_missing", "the current human root is not in the canonical history")
  return found
}

/**
 * The bridge/host replay gate retained for callers that can prove the whole
 * prefix. Product history flows through `collectNativeOwnership` and
 * `projectHistory` instead.
 */
export function assertHistoryCompatible(messages, context) {
  const request = assertRecord(context, "history context")
  for (const [key, item] of Object.entries(request)) {
    if (item === undefined) continue
    if (!CONTEXT_KEYS.has(key))
      throwIncompatible("invalid_context", `history context has unsupported field ${JSON.stringify(key)}`)
  }
  if (request.source !== undefined && request.sources !== undefined)
    throwIncompatible("invalid_context", "history context must supply source or sources, not both")
  const source = request.source ?? null
  const sources = request.sources === undefined || request.sources === null
    ? source === null
      ? []
      : [source]
    : request.sources
  if (!Array.isArray(sources))
    throwIncompatible("invalid_context", "history context.sources must be an array of provenance records")
  const analysis = analyzeHistory(messages)
  const target = normalizeContextTarget(request.target)

  // A record is only created for bound history. If the current history no
  // longer carries that state, a field was removed rather than "made portable".
  if (sources.length > 0 && analysis.portable)
    throwIncompatible("history_tampered", "a provenance record exists but the history has no bound state")

  if (target.kind === "api") {
    if (analysis.bound.phase)
      throwIncompatible("api_target_phase", "the API target cannot replay an OpenAI message phase")
    if (analysis.bound.reasoning)
      throwIncompatible("api_target_reasoning", "the API target cannot replay provider reasoning")
    if (analysis.bound.encrypted)
      throwIncompatible("api_target_encrypted", "the API target cannot replay encrypted reasoning")
    if (analysis.bound.opaque)
      throwIncompatible("api_target_opaque", "the API target cannot replay opaque provider state")
    if (analysis.bound.native)
      throwIncompatible("api_target_native", "the API target cannot replay provider item ids")
    return "portable"
  }

  if (analysis.portable) return "portable"
  if (sources.length === 0)
    throwIncompatible("provenance_missing", "target-bound history requires a private provenance record")
  if (target.identityDigest === undefined)
    throwIncompatible("credential_identity_missing", "target-bound replay requires the credential identity digest")
  if (request.sessionAffinity === undefined || request.hostEpoch === undefined)
    throwIncompatible("provenance_context_missing", "target-bound replay requires the session affinity and host epoch")

  let coveredThrough = 0
  for (const source of sources) {
    try {
      const result = validateProvenanceRecord(source, {
        target,
        sessionAffinity: request.sessionAffinity,
        hostEpoch: request.hostEpoch,
        messages,
      })
      coveredThrough = Math.max(coveredThrough, result.prefixLength)
    } catch (error) {
      if (error instanceof ManagedSwitchError)
        throwIncompatible(error.code, error.message)
      throw error
    }
  }
  if (boundThrough(analysis) > coveredThrough)
    throwIncompatible("provenance_missing", "some target-bound history state has no provenance record")
  return "same_target"
}

function boundThrough(analysis) {
  let through = 0
  for (const entry of analysis.phases) through = Math.max(through, entry.messageIndex + 1)
  for (const entry of analysis.reasoning) through = Math.max(through, entry.messageIndex + 1)
  // `analyzeHistory` now treats itemId-only items as bound. The strict legacy
  // gate must require a covering record for those messages too.
  for (let index = 0; index < analysis.messages.length; index++)
    if (messageHasNativeState(analysis.messages[index])) through = Math.max(through, index + 1)
  return through
}

function normalizeProvenanceTarget(value, options) {
  try {
    const target = normalizeTargetIdentity(value, options)
    if (target.kind !== "subscription")
      fail("provenance_invalid", "provenance records require a subscription target")
    return target
  } catch (error) {
    if (error instanceof ManagedSwitchError && error.code === "profile_identity_missing")
      fail("provenance_identity_missing", "provenance target requires a credential identity digest")
    if (error instanceof ManagedSwitchError)
      fail("provenance_invalid", `provenance target is invalid: ${error.message}`)
    throw error
  }
}

function normalizeContextTarget(value) {
  try {
    return normalizeTargetIdentity(value)
  } catch (error) {
    if (error instanceof ManagedSwitchError)
      throwIncompatible("invalid_target", `history target is invalid: ${error.message}`)
    throw error
  }
}

function throwIncompatible(reason, message) {
  fail("history_incompatible", message, { reason })
}

function normalizeMessageIDs(value) {
  if (!Array.isArray(value) || value.length === 0 || value.length > 64)
    fail("provenance_invalid", "provenance.messageIDs must be a non-empty array of at most 64 IDs")
  const ids = []
  const seen = new Set()
  for (const [index, item] of value.entries()) {
    const id = requiredToken(item, `provenance.messageIDs[${index}]`)
    if (seen.has(id)) fail("provenance_invalid", `provenance.messageIDs includes duplicate ${JSON.stringify(id)}`)
    seen.add(id)
    ids.push(id)
  }
  return ids
}

function requiredToken(value, where) {
  if (typeof value !== "string" || value.length === 0 || value.length > 256)
    fail("provenance_invalid", `${where} must be a non-empty string of at most 256 characters`)
  if (/[\s\x00-\x1f\x7f]/.test(value))
    fail("provenance_invalid", `${where} must not contain whitespace or control characters`)
  return value
}

function optionalToken(value, where) {
  if (value === undefined) return undefined
  return requiredToken(value, where)
}

function assertOnlyKeys(value, allowed, where) {
  if (!isRecord(value)) fail("provenance_invalid", `${where} must be an object`)
  for (const [key, item] of Object.entries(value)) {
    if (item === undefined) continue
    if (!allowed.has(key)) fail("provenance_invalid", `${where} has unsupported field ${JSON.stringify(key)}`)
  }
}

function assertRecord(value, where) {
  if (!isRecord(value)) fail("provenance_invalid", `${where} must be an object`)
  return value
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

const CREATE_KEYS = new Set(["target", "sessionAffinity", "hostEpoch", "responseID", "messageIDs", "messages"])
const RECORD_KEYS = new Set([
  "version",
  "kind",
  "target",
  "sessionAffinity",
  "hostEpoch",
  "responseID",
  "messageIDs",
  "messageCount",
  "digest",
])
const EXPECTATION_KEYS = new Set(["target", "sessionAffinity", "hostEpoch", "messages"])
const CONTEXT_KEYS = new Set(["target", "sessionAffinity", "hostEpoch", "source", "sources"])
const OWNERSHIP_KEYS = new Set(["target", "sessionAffinity", "hostEpoch", "rootMessageID", "sources"])
const PROJECTION_VERSION = 1
const PROJECTION_KEYS = new Set([
  "version",
  "handle",
  "bindingID",
  "selectionRevision",
  "sessionID",
  "humanRoot",
  "hostEpoch",
  "target",
  "rawDigest",
  "digest",
  "projectedMessageCount",
  "trustedAssistantIDs",
  "materializedAssistantIDs",
  "omittedReasoningParts",
])
const PROJECTION_EXPECTATION_KEYS = new Set(["target"])
