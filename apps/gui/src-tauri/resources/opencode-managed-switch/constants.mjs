/**
 * Fixed identities and private bridge limits for the managed OpenCode switch.
 *
 * These values are not user configuration. The provider/model IDs are the
 * explicit managed pair; the bridge headers are plugin-private and never cross
 * to Core, the WebView or an upstream provider.
 */

export const MANAGED_PROVIDER_ID = "modelrouter-managed"
export const MANAGED_MODEL_ID = "modelresponses"
export const MANAGED_MODEL_REF = `${MANAGED_PROVIDER_ID}/${MANAGED_MODEL_ID}`
export const MANAGED_PACKAGE_FILE = "managed-provider.mjs"

/**
 * Compatibility is pinned to the one release this resource was built and
 * tested against, not a moving minor range. The host string is admitted only
 * when it is exactly this value; the same static refusal code is also written
 * to the Native binding marker.
 */
export const TESTED_OPENCODE_VERSION = "2.4.2"
export const OPENCODE_VERSION_UNSUPPORTED = "opencode_version_unsupported"

export const BRIDGE_PATH = "/v1/responses"
export const BRIDGE_METHOD = "POST"
export const BRIDGE_AUTH_HEADER = "x-modelrouter-bridge-auth"
export const BRIDGE_SCOPE_HEADER = "x-modelrouter-scope"
export const BRIDGE_BINDING_HEADER = "x-modelrouter-binding"
export const BRIDGE_SEND_HEADER = "x-modelrouter-send"
export const BRIDGE_REQUEST_HEADER = "x-modelrouter-managed-request"
export const BRIDGE_RPC_PATH = "/v1/modelrouter-managed/rpc"

export const CANONICAL_CHATGPT = "https://chatgpt.com"
export const CANONICAL_OPENAI = "https://api.openai.com"

export const DEFAULT_BINDING_TTL_MS = 10 * 60 * 1000
export const MAX_BRIDGE_BODY = 4 * 1024 * 1024
export const MAX_RESPONSE_BYTES = 64 * 1024 * 1024

export const CORE_MANAGED_PATH = "/api/v3/opencode-managed"
export const CORE_PLUGIN_STATE_PATH = `${CORE_MANAGED_PATH}/plugin/state`
export const CORE_PLUGIN_CATALOG_PATH = `${CORE_MANAGED_PATH}/plugin/catalog`
export const CORE_PLUGIN_CLAIMS_PATH = `${CORE_MANAGED_PATH}/plugin/claims`
export const CORE_PLUGIN_PERMITS_PATH = `${CORE_MANAGED_PATH}/plugin/send-permits`
export const CORE_PLUGIN_RELEASE_PATH = `${CORE_MANAGED_PATH}/plugin/release`

export const CLAIM_CONFLICT_RETRIES = 3
export const CATALOG_CONFLICT_RETRIES = 3

export const LEDGER_MAX_RECORDS = 256
export const LEDGER_MAX_BYTES = 4 * 1024 * 1024

export const RELEASE_REASONS = Object.freeze(["completed", "cancelled", "failed", "expired"])
