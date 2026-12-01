import { expect, test } from "bun:test"
import { captureWindowsCursor, loadCursorApi, type CursorApi } from "../src/platform/windows-cursor"
import type { Pointer } from "bun:ffi"

function api(size = 60, visible = 0) {
  const writes: number[][] = []
  let closes = 0
  const value: CursorApi = {
    getHandle: () => 123,
    getInfo: (handle, info) => {
      expect(handle).toBe(123)
      expect(info.byteLength).toBe(8)
      const view = new DataView(info.buffer)
      view.setUint32(0, size, true)
      view.setInt32(4, visible, true)
      return 1
    },
    setInfo: (handle, info) => {
      expect(handle).toBe(123)
      const view = new DataView(info.buffer)
      writes.push([view.getUint32(0, true), view.getInt32(4, true)])
      return 1
    },
    close: () => { closes++ },
  }
  return { value, writes, closes: () => closes }
}

for (const [size, visible] of [[1, 1], [25, 1], [60, 0], [100, 0]]) {
  test(`restores exact inherited DWORD size ${size} and BOOL visibility ${visible} once`, async () => {
    const h = api(size, visible)
    const restore = await captureWindowsCursor("win32", async () => h.value)
    expect(h.writes).toEqual([])
    restore()
    restore()
    expect(h.writes).toEqual([[size, visible]])
    expect(h.closes()).toBe(1)
  })
}

for (const platform of ["darwin", "linux"]) {
  test(`${platform} is a lazy no-op without loading FFI`, async () => {
    let loads = 0
    const restore = await captureWindowsCursor(platform, async () => { loads++; throw new Error("must not load") })
    restore()
    expect(loads).toBe(0)
  })
}

for (const failure of ["load", "handle", "nonconsole", "size-zero", "size-large"]) {
  test(`capture ${failure} fails closed without any invented default`, async () => {
    const h = api(failure === "size-zero" ? 0 : failure === "size-large" ? 101 : 60)
    if (failure === "handle") h.value.getHandle = () => null
    if (failure === "nonconsole") h.value.getInfo = () => 0
    await expect(captureWindowsCursor("win32", async () => {
      if (failure === "load") throw new Error("secret DLL path")
      return h.value
    })).rejects.toThrow("Windows cursor capture failed")
    expect(h.writes).toEqual([])
    expect(h.closes()).toBe(failure === "load" ? 0 : 1)
  })
}

test("failed restore attempts only one native write and remains failed", async () => {
  const h = api()
  let writes = 0
  h.value.setInfo = () => { writes++; return 0 }
  const restore = await captureWindowsCursor("win32", async () => h.value)
  expect(restore).toThrow("Windows cursor restore failed")
  expect(restore).toThrow("Windows cursor restore failed")
  expect(writes).toBe(1)
  expect(h.closes()).toBe(1)
})

test("native loader requests only fixed OS kernel32 basename and the three cursor bindings", async () => {
  const h = api()
  const requests: string[] = []
  let bindings: unknown
  const pointers = new Map<Pointer, Uint8Array>()
  const ffi = {
    dlopen: ((name: string, symbols: unknown) => {
      requests.push(name)
      bindings = symbols
      return {
        symbols: {
          GetStdHandle: (kind: number) => { expect(kind).toBe(-11); return 123 as Pointer },
          GetConsoleCursorInfo: (handle: number, info: Pointer) => h.value.getInfo(handle, pointers.get(info)!),
          SetConsoleCursorInfo: (handle: number, info: Pointer) => h.value.setInfo(handle, pointers.get(info)!),
        },
        close: h.value.close,
      }
    }) as unknown as typeof import("bun:ffi").dlopen,
    ptr: ((info: Uint8Array) => {
      const pointer = 456 as Pointer
      pointers.set(pointer, info)
      return pointer
    }) as typeof import("bun:ffi").ptr,
  }
  const restore = await captureWindowsCursor("win32", () => loadCursorApi(async () => ffi))
  expect(requests).toEqual(["kernel32.dll"])
  expect(bindings).toEqual({
    GetStdHandle: { args: ["i32"], returns: "ptr" },
    GetConsoleCursorInfo: { args: ["ptr", "ptr"], returns: "i32" },
    SetConsoleCursorInfo: { args: ["ptr", "ptr"], returns: "i32" },
  })
  restore()
  expect(h.writes).toEqual([[60, 0]])
  expect(h.closes()).toBe(1)
})
