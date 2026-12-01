import { readdirSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import vue from "@vitejs/plugin-vue";
import { build } from "vite";
import { expect, it } from "vitest";

it("bundles every brand logo as a local image asset instead of a CSP-blocked data URI", async () => {
  const root = fileURLToPath(new URL("..", import.meta.url));
  // Official marks can be served as SVG or as raster artwork (Rate Cloud only
  // publishes a PNG mark), so the pipeline must bundle both forms locally.
  const files = readdirSync(path.join(root, "src/assets/brands"))
    .filter(file => file.endsWith(".svg") || file.endsWith(".png"));
  const result = await build({
    configFile: false,
    root,
    logLevel: "silent",
    plugins: [vue()],
    build: {
      write: false,
      minify: false,
      rollupOptions: {
        input: path.join(root, "src/components/BrandLogo.vue"),
        preserveEntrySignatures: "strict",
      },
    },
  });
  const outputs = (Array.isArray(result) ? result : [result])
    .flatMap(bundle => ("output" in bundle ? bundle.output : []));
  const chunks = outputs.filter(output => output.type === "chunk");
  const imageAssets = outputs.filter(output => output.type === "asset" && /\.(svg|png)$/.test(output.fileName));
  const script = chunks.map(chunk => chunk.code).join("\n");

  expect(script).not.toContain("data:image/");
  expect(imageAssets).toHaveLength(files.length);
  for (const file of files) {
    const brand = file.slice(0, file.lastIndexOf("."));
    const extension = path.extname(file);
    expect(imageAssets.some(asset => {
      const name = path.basename(asset.fileName);
      return name.startsWith(`${brand}-`) && name.endsWith(extension);
    })).toBe(true);
  }
  for (const asset of imageAssets) expect(script).toContain(path.basename(asset.fileName));
});