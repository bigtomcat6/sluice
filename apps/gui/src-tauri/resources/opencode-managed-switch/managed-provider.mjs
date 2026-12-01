/**
 * File-loaded provider package for the fixed managed model.
 *
 * The compiled host exposes Effect, not @opencode/ai. The pinned local AI
 * companion uses the same host Effect runtime as this entry. The host loads
 * this file lazily on model resolution; `provider-entry.mjs` enforces the live
 * same-process plugin admission before reading the private capability or
 * rendezvous. It never resolves a credential, claims a binding or performs a
 * provider request. The account choice travels only in the per-request bridge
 * binding, never in model settings or the request body.
 */

import { Effect } from "effect"
import { Auth, Endpoint, LanguageModel, OpenAIResponses, Route } from "./managed-provider-ai.mjs"
import { createManagedProviderModel } from "./provider-entry.mjs"

export const model = (modelID, raw) =>
  createManagedProviderModel(
    { Auth, Effect, Endpoint, LanguageModel, OpenAIResponses, Route },
    modelID,
    raw,
  )
