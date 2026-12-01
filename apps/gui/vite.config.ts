import { defineConfig } from "vitest/config";
import vue from "@vitejs/plugin-vue";
import { fileURLToPath } from "node:url";
import { releaseDefines } from "../../scripts/build-tui-options.ts";

export default defineConfig({
  plugins: [vue()],
  define: process.env.ROUTER_VERSION !== undefined || process.env.ROUTER_COMMIT !== undefined
    ? releaseDefines(process.env.ROUTER_VERSION ?? "", process.env.ROUTER_COMMIT ?? "") : {},
  clearScreen: false,
  server: {
    host: "127.0.0.1",
    port: 14210,
    strictPort: true,
    fs: { allow: [fileURLToPath(new URL(".", import.meta.url))] },
  },
  test: {
    include: ["tests/**/*.test.ts"],
    environment: "node",
    testTimeout: 15_000,
  },
});
