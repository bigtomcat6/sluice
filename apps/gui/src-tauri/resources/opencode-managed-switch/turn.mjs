/**
 * Turn identity, pending freeze and the per-tool-cycle credential snapshot.
 *
 * The prompt hook only records public message IDs. The first real primary
 * context for a registered human root reads the Core pending selection and
 * claims it with the current `selection_revision` compare-and-swap. Later steps
 * of the same root reuse the original binding; they never read a newer pending
 * selection and never re-attach a different account.
 *
 * The credential is resolved once, after the claim and before the history
 * projection or first send. The whole tool cycle and the provenance ledger use
 * that same snapshot. A failed/expired snapshot is an explicit failure; it is
 * not re-resolved behind the turn's back. A later user turn creates a new
 * binding and resolves again.
 *
 * After the claim and credential snapshot are actual, `projectContext` rebuilds
 * a plaintext copy of the raw canonical history for the frozen target. Native
 * provider state is retained only for assistants proven by a validated
 * provenance record; everything else is materialized. The hook's message array
 * is replaced with that copy, never the persistent host history.
 */

import { randomBytes } from "node:crypto"
import { assertModelAllowed, buildProfile, normalizeTargetIdentity, targetIdentity } from "./profiles.mjs"
import { collectNativeOwnership, credentialIdentityDigest } from "./provenance.mjs"
import { projectHistory } from "./portable.mjs"
import { registerBinding, unregisterBinding } from "./registry.mjs"
import { CLAIM_CONFLICT_RETRIES } from "./constants.mjs"

export class TurnError extends Error {
  constructor(code, message, options = {}) {
    super(message)
    this.name = "TurnError"
    this.code = code
    if (options.reason !== undefined) this.reason = options.reason
  }
}

export function newHandle() {
  return randomBytes(24).toString("base64url")
}

/**
 * Fixed source `SessionAffinity.get`: children share the parent's affinity,
 * forks share the fork source's, and a root session uses its own ID. Only
 * public `ctx.session.get` data is used.
 */
export function sessionAffinity(session) {
  if (typeof session?.id !== "string" || session.id.length === 0)
    throw new TurnError("session_invalid", "public session identity is invalid")
  if (session.parentID !== undefined) {
    if (typeof session.parentID !== "string" || session.parentID.length === 0)
      throw new TurnError("session_invalid", "public session parent identity is invalid")
    return session.parentID
  }
  if (session.fork !== undefined) {
    if (
      typeof session.fork !== "object" ||
      session.fork === null ||
      typeof session.fork.sessionID !== "string" ||
      session.fork.sessionID.length === 0
    )
      throw new TurnError("session_invalid", "public session fork identity is invalid")
    return session.fork.sessionID
  }
  return session.id
}

export class TurnState {
  constructor(options) {
    this.scope = options.scope
    this.core = options.core
    this.bridgeEpoch = options.bridgeEpoch
    this.sessionInfo = options.sessionInfo
    this.resolveCredential = options.resolveCredential
    this.confirmRoot = options.confirmRoot
    this.beforeContext = options.beforeContext
    this.catalog = options.catalog ?? []
    this.ledger = options.ledger
    this.trace = options.trace ?? (() => {})
    this.now = options.now ?? Date.now
    this.bindingTTLms = options.bindingTTLms
    this.hooks = { ready: false, disabled: false }
    this.prompts = new Map()
    this.turns = new Map()
    this.byHandle = new Map()
    this.connections = options.connections ?? new Map()
    this.queue = Promise.resolve()
    this.closing = false
    this.closePromise = new Promise((resolve) => {
      this.resolveClose = resolve
    })
  }

  beginClose() {
    if (this.closing) return
    this.closing = true
    this.resolveClose()
  }

  setCatalog(catalog) {
    this.catalog = catalog
  }

  setConnections(connections) {
    this.connections = connections
  }

  recordPrompt(event) {
    this.requireHooks()
    const sessionID = event?.sessionID
    const messageID = event?.messageID
    if (typeof sessionID !== "string" || sessionID.length === 0 || sessionID.length > 256)
      throw new TurnError("prompt_invalid", "prompt session identity is invalid")
    if (typeof messageID !== "string" || messageID.length === 0 || messageID.length > 256)
      throw new TurnError("prompt_invalid", "prompt message identity is invalid")
    this.prompts.set(messageID, sessionID)
    this.trace("turn.prompt", { sessionID, messageID })
  }

  async applyContext(event) {
    this.requireHooks()
    if (typeof event?.sessionID !== "string" || event.sessionID.length === 0)
      throw new TurnError("context_invalid", "context session identity is invalid")
    const sessionID = event.sessionID
    const model = event.model
    if (typeof model !== "object" || model === null)
      throw new TurnError("model_unavailable", "context model is unavailable")
    if (model.providerID !== "modelrouter-managed" || model.id !== "modelresponses")
      throw new TurnError("model_not_managed", "context model is not the managed model")

    const humanRoot = this.findRoot(sessionID, event.messages)
    if (!humanRoot) throw new TurnError("human_root_missing", "human root is unavailable")
    if (this.beforeContext) await this.beforeContext(sessionID, humanRoot, event)
    if (this.confirmRoot) this.confirmRoot(sessionID, humanRoot)
    const affinity = await this.resolveAffinity(sessionID)
    const key = turnKey(sessionID, humanRoot)
    const binding = await this.withQueue(async () => {
      const existing = this.turns.get(key)
      if (existing) {
        if (existing.state !== "active") throw new TurnError("binding_terminal", "turn identity was sealed")
        if (existing.bridgeEpoch !== this.bridgeEpoch)
          throw new TurnError("binding_epoch_changed", "previous turn binding is not recoverable")
        if (existing.affinity !== affinity) throw new TurnError("affinity_changed", "turn affinity changed")
        if (this.now() >= existing.expiresAt) {
          existing.state = "expired"
          unregisterBinding(existing.handle)
          throw new TurnError("binding_expired", "previous turn binding has expired")
        }
        return existing
      }
      return this.claim(sessionID, humanRoot, affinity)
    })

    const options = event.options
    if (typeof options !== "object" || options === null || Array.isArray(options))
      throw new TurnError("context_invalid", "context options are unavailable")
    const current = options.managedBinding
    const expected = { handle: binding.handle, epoch: this.bridgeEpoch }
    if (current !== undefined) {
      if (!sameBinding(current, expected))
        throw new TurnError("binding_conflict", "request already carries another binding")
    } else {
      options.managedBinding = expected
    }
    // Root confirmation, the Core claim and the credential snapshot above are
    // actual. Only now rebuild a copy of the raw canonical history: the raw
    // event is never mutated and persistent host state is untouched.
    this.projectContext(event, binding)
    return options
  }

  /**
   * Build the raw→projection proof for the current request and replace the
   * hook's message copy with the projection. The proof is consumed by the
   * provider gate; caller provider options cannot supply or override it.
   */
  projectContext(event, binding) {
    if (binding.state !== "active") throw new TurnError("binding_terminal", "turn binding is terminal")
    if (binding.bridgeEpoch !== this.bridgeEpoch)
      throw new TurnError("binding_epoch_changed", "turn binding epoch changed")
    if (binding.sessionID !== event.sessionID)
      throw new TurnError("session_mismatch", "turn binding session changed")
    if (!Array.isArray(event.messages)) throw new TurnError("context_invalid", "canonical context is unavailable")
    const target = binding.credential?.target ?? binding.historyTarget
    if (!target) throw new TurnError("credential_unavailable", "the frozen history target is unavailable")

    let sources = []
    if (binding.ledger) {
      try {
        // A damaged *prior* record only loses its own native-reuse eligibility.
        // It must not erase the current root's own valid record from the same
        // directory; the private root, enumeration and size bounds still fail
        // closed, and an unreadable/missing current proof still rejects below.
        sources = binding.ledger.read(
          { sessionAffinity: binding.affinity, hostEpoch: this.bridgeEpoch },
          { skipInvalidRecords: true },
        )
      } catch {
        // A damaged private ledger root only removes native-reuse
        // eligibility. It must not block a new root, which can always use
        // plaintext context.
        this.trace("turn.history.ledger_unavailable", { sessionID: binding.sessionID })
        sources = []
      }
    }

    let ownership
    let projection
    try {
      ownership = collectNativeOwnership(event.messages, {
        target,
        sessionAffinity: binding.affinity,
        hostEpoch: this.bridgeEpoch,
        rootMessageID: binding.humanRoot,
        sources,
      })
      projection = projectHistory(event.messages, {
        trustedAssistantIDs: ownership.trustedAssistantIDs,
        retainNative: target.kind === "subscription",
      })
    } catch (error) {
      if (typeof error?.code === "string")
        throw new TurnError(error.code, error.message, error.reason === undefined ? {} : { reason: error.reason })
      throw error
    }

    const proof = Object.freeze({
      version: 1,
      handle: binding.handle,
      bindingID: binding.claim?.bindingID,
      selectionRevision: binding.claim?.selectionRevision,
      sessionID: binding.sessionID,
      humanRoot: binding.humanRoot,
      hostEpoch: this.bridgeEpoch,
      target,
      rawDigest: projection.rawDigest,
      digest: projection.digest,
      projectedMessageCount: projection.messages.length,
      trustedAssistantIDs: projection.trustedAssistantIDs,
      materializedAssistantIDs: projection.materializedAssistantIDs,
      omittedReasoningParts: projection.omittedReasoningParts,
    })
    binding.projection = proof
    event.messages = projection.messages
    this.trace("turn.history.projection", {
      sessionID: binding.sessionID,
      rootMessageIndex: ownership.rootMessageIndex,
      retained: projection.trustedAssistantIDs.length,
      materialized: projection.materializedAssistantIDs.length,
      omittedReasoning: projection.omittedReasoningParts,
    })
    return proof
  }

  get(handle) {
    return this.byHandle.get(handle)
  }

  newSend(binding, requestID) {
    if (!binding.sends) binding.sends = new Map()
    const send = { requestID, at: this.now(), response: undefined }
    binding.sends.set(requestID, send)
    return send
  }

  recordResponse(binding, requestID, observation) {
    const send = binding.sends?.get(requestID)
    if (!send) return false
    send.response = observation
    this.trace("turn.response.observed", {
      requestID,
      responseID: observation?.responseID,
      outputItems: observation?.output?.length ?? 0,
    })
    return true
  }

  async ensureCredential(binding) {
    if (binding.state !== "active") throw new TurnError("binding_terminal", "turn binding is terminal")
    if (this.now() >= binding.expiresAt) {
      binding.state = "expired"
      throw new TurnError("binding_expired", "turn binding has expired")
    }
    if (binding.credential) {
      // The same frozen grant is reused for every step. If it is no longer
      // valid, buildProfile below fails explicitly; it is never re-resolved.
      return binding.credential
    }
    if (binding.target.kind !== "subscription")
      throw new TurnError("credential_unavailable", "API targets freeze their credential in Core")
    const entry = this.catalog.find((item) => item.connection_ref === binding.target.connectionRef)
    if (!entry || entry.method === "unknown" || entry.status !== "available")
      throw new TurnError("target_unavailable", "subscription connection is not identified and available")
    const native = binding.nativeConnection
    if (!native) throw new TurnError("connection_unavailable", "native connection mapping is unavailable")
    let resolved
    try {
      resolved = await this.resolveCredential(native)
    } catch {
      throw new TurnError("credential_unavailable", "credential resolution failed")
    }
    if (!resolved) throw new TurnError("credential_unavailable", "credential is unavailable")
    const profile = buildProfile(
      {
        kind: "subscription",
        integrationID: "openai",
        connection: { type: "credential", id: binding.target.connectionRef, label: entry.label, method: "oauth" },
        methodID: entry.method,
        model: binding.target.model,
        metadata: resolved.metadata ?? {},
      },
      resolved,
      { sessionID: binding.sessionID, humanRoot: binding.humanRoot, affinity: binding.affinity },
    )
    const identity = targetIdentity({
      kind: "subscription",
      integrationID: "openai",
      connection: { type: "credential", id: binding.target.connectionRef, label: entry.label, method: "oauth" },
      methodID: entry.method,
      model: binding.target.model,
      metadata: resolved.metadata ?? {},
    })
    const identityDigest = credentialIdentityDigest(resolved)
    const frozenTarget = normalizeTargetIdentity({ ...identity, identityDigest }, { requireIdentityDigest: true })
    binding.credential = Object.freeze({
      value: resolved,
      profile,
      target: frozenTarget,
      identityDigest,
      methodID: entry.method,
      frozenAt: this.now(),
    })
    binding.historyTarget = frozenTarget
    this.trace("turn.credential.frozen", {
      methodID: entry.method,
      connectionRef: binding.target.connectionRef,
      model: binding.target.model,
    })
    return binding.credential
  }

  async seal(reason) {
    for (const binding of this.turns.values()) {
      await this.sealBinding(binding, reason)
    }
  }

  async sealBinding(binding, reason) {
    if (binding.state !== "active") return false
    binding.state = "sealed"
    unregisterBinding(binding.handle)
    this.trace("turn.sealed", { sessionID: binding.sessionID, humanRoot: binding.humanRoot, reason })
    if (binding.claim?.kind) {
      try {
        await this.core.release({ bindingID: binding.claim.bindingID, reason: releaseReason(reason) })
      } catch {
        // A release failure is terminal for this binding. It is never
        // retried against a newer selection or a fresh claim.
      }
    }
    return true
  }

  async claim(sessionID, humanRoot, affinity) {
    let lastConflict
    for (let attempt = 0; attempt <= CLAIM_CONFLICT_RETRIES; attempt++) {
      if (this.closing) throw new TurnError("plugin_not_ready", "plugin is closing")
      const state = await this.core.state()
      if (this.closing) throw new TurnError("plugin_not_ready", "plugin is closing")
      if (!state.pending) throw new TurnError("pending_unavailable", "no pending managed selection")
      this.catalog = state.catalog
      if (state.pending.target.kind === "subscription") this.validateSubscription(state.pending.target)
      let claim
      try {
        const pendingClaim = this.core.claim({
          selectionRevision: state.pending.selectionRevision,
          session: sessionID,
          affinity,
          humanRoot,
        })
        const raced = await raceClose(pendingClaim, this.closePromise)
        if (raced.closed) {
          pendingClaim.then((late) => this.releaseClaim(late, "cancelled"), () => {})
          throw new TurnError("plugin_not_ready", "plugin closed during the managed claim")
        }
        claim = raced.value
      } catch (error) {
        if (error instanceof TurnError) throw error
        if (error?.code === "selection_conflict") {
          lastConflict = error
          continue
        }
        throw new TurnError(error?.code ?? "claim_failed", "managed claim failed")
      }
      if (this.closing) {
        await this.releaseClaim(claim, "cancelled")
        throw new TurnError("plugin_not_ready", "plugin closed during the managed claim")
      }
      if (!sameCoreTarget(claim.target, state.pending.target)) {
        await this.releaseClaim(claim, "failed")
        throw new TurnError("claim_target_mismatch", "claim target does not match the frozen pending selection")
      }
      if (claim.target.kind === "subscription") this.validateSubscription(claim.target)
      const handle = newHandle()
      const nativeConnection =
        claim.target.kind === "subscription" ? this.connections?.get(claim.target.connectionRef) : undefined
      const binding = {
        handle,
        sessionID,
        humanRoot,
        affinity,
        bridgeEpoch: this.bridgeEpoch,
        scope: this.scope,
        target: claim.target,
        claim,
        nativeConnection,
        historyTarget:
          claim.target.kind === "api"
            ? targetIdentity({
                kind: "api",
                endpoint: claim.target.endpoint,
                provider: claim.target.provider,
                model: claim.target.model,
                configRevision: claim.target.configRevision,
              })
            : undefined,
        state: "active",
        expiresAt: Math.min(
          this.now() + (this.bindingTTLms ?? 10 * 60 * 1000),
          Date.parse(claim.expiresAt),
        ),
        credential: undefined,
        ledger: this.ledger,
        sends: new Map(),
      }
      if (binding.target.kind === "subscription") await this.ensureCredential(binding)
      this.turns.set(turnKey(sessionID, humanRoot), binding)
      registerBinding(binding)
      this.byHandle.set(handle, binding)
      this.trace("turn.freeze", {
        sessionID,
        humanRoot,
        affinity,
        selectionRevision: claim.selectionRevision,
        kind: claim.kind,
        target: targetLabel(claim.target),
      })
      return binding
    }
    throw new TurnError("selection_conflict", "managed selection kept changing", { reason: lastConflict?.code })
  }

  validateSubscription(target) {
    const entry = this.catalog.find((item) => item.connection_ref === target.connectionRef)
    if (!entry || entry.method === "unknown" || entry.status !== "available")
      throw new TurnError("target_unavailable", "subscription target is not an available identified account")
    assertModelAllowed(entry.method, target.model)
    if (entry.models.length > 0 && !entry.models.some((model) => model.id === target.model))
      throw new TurnError("target_unavailable", "subscription model is not in the safe catalog")
  }

  async releaseClaim(claim, reason) {
    try {
      await this.core.release({ bindingID: claim.bindingID, reason: releaseReason(reason) })
      return true
    } catch {
      return false
    }
  }

  findRoot(sessionID, messages) {
    if (!Array.isArray(messages)) return undefined
    let found
    let foundIndex = -1
    for (let index = 0; index < messages.length; index++) {
      const message = messages[index]
      if (typeof message !== "object" || message === null) continue
      const id = message.id
      const role = message.role
      if (typeof id !== "string" || role !== "user") continue
      if (this.prompts.get(id) === sessionID) {
        found = id
        foundIndex = index
      }
    }
    if (foundIndex < 0) return undefined
    // A multi-root batch (two delivered user roots with no assistant/tool
    // boundary between them) is ambiguous. A normal later turn has a
    // non-user message between the previous root and the current one.
    let rootsAfterBoundary = 0
    for (let index = foundIndex; index >= 0; index--) {
      const message = messages[index]
      if (typeof message !== "object" || message === null) break
      if (message.role !== "user") break
      if (typeof message.id === "string" && this.prompts.get(message.id) === sessionID) rootsAfterBoundary++
    }
    if (rootsAfterBoundary > 1) throw new TurnError("turn_ambiguous", "multiple user roots share one context batch")
    return found
  }

  async resolveAffinity(sessionID) {
    if (!this.sessionInfo) throw new TurnError("session_unavailable", "public session affinity is unavailable")
    let info
    try {
      info = await this.sessionInfo(sessionID)
    } catch {
      throw new TurnError("session_unavailable", "public session lookup failed")
    }
    if (!info || info.id !== sessionID)
      throw new TurnError("session_unavailable", "public session identity does not match the context")
    return sessionAffinity(info)
  }

  requireHooks() {
    if (this.hooks.disabled) throw new TurnError("plugin_not_ready", "hooks are disabled")
    if (!this.hooks.ready) throw new TurnError("plugin_not_ready", "plugin is not ready")
  }

  withQueue(operation) {
    const next = this.queue.then(operation, operation)
    this.queue = next.then(
      () => undefined,
      () => undefined,
    )
    return next
  }
}

export function turnKey(sessionID, humanRoot) {
  return `${sessionID}\u0000${humanRoot}`
}

function raceClose(promise, closePromise) {
  return Promise.race([
    promise.then((value) => ({ closed: false, value })),
    closePromise.then(() => ({ closed: true })),
  ])
}

function sameBinding(value, expected) {
  return (
    typeof value === "object" &&
    value !== null &&
    value.handle === expected.handle &&
    value.epoch === expected.epoch
  )
}

function sameCoreTarget(a, b) {
  if (a.kind !== b.kind) return false
  if (a.kind === "api")
    return (
      a.endpoint === b.endpoint &&
      a.provider === b.provider &&
      a.model === b.model &&
      a.configRevision === b.configRevision
    )
  return a.connectionRef === b.connectionRef && a.model === b.model
}

function targetLabel(target) {
  if (target.kind === "api")
    return { kind: "api", endpoint: target.endpoint, provider: target.provider, model: target.model }
  return { kind: "subscription", connectionRef: target.connectionRef, model: target.model }
}

function releaseReason(reason) {
  if (reason === "cancelled" || reason === "expired") return reason
  if (reason === "completed") return "completed"
  return "failed"
}
