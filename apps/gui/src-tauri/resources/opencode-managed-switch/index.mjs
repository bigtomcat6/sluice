import { Plugin } from "@opencode/plugin"
import { setupManaged } from "./plugin-core.mjs"

/**
 * Product entry. `Plugin.define` is the 2.4.x setup form; the host owns
 * the context and the returned cleanup. No `ctx.server`, fork, hand-made host
 * or narrow facade is used.
 */
export default Plugin.define({
  id: "modelrouter.managed-accounts",
  async setup(ctx) {
    return setupManaged(ctx)
  },
})
