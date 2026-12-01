/**
 * Conditional trusted-provenance observer (D8).
 *
 * The OpenCode 2.4.x public API has no unified send→response→persisted
 * assistant correlation. This module implements only the approved conditional
 * MVP:
 *
 * - one owner, one epoch, one long-lived public event subscription ready before
 *   execution;
 * - one unclosed primary request per session;
 * - a user turn is confirmed by a delivered/steer prompt whose message ID is
 *   the only registered root in the first primary context;
 * - every primary send persists a bounded KV intent before the request, with
 *   the actual frozen target and credential generation;
 * - the bridge's actual complete request/response digest, the public step
 *   event's real assistant ID, and the public `session.context` persisted
 *   assistant content/native after commit must all agree before the step
 *   closes. The 2.4.x `session.step.ended` schema has no content field;
 *   only its real `assistantMessageID` is used, never a synthetic payload;
 * - only a closed step is written to the private provenance ledger.
 *
 * The observer keeps using the original raw canonical context and the public
 * `session.context` Info for actual request/response/assistant proof. The
 * binding's raw-history and projected-context digests are recorded in the
 * intent as independent evidence; the bridge's actual wire digest is attached
 * separately by the bridge. A provenance record names only the assistant IDs
 * produced by that actual response, never the old prefix.
 *
 * Multi-root batches, steer/retry ambiguity, a missing observer, KV failure,
 * cross-epoch or recovered intents, unknown matches and unclosed intents all
 * fail closed. No latest/FIFO/private-service guess is used.
 */

import { randomBytes, createHash } from "node:crypto"
import { createProvenanceRecord } from "./provenance.mjs"
import { digestCanonical, historyHasNativeState } from "./portable.mjs"

export class ObserverError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "ObserverError"
    this.code = code
  }
}

export class ProvenanceObserver {
  constructor(options) {
    this.scope = options.scope
    this.bridgeEpoch = options.bridgeEpoch
    this.storage = options.storage
    this.ledger = options.ledger
    this.sessionContext = options.sessionContext
    this.trace = options.trace ?? (() => {})
    this.now = options.now ?? Date.now
    this.prefix = `modelrouter-managed:${this.scope.scopeID}:intent:`
    this.candidates = new Map()
    this.activeRoot = new Map()
    this.intents = new Map()
    this.responses = new Map()
    this.pendingSteps = new Map()
    this.stepWaiters = new Map()
    this.completionTimeoutMs = options.completionTimeoutMs ?? 2000
    this.blocked = new Set()
    this.failed = false
    this.subscription = undefined
  }

  async recover() {
    if (this.failed) return false
    let entries = []
    let exhausted = false
    try {
      let after
      for (let page = 0; page < 4; page++) {
        const scan = await this.storage.scan({ prefix: this.prefix, after, limit: 256 })
        if (!isRecord(scan) || !Array.isArray(scan.entries) || scan.entries.length > 256)
          throw new ObserverError("observer_unavailable", "provenance intent scan is invalid")
        const next = scan.next
        if (next !== undefined && (typeof next !== "string" || next.length === 0))
          throw new ObserverError("observer_unavailable", "provenance intent cursor is invalid")
        if (next !== undefined && next === after)
          throw new ObserverError("observer_unavailable", "provenance intent cursor did not advance")
        if (next !== undefined && scan.entries.length === 0)
          throw new ObserverError("observer_unavailable", "provenance intent scan is incomplete")
        entries = entries.concat(scan.entries)
        if (next === undefined) {
          exhausted = true
          break
        }
        after = next
        if (entries.length >= 1024) break
      }
    } catch (error) {
      this.failed = true
      if (error instanceof ObserverError) throw error
      throw new ObserverError("observer_unavailable", "provenance intent store is unavailable")
    }
    // The scan bound is intentional: an unexhausted cursor is a fail-closed
    // result, never permission to treat the scanned prefix as complete.
    if (!exhausted) {
      this.failed = true
      throw new ObserverError("observer_unavailable", "provenance intent store is incomplete")
    }
    for (const entry of entries) {
      const intent = entry.value
      if (!isRecord(intent) || intent.status === "complete") continue
      if (typeof intent.sessionID === "string") this.blockSession(intent.sessionID, "open_intent_recovered")
      this.trace("observer.recover.intent", {
        sessionID: intent.sessionID,
        hostEpoch: intent.hostEpoch,
        status: intent.status,
      })
    }
    return this.blocked.size === 0
  }

  startEvents(eventDomain) {
    if (!eventDomain || typeof eventDomain.subscribe !== "function")
      throw new ObserverError("observer_unavailable", "public event subscription is unavailable")
    const abort = new AbortController()
    this.abort = abort
    const loop = (async () => {
      try {
        const stream = eventDomain.subscribe({
          types: ["session.inbox.delivered", "session.step.started", "session.step.failed", "session.step.ended",
            "session.execution.interrupted", "session.execution.failed"],
          signal: abort.signal,
        })
        for await (const event of stream) {
          if (abort.signal.aborted) break
          await this.onEvent(event)
        }
      } catch {
        if (!abort.signal.aborted) this.blockedAll("observer_stream_failed")
      } finally {
        if (!abort.signal.aborted) this.blockedAll("observer_stream_closed")
      }
    })()
    this.subscription = { abort, loop }
  }

  async stop() {
    this.blockedAll("observer_stopped")
    this.abort?.abort()
    try {
      await this.subscription?.loop
    } catch {}
    this.subscription = undefined
  }

  async onEvent(value) {
    if (!isRecord(value) || typeof value.type !== "string") return
    const data = isRecord(value.data) ? value.data : value
    const sessionID = typeof data.sessionID === "string" ? data.sessionID : undefined
    if (!sessionID) return
    if (value.type === "session.execution.interrupted" || value.type === "session.execution.failed") {
      if (this.intentForSession(sessionID)) this.blockSession(sessionID, "execution_terminated")
      return
    }
    if (value.type === "session.inbox.delivered") {
      const messageID = data.inboxID ?? data.messageID
      const candidate = typeof messageID === "string" ? this.candidateFor(sessionID, messageID) : undefined
      if (candidate) candidate.delivered = true
      return
    }
    if (value.type === "session.step.started") {
      const assistantID = data.assistantMessageID
      if (typeof assistantID !== "string" || assistantID.length === 0) return
      const candidate = this.activeCandidate(sessionID)
      if (!candidate) return
      candidate.assistantIDs.push(assistantID)
      this.trace("observer.step.started", { sessionID, assistantID })
      return
    }
    if (value.type === "session.step.failed") {
      const intent = this.intentForSession(sessionID)
      if (intent) {
        intent.status = "failed"
        this.intents.delete(intent.requestID)
        this.responses.delete(intent.requestID)
        this.pendingSteps.delete(intent.requestID)
        this.persist(intent).catch(() => {})
      }
      this.blockSession(sessionID, "step_failed")
      return
    }
    if (value.type === "session.step.ended") {
      // The fixed schema carries only assistantMessageID, finish, native, cost
      // and tokens. Reading event content here would reject every real step.
      const assistantID = data.assistantMessageID
      if (typeof assistantID !== "string" || assistantID.length === 0) {
        this.blockSession(sessionID, "observer_association_missing")
        return
      }
      try {
        const intent = this.intentForSession(sessionID)
        if (!intent) {
          // A step from another provider or a turn whose intent is already
          // closed is not this observer's send. It must not read or block.
          this.trace("observer.step.pending", { sessionID, assistantID })
          return
        }
        const candidate = this.candidateFor(sessionID, intent.humanRoot)
        if (!candidate || !candidate.assistantIDs.includes(assistantID))
          throw new ObserverError("observer_association_missing", "the step end was not announced by a step start")
        const message = await this.persistedAssistant(sessionID, assistantID)
        this.stepEnded(sessionID, assistantID, message.content)
      } catch (error) {
        this.blockSession(sessionID, error?.code ?? "step_ended_invalid")
      }
    }
  }

  /**
   * Read the exact committed assistant Info through the only public message
   * API, `session.context`. A missing, duplicated or non-assistant identity is
   * an explicit failure; it is never replaced with empty history.
   */
  async persistedAssistant(sessionID, assistantID) {
    if (typeof this.sessionContext !== "function")
      throw new ObserverError("observer_unavailable", "public session context is unavailable")
    let messages
    try {
      messages = await this.sessionContext(sessionID, { signal: this.abort?.signal })
    } catch {
      throw new ObserverError("observer_unavailable", "public session context could not be read")
    }
    if (!Array.isArray(messages))
      throw new ObserverError("observer_unavailable", "public session context is invalid")
    const matches = messages.filter((item) => isRecord(item) && item.id === assistantID)
    if (matches.length === 0)
      throw new ObserverError("observer_association_missing", "the committed assistant message is unavailable")
    if (matches.length > 1)
      throw new ObserverError("observer_association_ambiguous", "the committed assistant identity is not unique")
    if (matches[0].type !== "assistant")
      throw new ObserverError("observer_association_missing", "the committed message is not an assistant message")
    return matches[0]
  }

  recordPrompt(event) {
    const sessionID = event?.sessionID
    const messageID = event?.messageID
    if (typeof sessionID !== "string" || typeof messageID !== "string")
      throw new ObserverError("observer_unavailable", "prompt event identity is invalid")
    const list = this.candidates.get(sessionID) ?? new Map()
    list.set(messageID, {
      sessionID,
      messageID,
      delivery: typeof event.delivery === "string" ? event.delivery : "queue",
      delivered: false,
      binding: undefined,
      assistantIDs: [],
    })
    this.candidates.set(sessionID, list)
    this.trace("observer.prompt", { sessionID, messageID, delivery: event.delivery })
  }

  candidateFor(sessionID, messageID) {
    return this.candidates.get(sessionID)?.get(messageID)
  }

  activeCandidate(sessionID) {
    const root = this.activeRoot.get(sessionID)
    return root === undefined ? undefined : this.candidateFor(sessionID, root)
  }

  hasCandidate(sessionID, messageID) {
    return this.candidateFor(sessionID, messageID) !== undefined
  }

  /** Bounded wait for the public delivered signal before the first context. */
  async waitDelivered(sessionID, messageID, timeoutMs = 2000) {
    const candidate = this.candidateFor(sessionID, messageID)
    if (!candidate || candidate.delivered || candidate.delivery === "steer") return true
    const deadline = Date.now() + timeoutMs
    while (Date.now() < deadline) {
      await new Promise((resolve) => setTimeout(resolve, 5))
      if (this.blocked.has(sessionID)) return false
      if (candidate.delivered) return true
    }
    return candidate.delivered
  }

  /** The first primary context must prove its root is the only confirmed one. */
  confirmRoot(sessionID, humanRoot) {
    if (this.failed) throw new ObserverError("observer_blocked", "the public event observer is unavailable")
    if (this.blocked.has(sessionID))
      throw new ObserverError("observer_blocked", "an unclosed provenance intent blocks this session")
    const candidate = this.candidateFor(sessionID, humanRoot)
    if (!candidate) throw new ObserverError("turn_unconfirmed", "no prompt was observed for this root")
    if (!candidate.delivered && candidate.delivery !== "steer")
      throw new ObserverError("turn_unconfirmed", "the prompt was not delivered or steered before this context")
    if (candidate.binding && candidate.binding.state !== "active")
      throw new ObserverError("binding_terminal", "the observed turn binding is terminal")
    this.activeRoot.set(sessionID, humanRoot)
    return candidate
  }

  bindRoot(sessionID, humanRoot, binding) {
    const candidate = this.candidateFor(sessionID, humanRoot)
    if (!candidate) throw new ObserverError("turn_ambiguous", "cannot bind an unconfirmed root")
    candidate.binding = binding
  }

  currentBinding(sessionID) {
    if (this.failed) throw new ObserverError("observer_blocked", "the public event observer is unavailable")
    if (this.blocked.has(sessionID))
      throw new ObserverError("observer_blocked", "an unclosed provenance intent blocks this session")
    const candidate = this.activeCandidate(sessionID)
    if (!candidate) throw new ObserverError("turn_unconfirmed", "no confirmed primary turn for this session")
    if (!candidate.binding || candidate.binding.state !== "active")
      throw new ObserverError("binding_required", "the primary turn has no active managed binding")
    return { candidate, binding: candidate.binding }
  }

  /**
   * Public `session.model.request` hook, before a primary provider request.
   * Persists the intent and returns the private request ID. Auxiliary kinds
   * never consume the primary slot.
   */
  async beforeSend(event) {
    if (event?.kind !== "primary")
      throw new ObserverError("auxiliary_not_supported", "the managed provider only serves the primary request")
    const sessionID = event.sessionID
    if (typeof sessionID !== "string" || sessionID.length === 0)
      throw new ObserverError("observer_unavailable", "session identity is unavailable")
    const { candidate, binding } = this.currentBinding(sessionID)
    if (this.intentForSession(sessionID))
      throw new ObserverError("intent_open", "another primary send is still unclosed")
    const target = binding.historyTarget
    if (!target) throw new ObserverError("credential_unavailable", "the frozen target identity is unavailable")
    const credentialGeneration = binding.credential?.identityDigest
    if (binding.target.kind === "subscription" && !credentialGeneration)
      throw new ObserverError("credential_unavailable", "the frozen credential generation is unavailable")
    const requestID = randomBytes(18).toString("base64url")
    const projection = binding.projection
    if (!projection) throw new ObserverError("observer_unavailable", "the actual context projection is unavailable")
    const intent = {
      version: 1,
      scopeID: this.scope.scopeID,
      hostEpoch: this.bridgeEpoch,
      sessionID,
      humanRoot: candidate.messageID,
      affinity: binding.affinity,
      selectionRevision: binding.claim.selectionRevision,
      bindingID: binding.claim.bindingID,
      target: { ...target },
      ...(credentialGeneration === undefined ? {} : { credentialGeneration }),
      rawHistoryDigest: projection.rawDigest,
      projectedContextDigest: projection.digest,
      projectionTargetDigest: digestCanonical(projection.target),
      requestID,
      status: "open",
      step: undefined,
      createdAt: this.now(),
    }
    this.intents.set(requestID, intent)
    binding.activeRequestID = requestID
    await this.persist(intent)
    this.trace("observer.intent.open", { sessionID, requestID, bindingID: binding.claim.bindingID })
    return requestID
  }

  /** Attach the exact bridge request digest before any upstream send. */
  attachRequest(requestID, digest) {
    const intent = this.intents.get(requestID)
    if (!intent) return false
    if (typeof digest !== "string" || !/^[0-9a-f]{64}$/.test(digest))
      throw new ObserverError("observer_request_invalid", "the bridge request digest is invalid")
    intent.requestDigest = digest
    this.trace("observer.request", { requestID, digest })
    return true
  }

  attachResponse(requestID, observation) {
    const intent = this.intents.get(requestID)
    if (!intent) return false
    this.responses.set(requestID, observation)
    const pending = this.pendingSteps.get(requestID)
    if (pending) {
      this.pendingSteps.delete(requestID)
      try {
        this.completeStep(intent, intent.sessionID, pending.assistantID, pending.content)
      } catch (error) {
        this.blockSession(intent.sessionID, error?.code ?? "observer_association_missing")
      }
    }
    this.trace("observer.response", {
      requestID,
      responseID: observation?.responseID,
      complete: observation?.complete === true,
      outputItems: observation?.output?.length ?? 0,
    })
    return true
  }

  /** Public step end. Associate the persisted Info with the one actual send. */
  stepEnded(sessionID, assistantID, content) {
    const open = [...this.intents.values()].filter(
      (intent) => intent.sessionID === sessionID && intent.status === "open",
    )
    if (open.length === 0) {
      this.trace("observer.step.pending", { sessionID, assistantID })
      return false
    }
    if (open.length > 1)
      throw new ObserverError("observer_association_ambiguous", "more than one open intent belongs to this session")
    const intent = open[0]
    if (intent.step) {
      if (intent.step.assistantID === assistantID) return true
      throw new ObserverError("observer_association_ambiguous", "the open intent already closed another step")
    }
    const observation = this.responses.get(intent.requestID)
    if (!observation) {
      const pending = this.pendingSteps.get(intent.requestID)
      if (pending && pending.assistantID !== assistantID)
        throw new ObserverError("observer_association_ambiguous", "two step identities await one response")
      this.pendingSteps.set(intent.requestID, { assistantID, content })
      return false
    }
    if (!sameStepContent(content, observation.output))
      throw new ObserverError("observer_association_missing", "the persisted assistant does not match the actual response")
    this.completeStep(intent, sessionID, assistantID, content)
    return true
  }

  completeStep(intent, sessionID, assistantID, content) {
    if (intent.step) throw new ObserverError("observer_association_ambiguous", "intent already has a step")
    if (intent.status !== "open")
      throw new ObserverError("observer_association_missing", "the intent is not open")
    if (intent.sessionID !== sessionID)
      throw new ObserverError("observer_scope_changed", "the step session does not match the intent")
    if (intent.hostEpoch !== this.bridgeEpoch)
      throw new ObserverError("observer_scope_changed", "the step epoch does not match the intent")
    const observation = this.responses.get(intent.requestID)
    if (!observation || observation.complete !== true)
      throw new ObserverError("observer_association_missing", "the actual response was not observed completely")
    if (typeof intent.requestDigest !== "string" || !/^[0-9a-f]{64}$/.test(intent.requestDigest))
      throw new ObserverError("observer_request_missing", "the actual bridge request was not observed")
    if (!sameStepContent(content, observation.output))
      throw new ObserverError("observer_association_missing", "the persisted assistant does not match the actual response")
    intent.step = {
      assistantID,
      tokenDigest: digestCanonical(projectPersistedContent(content)),
      responseID: observation.responseID,
      responseDigest: observation.digest,
      requestDigest: intent.requestDigest,
    }
    this.trace("observer.step.complete", { requestID: intent.requestID, assistantID })
    this.stepWaiters.get(intent.requestID)?.resolve()
  }

  /**
   * Close every completed step whose persisted assistant message is now
   * available. Call at the next context, before the history gate. A record is
   * written only when the frozen intent, the step's real assistant ID, the
   * persisted Info and the canonical prefix all match.
   */
  async closeCompletedSteps(event, binding) {
    const intents = [...this.intents.values()].filter(
      (intent) =>
        intent.bindingID === binding.claim?.bindingID &&
        intent.sessionID === event.sessionID &&
        intent.status === "open" &&
        intent.step,
    )
    if (intents.length === 0) return
    if (!Array.isArray(event.messages))
      throw new ObserverError("observer_association_missing", "the canonical context is unavailable")
    if (binding.state !== "active")
      throw new ObserverError("observer_scope_changed", "the completed step binding is not active")
    let persisted
    try {
      persisted = await this.sessionContext(event.sessionID, { signal: this.abort?.signal })
    } catch {
      throw new ObserverError("observer_unavailable", "public session context is unavailable")
    }
    if (!Array.isArray(persisted))
      throw new ObserverError("observer_unavailable", "public session context is invalid")
    for (const intent of intents) {
      this.assertFrozenIntent(intent, binding, event.sessionID)
      const step = intent.step
      const matches = persisted.filter((item) => isRecord(item) && item.id === step.assistantID)
      if (matches.length === 0)
        throw new ObserverError("observer_association_missing", "the committed assistant message is unavailable")
      if (matches.length > 1)
        throw new ObserverError("observer_association_ambiguous", "the committed assistant identity is not unique")
      const message = matches[0]
      if (message.type !== "assistant")
        throw new ObserverError("observer_association_missing", "the committed message is not an assistant message")
      let first = -1
      let last = -1
      for (let index = 0; index < event.messages.length; index++) {
        const item = event.messages[index]
        if (!isRecord(item) || item.id !== step.assistantID) continue
        if (first < 0) first = index
        last = index
      }
      if (first < 0)
        throw new ObserverError("observer_association_missing", "the committed assistant is outside the canonical context")
      if (last !== first)
        throw new ObserverError("observer_association_ambiguous", "the canonical assistant identity is not unique")
      const canonical = event.messages[first]
      const persistedTokens = projectPersistedContent(message.content)
      if (digestCanonical(persistedTokens) !== step.tokenDigest)
        throw new ObserverError("history_tampered", "the persisted assistant content changed")
      if (!sameTokens(persistedTokens, canonicalTokens(canonical)))
        throw new ObserverError("history_tampered", "the canonical context does not match the persisted assistant")

      const prefix = prefixThroughStep(event.messages, first, canonical)
      const target = binding.historyTarget
      if (!target) throw new ObserverError("credential_unavailable", "the frozen target identity is unavailable")
      // The ledger is subscription-target replay proof. API targets never
      // replay bound provider state; their continuation is rejected by the
      // public history gate, so they close the intent without a record.
      const record =
        target.kind === "subscription" && historyHasNativeState(prefix)
          ? createProvenanceRecord({
              target,
              sessionAffinity: binding.affinity,
              hostEpoch: this.bridgeEpoch,
              responseID: step.responseID,
              messageIDs: [step.assistantID],
              messages: prefix,
            })
          : undefined
      const completed = {
        ...intent,
        status: "complete",
        messageCount: prefix.length,
        digest: digestCanonical(prefix),
        completedAt: this.now(),
      }
      await this.persist(completed)
      if (record) this.ledger.write(record)
      this.intents.delete(intent.requestID)
      this.responses.delete(intent.requestID)
      this.pendingSteps.delete(intent.requestID)
      this.trace("observer.intent.complete", {
        sessionID: event.sessionID,
        requestID: intent.requestID,
        assistantID: step.assistantID,
        messageCount: prefix.length,
      })
    }
    if (binding.activeRequestID && !this.intents.has(binding.activeRequestID)) binding.activeRequestID = undefined
  }

  /** The completion may only use the target/credential/root frozen before send. */
  assertFrozenIntent(intent, binding, sessionID) {
    if (intent.hostEpoch !== this.bridgeEpoch)
      throw new ObserverError("observer_scope_changed", "the intent epoch changed")
    if (intent.sessionID !== sessionID)
      throw new ObserverError("observer_scope_changed", "the intent session changed")
    if (intent.humanRoot !== binding.humanRoot)
      throw new ObserverError("observer_scope_changed", "the intent root changed")
    if (intent.affinity !== binding.affinity)
      throw new ObserverError("observer_scope_changed", "the intent affinity changed")
    if (intent.bindingID !== binding.claim?.bindingID)
      throw new ObserverError("observer_scope_changed", "the intent binding changed")
    if (intent.selectionRevision !== binding.claim?.selectionRevision)
      throw new ObserverError("observer_scope_changed", "the intent selection revision changed")
    const target = binding.historyTarget
    if (!target) throw new ObserverError("credential_unavailable", "the frozen target identity is unavailable")
    if (!isRecord(intent.target) || digestCanonical(intent.target) !== digestCanonical(target))
      throw new ObserverError("observer_target_changed", "the frozen target identity changed")
    const generation = binding.credential?.identityDigest
    if ((intent.credentialGeneration ?? undefined) !== (generation ?? undefined))
      throw new ObserverError("observer_credential_changed", "the frozen credential generation changed")
    this.assertFrozenProjection(intent, binding, target)
  }

  /**
   * The projection recorded by the actual context hook is part of the frozen
   * send proof. It must still belong to this binding, root, target and epoch;
   * a missing or replaced projection is a hard failure.
   */
  assertFrozenProjection(intent, binding, target) {
    const projection = binding.projection
    if (!projection) throw new ObserverError("observer_unavailable", "the actual context projection is unavailable")
    if (projection.handle !== binding.handle)
      throw new ObserverError("observer_scope_changed", "the projection binding handle changed")
    if (projection.bindingID !== binding.claim?.bindingID)
      throw new ObserverError("observer_scope_changed", "the projection binding changed")
    if (projection.selectionRevision !== binding.claim?.selectionRevision)
      throw new ObserverError("observer_scope_changed", "the projection selection revision changed")
    if (projection.sessionID !== binding.sessionID)
      throw new ObserverError("observer_scope_changed", "the projection session changed")
    if (projection.humanRoot !== binding.humanRoot)
      throw new ObserverError("observer_scope_changed", "the projection root changed")
    if (projection.hostEpoch !== this.bridgeEpoch)
      throw new ObserverError("observer_scope_changed", "the projection epoch changed")
    if (digestCanonical(projection.target) !== digestCanonical(target))
      throw new ObserverError("observer_target_changed", "the projection target changed")
    if (intent.rawHistoryDigest !== projection.rawDigest)
      throw new ObserverError("history_tampered", "the raw history digest changed before send")
    if (intent.projectedContextDigest !== projection.digest)
      throw new ObserverError("history_tampered", "the projected context digest changed before send")
    if (intent.projectionTargetDigest !== digestCanonical(projection.target))
      throw new ObserverError("observer_target_changed", "the projection target proof changed")
  }

  /**
   * Close completed steps from an older binding before a new root is claimed.
   * The current context still carries the older prefix, so this is the only
   * safe place to finish the final response of a turn.
   */
  async closePrevious(event, previousBindings) {
    const intent = this.intentForSession(event.sessionID)
    if (!intent) return
    try {
      const binding = previousBindings.find((item) => item?.claim?.bindingID === intent.bindingID)
      if (!binding || binding.state !== "active")
        throw new ObserverError("observer_scope_changed", "the prior intent binding is unavailable")
      this.assertFrozenIntent(intent, binding, event.sessionID)
      // The runner can reach this hook before the public subscriber consumes
      // the prior committed step. Wait outside the consumer and any KV work.
      await this.waitForStep(intent)
      await this.closeCompletedSteps(event, binding)
    } catch (error) {
      this.blockSession(event.sessionID, error?.code ?? "observer_completion_failed")
      throw error
    }
  }

  async waitForStep(intent) {
    if (this.failed || this.blocked.has(intent.sessionID))
      throw new ObserverError("observer_blocked", "the observer blocks this session")
    if (intent.step) return
    if (this.stepWaiters.has(intent.requestID))
      throw new ObserverError("observer_association_ambiguous", "two contexts await the same primary intent")
    let timer
    try {
      await new Promise((resolve) => {
        this.stepWaiters.set(intent.requestID, { sessionID: intent.sessionID, resolve })
        timer = setTimeout(() => {
          this.blockSession(intent.sessionID, "observer_completion_timeout")
        }, this.completionTimeoutMs)
      })
    } finally {
      clearTimeout(timer)
      this.stepWaiters.delete(intent.requestID)
    }
    if (this.failed || this.blocked.has(intent.sessionID) || !intent.step)
      throw new ObserverError("observer_blocked", "the observer could not prove prior step completion")
  }

  /** Target-compatible records already written for this binding's affinity/epoch. */
  sourcesForBinding(binding) {
    if (!binding.credential?.target) return []
    // A single damaged prior record is isolated; the private root and
    // enumeration bounds still fail closed.
    const records = this.ledger.read(
      { sessionAffinity: binding.affinity, hostEpoch: this.bridgeEpoch },
      { skipInvalidRecords: true },
    )
    return records.filter((record) => compatible(record.target, binding.credential.target))
  }

  intentForSession(sessionID) {
    for (const intent of this.intents.values()) if (intent.sessionID === sessionID) return intent
    return undefined
  }

  executionBlocked(sessionID) {
    return this.failed || this.blocked.has(sessionID)
  }

  blockSession(sessionID, reason) {
    this.blocked.add(sessionID)
    for (const waiter of this.stepWaiters.values()) if (waiter.sessionID === sessionID) waiter.resolve()
    this.trace("observer.block", { sessionID, reason })
  }

  blockedAll(reason) {
    this.failed = true
    for (const sessionID of this.candidates.keys()) this.blockSession(sessionID, reason)
  }

  async persist(intent) {
    if (!this.storage) throw new ObserverError("observer_unavailable", "provenance intent storage is unavailable")
    try {
      await this.storage.set(`${this.prefix}${intent.sessionID}:${intent.requestID}`, intent)
    } catch {
      this.blockSession(intent.sessionID, "intent_store_failed")
      throw new ObserverError("observer_unavailable", "provenance intent could not be persisted")
    }
  }
}

/** Parse the private local Responses SSE relay and keep the actual response. */
export async function captureResponses(response) {
  if (!response || typeof response.clone !== "function") return undefined
  let text
  try {
    text = await readBoundedText(response.clone())
  } catch {
    return undefined
  }
  if (text === undefined) return undefined
  const { responseID, output, complete } = parseResponsesSSE(text)
  if (!complete) return undefined
  return Object.freeze({
    responseID,
    output: Object.freeze(output),
    complete: true,
    digest: digestCanonical(output),
  })
}

async function readBoundedText(response) {
  if (!response.body) return ""
  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let text = ""
  let bytes = 0
  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    bytes += value.byteLength
    if (bytes > 64 * 1024 * 1024) {
      await reader.cancel().catch(() => {})
      return undefined
    }
    text += decoder.decode(value, { stream: true })
  }
  text += decoder.decode()
  return text
}

export function parseResponsesSSE(text) {
  const events = []
  for (const line of text.split(/\r?\n/)) {
    if (!line.startsWith("data:")) continue
    const payload = line.slice(5).trim()
    if (payload === "" || payload === "[DONE]") continue
    try {
      events.push(JSON.parse(payload))
    } catch {
      return { responseID: undefined, output: [], complete: false }
    }
  }
  let responseID
  let output = []
  let complete = false
  for (const event of events) {
    if (!isRecord(event)) continue
    if (event.type === "response.created" && isRecord(event.response) && typeof event.response.id === "string")
      responseID = event.response.id
    if (event.type === "response.output_item.done" && isRecord(event.item)) output.push(event.item)
    if (event.type === "response.completed" && isRecord(event.response)) {
      responseID = typeof event.response.id === "string" ? event.response.id : responseID
      if (Array.isArray(event.response.output)) output = event.response.output
      complete = true
    }
  }
  return { responseID, output, complete }
}

function prefixThroughStep(messages, assistantIndex, assistant) {
  let end = assistantIndex + 1
  const hasToolCall = Array.isArray(assistant?.content) && assistant.content.some((part) => part?.type === "tool-call")
  if (hasToolCall) {
    while (end < messages.length && messages[end]?.role === "tool") end++
  }
  return messages.slice(0, end)
}

function sameStepContent(content, output) {
  const step = projectPersistedContent(content)
  const response = projectResponseOutput(output)
  if (step.length === 0 || response.length === 0) return false
  return sameTokens(step, response)
}

/**
 * The public SessionMessage.Info projection. `native` is the provider's own
 * replay record (for OpenAI: itemId, phase and reasoningEncryptedContent),
 * not the canonical `providerMetadata.openai` wrapper. Phase presence and a
 * legal null are preserved; they are never dropped or treated as absent.
 */
function projectPersistedContent(content) {
  if (!Array.isArray(content))
    throw new ObserverError("observer_content_invalid", "the persisted assistant content is invalid")
  const tokens = []
  for (const part of content) {
    if (!isRecord(part))
      throw new ObserverError("observer_content_invalid", "the persisted assistant part is invalid")
    if (part.type === "text" && typeof part.text === "string") {
      const native = persistedNative(part)
      const phasePresent = isRecord(native) && hasOwn(native, "phase")
      const phase = isRecord(native) ? native.phase ?? null : null
      if (phasePresent && phase !== null && phase !== "commentary" && phase !== "final_answer")
        throw new ObserverError("observer_content_invalid", "the persisted text phase is invalid")
      tokens.push({
        kind: "text",
        itemId: nativeItemId(native, "observer_content_invalid"),
        text: part.text,
        phasePresent,
        phase,
      })
      continue
    }
    if (part.type === "reasoning" && typeof part.text === "string") {
      const native = persistedNative(part)
      const encryptedPresent = isRecord(native) && hasOwn(native, "reasoningEncryptedContent")
      const encrypted = isRecord(native) ? native.reasoningEncryptedContent ?? null : null
      if (encrypted !== null && typeof encrypted !== "string")
        throw new ObserverError("observer_content_invalid", "the persisted reasoning state is invalid")
      tokens.push({
        kind: "reasoning",
        itemId: nativeItemId(native, "observer_content_invalid"),
        text: part.text,
        encryptedPresent,
        encrypted,
      })
      continue
    }
    if (part.type === "tool" && isRecord(part.state)) {
      if (typeof part.id !== "string" || part.id.length === 0 || typeof part.name !== "string" || part.name.length === 0)
        throw new ObserverError("observer_content_invalid", "the persisted tool identity is invalid")
      const native = persistedNative(part)
      tokens.push({
        kind: "tool-call",
        itemId: nativeItemId(native, "observer_content_invalid"),
        id: part.id,
        name: part.name,
        input: persistedToolInput(part.state),
      })
      continue
    }
    throw new ObserverError("observer_content_invalid", "the persisted assistant part type is not supported")
  }
  return tokens
}

function persistedNative(part) {
  if (part.native === undefined) return undefined
  if (!isRecord(part.native))
    throw new ObserverError("observer_content_invalid", "the persisted native state is invalid")
  return part.native
}

function persistedToolInput(state) {
  if (state.status === "streaming") {
    if (typeof state.input !== "string")
      throw new ObserverError("observer_content_invalid", "the persisted streaming tool input is invalid")
    return parseJSON(state.input, "observer_content_invalid")
  }
  if (!isRecord(state.input))
    throw new ObserverError("observer_content_invalid", "the persisted tool input is invalid")
  return state.input
}

/**
 * The actual bridge response projection. The fixed OpenAI adapter always
 * writes reasoningEncryptedContent (null when upstream omits it), and a
 * message item's phase is the text part's native phase. Message content is
 * joined exactly as the adapter joins streamed text.
 */
function projectResponseOutput(output) {
  if (!Array.isArray(output))
    throw new ObserverError("observer_response_invalid", "the actual response output is invalid")
  const tokens = []
  for (const item of output) {
    if (!isRecord(item))
      throw new ObserverError("observer_response_invalid", "the actual response item is invalid")
    if (item.type === "message" && item.role === "assistant") {
      const itemId = responseItemId(item)
      const phasePresent = hasOwn(item, "phase")
      const phase = phasePresent ? item.phase : null
      if (phasePresent && phase !== null && phase !== "commentary" && phase !== "final_answer")
        throw new ObserverError("observer_response_invalid", "the actual response message phase is invalid")
      if (item.content !== undefined && !Array.isArray(item.content))
        throw new ObserverError("observer_response_invalid", "the actual response message content is invalid")
      let text = ""
      let hasText = false
      for (const part of item.content ?? []) {
        if (!isRecord(part) || part.type !== "output_text" || typeof part.text !== "string")
          throw new ObserverError("observer_response_invalid", "the actual response message content is not text")
        text += part.text
        hasText = true
      }
      // A message item without output text produces no persisted text part.
      if (hasText) tokens.push({ kind: "text", itemId, text, phasePresent, phase })
      continue
    }
    if (item.type === "reasoning") {
      const encrypted = item.encrypted_content ?? null
      if (encrypted !== null && typeof encrypted !== "string")
        throw new ObserverError("observer_response_invalid", "the actual response reasoning state is invalid")
      tokens.push({
        kind: "reasoning",
        itemId: responseItemId(item),
        text: responseReasoningText(item),
        // The fixed adapter always emits this key; an absent upstream value is
        // a legal null, never a dropped field.
        encryptedPresent: true,
        encrypted,
      })
      continue
    }
    if (item.type === "function_call") {
      if (typeof item.name !== "string" || item.name.length === 0)
        throw new ObserverError("observer_response_invalid", "the actual response function name is invalid")
      if (typeof item.arguments !== "string")
        throw new ObserverError("observer_response_invalid", "the actual response function arguments are invalid")
      tokens.push({
        kind: "tool-call",
        itemId: responseItemId(item),
        id: requiredResponseId(item.call_id ?? item.id),
        name: item.name,
        input: parseJSON(item.arguments, "observer_response_invalid"),
      })
      continue
    }
    throw new ObserverError("observer_response_invalid", "the actual response item type is not supported")
  }
  return tokens
}

function responseItemId(item) {
  return requiredResponseId(item.id)
}

function requiredResponseId(value) {
  if (typeof value !== "string" || value.length === 0)
    throw new ObserverError("observer_response_invalid", "the actual response identity is invalid")
  return value
}

function responseReasoningText(item) {
  const summary = item.summary === undefined ? undefined : reasoningPartsText(item.summary)
  const content = item.content === undefined ? undefined : reasoningPartsText(item.content)
  if (summary !== undefined && content !== undefined && summary !== content)
    throw new ObserverError("observer_response_invalid", "the actual response reasoning summary and content conflict")
  return summary ?? content ?? ""
}

function reasoningPartsText(parts) {
  if (!Array.isArray(parts))
    throw new ObserverError("observer_response_invalid", "the actual response reasoning parts are invalid")
  return parts
    .map((part) => {
      if (!isRecord(part) || typeof part.text !== "string")
        throw new ObserverError("observer_response_invalid", "the actual response reasoning part is invalid")
      return part.text
    })
    .join("\n")
}

/** The canonical context uses `providerMetadata.openai`, not the Info native. */
function canonicalTokens(message) {
  const tokens = []
  if (!Array.isArray(message?.content))
    throw new ObserverError("history_tampered", "the canonical assistant content is invalid")
  for (const part of message.content) {
    if (!isRecord(part))
      throw new ObserverError("history_tampered", "the canonical assistant part is invalid")
    if (part.type === "text" && typeof part.text === "string") {
      const openai = canonicalNative(part)
      const phasePresent = isRecord(openai) && hasOwn(openai, "phase")
      const phase = isRecord(openai) ? openai.phase ?? null : null
      if (phasePresent && phase !== null && phase !== "commentary" && phase !== "final_answer")
        throw new ObserverError("history_tampered", "the canonical text phase is invalid")
      tokens.push({
        kind: "text",
        itemId: nativeItemId(openai, "history_tampered"),
        text: part.text,
        phasePresent,
        phase,
      })
      continue
    }
    if (part.type === "reasoning" && typeof part.text === "string") {
      const openai = canonicalNative(part)
      const encryptedPresent = isRecord(openai) && hasOwn(openai, "reasoningEncryptedContent")
      const encrypted = isRecord(openai) ? openai.reasoningEncryptedContent ?? null : null
      if (encrypted !== null && typeof encrypted !== "string")
        throw new ObserverError("history_tampered", "the canonical reasoning state is invalid")
      tokens.push({
        kind: "reasoning",
        itemId: nativeItemId(openai, "history_tampered"),
        text: part.text,
        encryptedPresent,
        encrypted,
      })
      continue
    }
    if (part.type === "tool-call") {
      if (typeof part.id !== "string" || typeof part.name !== "string")
        throw new ObserverError("history_tampered", "the canonical tool identity is invalid")
      tokens.push({
        kind: "tool-call",
        itemId: nativeItemId(canonicalNative(part), "history_tampered"),
        id: part.id,
        name: part.name,
        input: part.input,
      })
      continue
    }
    throw new ObserverError("history_tampered", "the canonical assistant part type is not supported")
  }
  return tokens
}

function canonicalNative(part) {
  const metadata = part.providerMetadata
  if (metadata === undefined) return undefined
  if (!isRecord(metadata) || !isRecord(metadata.openai))
    throw new ObserverError("history_tampered", "the canonical provider state is invalid")
  return metadata.openai
}

function nativeItemId(native, code) {
  if (!isRecord(native) || native.itemId === undefined) return null
  if (typeof native.itemId !== "string" || native.itemId.length === 0)
    throw new ObserverError(code, "the native item identity is invalid")
  return native.itemId
}

function parseJSON(value, code) {
  try {
    return JSON.parse(value)
  } catch {
    throw new ObserverError(code, "the projected content is not valid JSON")
  }
}

function sameTokens(a, b) {
  if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false
  for (let index = 0; index < a.length; index++) {
    if (digestCanonical(a[index]) !== digestCanonical(b[index])) return false
  }
  return true
}

function compatible(record, target) {
  if (record.kind !== target.kind) return false
  if (record.methodID !== target.methodID) return false
  if (record.model !== target.model) return false
  if (record.backend !== target.backend) return false
  if (record.connectionID !== target.connectionID) return false
  return record.identityDigest === target.identityDigest
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function hasOwn(value, key) {
  return Object.prototype.hasOwnProperty.call(value, key)
}

export function prefixDigest(messages) {
  return digestCanonical(messages)
}

// Kept for an explicit digest of one step's persisted content.
export function stepDigest(content) {
  return createHash("sha256").update(JSON.stringify(content)).digest("hex")
}
