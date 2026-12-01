/** Fixed prototype identities and bridge-only header names. */
export const MANAGED_PROVIDER_ID = "modelrouter-managed"
export const MANAGED_MODEL_ID = "modelresponses"
export const MANAGED_PACKAGE_FILE = "managed-provider.ts"

export const BRIDGE_AUTH_HEADER = "x-modelrouter-bridge-auth"
export const BINDING_HEADER = "x-modelrouter-binding"
export const SCOPE_HEADER = "x-modelrouter-scope"

export const ROUTER_SCOPE_CAPABILITY_HEADER = "x-modelrouter-scope-capability"
export const ROUTER_STRICT_HANDLE_HEADER = "x-modelrouter-strict-handle"

export const BRIDGE_PATH = "/v1/responses"
export const BRIDGE_METHOD = "POST"

export const DEFAULT_BINDING_TTL_MS = 10 * 60 * 1000

/** Canonical subscription origins are the only origins the bridge may map. */
export const CANONICAL_CHATGPT = "https://chatgpt.com"
export const CANONICAL_OPENAI = "https://api.openai.com"
