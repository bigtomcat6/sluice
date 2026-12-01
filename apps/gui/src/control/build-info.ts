// T5 injects these compile-time defines from the same build parameters as Core.
// Direct source execution is development only, never a same-release promise.
declare const __ROUTER_VERSION__: string
declare const __ROUTER_COMMIT__: string
export const CORE_BUILD = Object.freeze({
  version: typeof __ROUTER_VERSION__ === "undefined" ? "dev" : __ROUTER_VERSION__,
  commit: typeof __ROUTER_COMMIT__ === "undefined" ? "none" : __ROUTER_COMMIT__,
})
