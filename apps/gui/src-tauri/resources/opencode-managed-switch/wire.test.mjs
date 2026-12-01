import assert from "node:assert/strict"
import { test } from "node:test"
import { validateManagedWire } from "./wire.mjs"

const MODEL = "modelresponses"

function body(overrides = {}) {
  return {
    model: MODEL,
    instructions: "synthetic",
    input: [
      { type: "message", role: "user", content: [{ type: "input_text", text: "hello" }] },
      {
        type: "reasoning",
        id: "rs_1",
        summary: [{ type: "summary_text", text: "before" }],
        encrypted_content: "enc-1",
      },
      {
        type: "message",
        id: "msg_1",
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: "commentary" }],
        phase: "commentary",
      },
      {
        type: "function_call",
        id: "fc_1",
        call_id: "call_1",
        name: "lookup",
        arguments: '{"q":"x"}',
      },
      { type: "function_call_output", call_id: "call_1", output: "ok" },
      {
        type: "reasoning",
        id: "rs_2",
        summary: [{ type: "summary_text", text: "after" }],
        encrypted_content: null,
      },
      {
        type: "message",
        id: "msg_2",
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: "final" }],
        phase: null,
      },
      { type: "message", role: "user", content: [{ type: "input_text", text: "again" }] },
    ],
    stream: true,
    store: false,
    include: ["reasoning.encrypted_content"],
    tools: [
      {
        type: "function",
        name: "lookup",
        description: "lookup",
        parameters: { type: "object", properties: { q: { type: "string" } } },
        strict: false,
      },
    ],
    tool_choice: "auto",
    reasoning: { effort: "medium", summary: "auto" },
    text: { verbosity: "low" },
    ...overrides,
  }
}

test("real continuation state is accepted and preserved exactly", () => {
  const input = body()
  const output = validateManagedWire(input, MODEL)
  assert.equal(output, input)
  assert.equal(output.input[1].encrypted_content, "enc-1")
  assert.equal(output.input[2].phase, "commentary")
  assert.equal(output.input[5].encrypted_content, null)
  assert.equal(Object.hasOwn(output.input[5], "encrypted_content"), true)
  assert.equal(output.input[6].phase, null)
  assert.equal(Object.hasOwn(output.input[6], "phase"), true)
})

test("unknown, stateful and lossy forms fail closed", () => {
  assert.throws(() => validateManagedWire(body({ model: "other" }), MODEL), /model does not match/)
  assert.throws(() => validateManagedWire(body({ stream: false }), MODEL), /stream must be true/)
  assert.throws(() => validateManagedWire(body({ store: true }), MODEL), /store must be false/)
  assert.throws(() => validateManagedWire(body({ previous_response_id: "resp_1" }), MODEL), /previous_response_id/)
  assert.throws(() => validateManagedWire(body({ prompt_cache_key: "key" }), MODEL), /prompt_cache_key/)
  assert.throws(() => validateManagedWire(body({ metadata: {} }), MODEL), /metadata/)
  assert.throws(() => validateManagedWire(body({ include: ["reasoning.effort"] }), MODEL), /include/)
  assert.doesNotThrow(() => validateManagedWire(body({ include: [] }), MODEL))
  assert.throws(() => validateManagedWire(body({ managedBinding: {} }), MODEL), /managedBinding/)
  assert.throws(() => validateManagedWire(body({ input: [] }), MODEL), /non-empty/)
})

test("phase, reasoning and tool violations fail closed", () => {
  const value = body()
  value.input[2].phase = "final"
  assert.throws(() => validateManagedWire(value, MODEL), /phase/)
  const missing = body()
  delete missing.input[5].encrypted_content
  assert.doesNotThrow(() => validateManagedWire(missing, MODEL))
  const unknown = body()
  unknown.input[5].encrypted_content = true
  assert.throws(() => validateManagedWire(unknown, MODEL), /encrypted_content/)
  const custom = body()
  custom.input[3].type = "custom_tool_call"
  assert.throws(() => validateManagedWire(custom, MODEL), /custom tools/)
  const orphan = body()
  orphan.input.splice(4, 1)
  assert.throws(() => validateManagedWire(orphan, MODEL), /no matching output/)
})
